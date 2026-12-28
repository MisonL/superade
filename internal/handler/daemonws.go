package handler

// daemon WebSocket 端点（SPEC-P1-03 §2）：agent token 鉴权 → hello/welcome 握手 →
// 认领 offer → run.prepare/run.start 下发 → 上行 run.event/run.usage/run.done 落库。
//
// 连接内保证：单一 reader + 单一 writer（gorilla/websocket 的并发约束），
// 下行发送走带缓冲队列，慢消费者直接断连（不拖累服务端）。

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/daemon/protocol"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

const (
	daemonSendQueue   = 64
	daemonOfferEvery  = 1500 * time.Millisecond
	daemonOfferTTL    = 30
	daemonHelloWait   = 10 * time.Second
	daemonWriteWait   = 10 * time.Second
	daemonIdleTimeout = 600
	daemonWallTimeout = 1800
)

// DaemonHub 管理在线 daemon 连接，并实现 service.SteerRouter（能力协商 + 运行中注入）。
type DaemonHub struct {
	mu    sync.Mutex
	conns map[string]*daemonConn // runtimeID -> 连接
	log   *log.Logger
	svc   *service.Service
	up    websocket.Upgrader
}

// NewDaemonHub 建 hub；svc 在构造后通过 SetService 注入（service 需要 hub 做 SteerRouter，
// 二者互相引用，装配顺序见 cmd/server）。
func NewDaemonHub(lg *log.Logger) *DaemonHub {
	if lg == nil {
		lg = log.Default()
	}
	return &DaemonHub{
		conns: map[string]*daemonConn{}, log: lg,
		up: websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}, // 非浏览器客户端，token 鉴权
	}
}

// SetService 注入领域服务。
func (h *DaemonHub) SetService(svc *service.Service) { h.svc = svc }

// Online 返回在线 runtime 数（观测/测试用）。
func (h *DaemonHub) Online() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
}

// SupportsInFlightSteer 实现 service.SteerRouter：该 runtime 任一 harness 声明了
// steer_in_flight 能力才投递 run.steer，否则调用方降级为后续 run。
func (h *DaemonHub) SupportsInFlightSteer(runtimeID string) bool {
	h.mu.Lock()
	c := h.conns[runtimeID]
	h.mu.Unlock()
	if c == nil {
		return false
	}
	for _, v := range c.steerCap {
		if v {
			return true
		}
	}
	return false
}

// SendCancel 实现 service.RunControlRouter：把 run.cancel 排进该 runtime 连接的发送队列。
func (h *DaemonHub) SendCancel(runtimeID string, cmd service.RunControlCommand) error {
	return h.Send(runtimeID, protocol.TypeRunCancel, protocol.RunCancelPayload{
		RunID: cmd.RunID, RequestID: cmd.RequestID, Source: cmd.Source,
		Reason: cmd.Reason, LeaseEpoch: cmd.Epoch,
	})
}

// SendInterrupt 实现 service.RunControlRouter：下发 run.interrupt（软停，非终态）。
func (h *DaemonHub) SendInterrupt(runtimeID string, cmd service.RunControlCommand) error {
	return h.Send(runtimeID, protocol.TypeRunInterrupt, protocol.RunInterruptPayload{
		RunID: cmd.RunID, RequestID: cmd.RequestID, Source: cmd.Source,
		Reason: cmd.Reason, LeaseEpoch: cmd.Epoch,
	})
}

// QueueSteer 实现 service.SteerRouter：把运行中注入排进该连接的发送队列。
func (h *DaemonHub) QueueSteer(runtimeID string, cmd service.SteerCommand) error {
	return h.Send(runtimeID, protocol.TypeRunSteer, protocol.RunSteerPayload{
		SteerID: cmd.SteerID, RunID: cmd.RunID, CommentID: cmd.CommentID, Text: cmd.Text,
	})
}

// Send 向指定 runtime 的连接发一条下行消息；不在线返回错误（调用方决定降级）。
func (h *DaemonHub) Send(runtimeID, typ string, payload any) error {
	h.mu.Lock()
	c := h.conns[runtimeID]
	h.mu.Unlock()
	if c == nil {
		return errors.New("daemon: runtime offline: " + runtimeID)
	}
	return c.push(typ, payload)
}

func (h *DaemonHub) add(c *daemonConn) {
	h.mu.Lock()
	// 同一 runtime 重连：旧连接让位（新连接持有最新 hello 能力与队列）。
	if old := h.conns[c.runtimeID]; old != nil && old != c {
		old.close("replaced_by_new_connection")
	}
	h.conns[c.runtimeID] = c
	h.mu.Unlock()
}

func (h *DaemonHub) remove(c *daemonConn) {
	h.mu.Lock()
	if cur := h.conns[c.runtimeID]; cur == c {
		delete(h.conns, c.runtimeID)
	}
	h.mu.Unlock()
}

type daemonConn struct {
	hub       *DaemonHub
	ws        *websocket.Conn
	runtimeID string
	agentID   string
	sub       authz.Subject
	send      chan protocol.Envelope
	closed    chan struct{}
	once      sync.Once
	seq       atomic.Int64
	steerCap  map[string]bool
	// harnessOrder 是 hello 上报的 harness 名序（= daemon 侧优先级，MISON-31）；
	// run.prepare 点名默认取第 1 个，避免多 harness 下 map 随机序。
	harnessOrder []string
	mu           sync.Mutex
	busy         int
	slots        int
	offered      map[string]bool
}

func (c *daemonConn) push(typ string, payload any) error {
	env, err := protocol.NewEnvelope(typ, newEnvID(), c.seq.Add(1), payload)
	if err != nil {
		return err
	}
	select {
	case c.send <- env:
		return nil
	case <-c.closed:
		return errors.New("daemon: connection closed")
	default:
		// 慢消费者：断开连接让 daemon 重连续传，而不是在服务端无限堆积。
		c.close("send_queue_full")
		return errors.New("daemon: send queue full")
	}
}

func (c *daemonConn) close(reason string) {
	c.once.Do(func() {
		close(c.closed)
		_ = c.ws.Close()
	})
}

func (c *daemonConn) writeLoop() {
	for {
		select {
		case <-c.closed:
			return
		case env := <-c.send:
			_ = c.ws.SetWriteDeadline(time.Now().Add(daemonWriteWait))
			if err := c.ws.WriteJSON(env); err != nil {
				c.close("write_failed")
				return
			}
		}
	}
}

func newEnvID() string {
	return "s" + ids.New()
}

// handleDaemonWS 是 GET /api/v1/daemon/ws：agent token 鉴权 → 升级 → 握手 → 服务循环。
func (h *Handler) handleDaemonWS(w http.ResponseWriter, r *http.Request) {
	if h.hub == nil || h.domain == nil {
		httpx.WriteError(w, http.StatusNotFound, httpx.CodeNotFound, "daemon endpoint disabled", nil)
		return
	}
	p, err := h.authenticate(r)
	if err != nil {
		httpx.WriteError(w, http.StatusUnauthorized, httpx.CodeUnauthenticated, "missing or invalid bearer token", nil)
		return
	}
	if p.ActorType != identity.TypAgent {
		httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, "daemon 必须使用 agent token", nil)
		return
	}
	if err := p.SelectWorkspace(r.Header.Get("X-Workspace-ID")); err != nil {
		httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, "workspace scope denied", nil)
		return
	}
	ctx, err := identity.ScopeCtx(r.Context(), p)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeWorkspaceReq, err.Error(), nil)
		return
	}
	ws, err := h.hub.up.Upgrade(w, r, nil)
	if err != nil {
		observability.Logger(r.Context()).ErrorContext(r.Context(), "daemon ws upgrade", "err", err)
		return
	}
	h.serveDaemon(ctx, ws, p)
}

func (h *Handler) serveDaemon(ctx context.Context, ws *websocket.Conn, p *identity.Principal) {
	defer ws.Close()
	ws.SetReadLimit(protocol.MaxPayloadBytes * 2)
	sub := p.Subject()

	// 1) 握手：首条必须是 hello（10s 超时）。
	_ = ws.SetReadDeadline(time.Now().Add(daemonHelloWait))
	_, raw, err := ws.ReadMessage()
	if err != nil {
		return
	}
	var env protocol.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.Type != protocol.TypeHello {
		h.writeDirect(ws, protocol.TypeNack, protocol.NackPayload{Ref: env.ID, Code: "hello_required", Message: "首条消息必须是 hello"})
		return
	}
	hello, err := protocol.DecodePayload[protocol.HelloPayload](env)
	if err != nil || hello.ProtocolVersion != protocol.Version {
		h.writeDirect(ws, protocol.TypeNack, protocol.NackPayload{Ref: env.ID, Code: "protocol_version_unsupported", Message: "协议版本不兼容"})
		return
	}

	// 2) 注册 runtime（幂等 upsert + 绑定 agent）。
	harnesses := make([]service.HarnessCapability, 0, len(hello.Harnesses))
	steerCap := map[string]bool{}
	harnessOrder := make([]string, 0, len(hello.Harnesses))
	for _, hf := range hello.Harnesses {
		harnesses = append(harnesses, service.HarnessCapability{Name: hf.Name, Version: hf.Version, Capabilities: hf.Capabilities})
		steerCap[hf.Name] = hf.Capabilities["steer_in_flight"]
		harnessOrder = append(harnessOrder, hf.Name)
	}
	view, err := h.domain.RegisterRuntime(ctx, sub, service.RegisterRuntimeInput{
		Name: hello.RuntimeName, OS: hello.OS, Arch: hello.Arch,
		Slots: int32(hello.Slots), Harnesses: harnesses,
	})
	if err != nil {
		h.writeDirect(ws, protocol.TypeNack, protocol.NackPayload{Ref: env.ID, Code: errCode(err), Message: errMessage(err)})
		return
	}
	slots := hello.Slots
	if slots <= 0 {
		slots = 1
	}
	c := &daemonConn{
		hub: h.hub, ws: ws, runtimeID: view.Runtime.ID, agentID: p.ActorID, sub: sub,
		send: make(chan protocol.Envelope, daemonSendQueue), closed: make(chan struct{}),
		steerCap: steerCap, harnessOrder: harnessOrder, slots: slots, offered: map[string]bool{},
	}
	h.hub.add(c)
	defer h.hub.remove(c)
	go c.writeLoop()

	if err := c.push(protocol.TypeWelcome, protocol.WelcomePayload{
		ProtocolVersion: protocol.Version, RuntimeID: view.Runtime.ID,
		LeaseTTLSeconds: int64(view.LeaseTTL.Seconds()), RenewEverySeconds: int64(view.RenewAt.Seconds()),
		MaxPayloadBytes:      protocol.MaxPayloadBytes,
		MaxEventPayloadBytes: protocol.MaxEventPayloadBytes,
	}); err != nil {
		return
	}
	_ = ws.SetReadDeadline(time.Time{})
	// MISON-41：掉线期间下达的取消/打断在这里补投（同一 request_id，ack 能配对）。
	h.redeliverRunControls(ctx, c)

	offerCtx, cancelOffer := context.WithCancel(ctx)
	defer cancelOffer()
	go h.offerLoop(offerCtx, c)

	// 3) 读循环：逐条处理上行消息并应答。
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var env protocol.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			h.ackErr(c, env, "bad_envelope", "封套不是合法 JSON", nil)
			continue
		}
		h.dispatchDaemonMsg(ctx, c, env)
	}
}

func (h *Handler) writeDirect(ws *websocket.Conn, typ string, payload any) {
	env, err := protocol.NewEnvelope(typ, newEnvID(), 0, payload)
	if err != nil {
		return
	}
	_ = ws.SetWriteDeadline(time.Now().Add(daemonWriteWait))
	_ = ws.WriteJSON(env)
}

func (h *Handler) ack(c *daemonConn, ref string, data any) {
	env, err := protocol.NewAck(ref, data)
	if err != nil {
		return
	}
	env.ID = newEnvID()
	env.Seq = c.seq.Add(1)
	select {
	case c.send <- env:
	case <-c.closed:
	}
}

func (h *Handler) ackErr(c *daemonConn, env protocol.Envelope, code, msg string, details any) {
	n, err := protocol.NewNack(env.ID, code, msg, details)
	if err != nil {
		return
	}
	n.ID = newEnvID()
	n.Seq = c.seq.Add(1)
	select {
	case c.send <- n:
	case <-c.closed:
	}
}

// dataPlaneErr 是转录数据面消息（run.prepared / run.event / run.usage / run.done /
// run.failed / run.attach）的统一错误应答。除 nack 外，对租约围栏类拒绝
// （fenced / lease_expired / lease_missing）补一条脊柱痕迹事件——MISON-27 的回放
// 要能标出"旧代次写入被拒"。痕迹是尽力而为：失败只记日志，绝不改写给 daemon 的 nack。
// lease.renew 不在这里落痕——续租失败按 TTL 节奏可重复，脊柱不该被控制面心跳刷写。
func (h *Handler) dataPlaneErr(ctx context.Context, c *daemonConn, env protocol.Envelope, err error) {
	code := errCode(err)
	h.ackErr(c, env, code, errMessage(err), errDetails(err))
	switch code {
	case "fenced", "lease_expired", "lease_missing":
	default:
		return
	}
	var probe struct {
		RunID string `json:"run_id"`
	}
	if json.Unmarshal(env.Payload, &probe) != nil || probe.RunID == "" {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if rerr := h.domain.RecordLeaseReject(rctx, c.sub, probe.RunID, env.Type, code); rerr != nil {
		h.logPrintf("daemonws: 围栏拒绝痕迹写入失败 run=%s code=%s: %v", probe.RunID, code, rerr)
	}
}

// dispatchDaemonMsg 是上行消息的总路由；每条消息必有且仅有一条 ack/nack。
func (h *Handler) dispatchDaemonMsg(ctx context.Context, c *daemonConn, env protocol.Envelope) {
	switch env.Type {
	case protocol.TypeAck, protocol.TypeNack:
		return // 下行投递的应答，本 issue 不做重传记账

	case protocol.TypeClaimAccept:
		p, err := protocol.DecodePayload[protocol.ClaimAcceptPayload](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		claim, err := h.domain.DaemonClaim(ctx, c.sub, p.RunID, c.runtimeID, 0)
		if err != nil {
			h.ackErr(c, env, errCode(err), errMessage(err), errDetails(err))
			return
		}
		c.markOffered(p.RunID, false)
		// MISON-27：转录流发号种子。读不到就 nack——daemon 会重试 claim.accept
		//（同 runtime 的占用态认领在 DaemonClaim 里幂等返回当前租约），比带着
		// 缺省种子 0 上路、让第二轮事件撞主键被静默吞掉诚实。
		seed, serr := h.domain.RunDaemonSeq(ctx, c.sub, p.RunID)
		if serr != nil {
			h.ackErr(c, env, errCode(serr), errMessage(serr), errDetails(serr))
			return
		}
		h.ack(c, env.ID, protocol.ClaimAcceptedData{
			RunID: claim.Run.ID, LeaseEpoch: claim.Lease.Epoch,
			LeaseExpiresAt: claim.Lease.ExpiresAt, State: claim.Run.State,
			DaemonSeqSeed: seed,
		})
		h.sendRunPrepare(ctx, c, claim.Run, claim.Lease)

	case protocol.TypeClaimDeferred:
		p, err := protocol.DecodePayload[protocol.ClaimDeferredPayload](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		c.markOffered(p.OfferID, false) // claim.deferred 只带 offer_id，按 offer 键清理
		h.ack(c, env.ID, nil)

	case protocol.TypeRunPrepared:
		p, err := protocol.DecodePayload[protocol.RunPreparedPayload](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		run, err := h.domain.DaemonPrepared(ctx, c.sub, p.RunID, p.LeaseEpoch)
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			return
		}
		h.ack(c, env.ID, nil)
		h.sendRunStart(ctx, c, run, p.LeaseEpoch)

	case protocol.TypeLeaseRenew:
		p, err := protocol.DecodePayload[protocol.LeaseRenewMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		lease, err := h.domain.RenewLease(ctx, c.sub, p.RunID, service.RenewLeaseInput{
			Epoch: p.LeaseEpoch, RuntimeID: c.runtimeID, TTLSeconds: int32(p.TTLSeconds),
		})
		if err != nil {
			h.ackErr(c, env, errCode(err), errMessage(err), errDetails(err))
			_ = c.push(protocol.TypeLeaseLost, protocol.LeaseLostPayload{RunID: p.RunID, Reason: errCode(err)})
			return
		}
		h.ack(c, env.ID, protocol.LeaseRenewedData{ExpiresAt: lease.ExpiresAt, Epoch: lease.Epoch})

	case protocol.TypeRunEvent:
		p, err := protocol.DecodePayload[protocol.RunEventMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		deduped, err := h.domain.ReportRunEvent(ctx, c.sub, service.RunEventInput{
			RunID: p.RunID, Epoch: p.LeaseEpoch, Seq: p.Seq, Kind: p.Kind, Payload: p.Payload,
		})
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			if errCode(err) == "fenced" || errCode(err) == "lease_expired" {
				_ = c.push(protocol.TypeLeaseLost, protocol.LeaseLostPayload{RunID: p.RunID, Reason: errCode(err)})
			}
			return
		}
		h.ack(c, env.ID, map[string]any{"deduped": deduped, "seq": p.Seq})

	case protocol.TypeRunUsage:
		p, err := protocol.DecodePayload[protocol.RunUsageMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		applied, err := h.domain.ReportRunUsage(ctx, c.sub, service.RunUsageInput{
			RunID: p.RunID, Epoch: p.LeaseEpoch, Seq: p.Seq, Model: p.Model,
			ProviderID: p.ProviderID, InputTokens: p.Input, OutputTokens: p.Output,
			CacheRead: p.CacheRead, CostMicrousd: p.CostMicrousd,
			UnknownCost: p.UnknownCost,
		})
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			return
		}
		h.ack(c, env.ID, map[string]any{"applied": applied, "seq": p.Seq})

	case protocol.TypeRunDone:
		p, err := protocol.DecodePayload[protocol.RunDoneMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		run, err := h.domain.RunDone(ctx, c.sub, service.RunDoneInput{
			RunID: p.RunID, Epoch: p.LeaseEpoch,
			Evidence: service.EvidenceInput{
				HeadSHA: p.HeadSHA, TestCmd: p.TestCmd, TestExit: p.TestExit,
				HasTest: p.HasTest, LogHash: p.LogHash, CIRef: p.CIRef, Summary: p.Summary,
			},
		})
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			return
		}
		h.ack(c, env.ID, map[string]any{"state": run.State, "evidence_verified_by": derefStr(run.EvidenceVerifiedBy)})

	case protocol.TypeRunFailed:
		p, err := protocol.DecodePayload[protocol.RunFailedMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		run, err := h.domain.DaemonRunFailed(ctx, c.sub, service.RunFailedInput{
			RunID: p.RunID, Epoch: p.LeaseEpoch, Reason: p.ReasonCode, Retryable: p.Retryable,
		})
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			return
		}
		h.ack(c, env.ID, map[string]any{"state": run.State})

	case protocol.TypeRunCancelled:
		p, err := protocol.DecodePayload[protocol.RunCancelledMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		run, err := h.domain.DaemonRunCancelled(ctx, c.sub, service.RunCancelledInput{
			RunID: p.RunID, Epoch: p.LeaseEpoch, RequestID: p.RequestID,
			Source: p.Source, Reason: p.Reason, Escalation: p.Escalation,
			TreeGone: p.TreeGone, ResidualPIDs: p.ResidualPIDs,
		})
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			return
		}
		h.ack(c, env.ID, map[string]any{"state": run.State, "tree_gone": p.TreeGone})

	case protocol.TypeRunInterrupted:
		p, err := protocol.DecodePayload[protocol.RunInterruptedMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		run, err := h.domain.DaemonRunInterrupted(ctx, c.sub, service.RunInterruptedInput{
			RunID: p.RunID, Epoch: p.LeaseEpoch, RequestID: p.RequestID,
			Source: p.Source, Reason: p.Reason, Escalation: p.Escalation,
			TreeGone: p.TreeGone, ResidualPIDs: p.ResidualPIDs, SessionRef: p.SessionRef,
		})
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			return
		}
		h.ack(c, env.ID, map[string]any{"state": run.State})

	case protocol.TypeRunAttach:
		p, err := protocol.DecodePayload[protocol.RunAttachMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		res, err := h.domain.AttachRun(ctx, c.sub, service.RunAttachInput{RunID: p.RunID, Epoch: p.LeaseEpoch})
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			return
		}
		attached := protocol.RunAttachedData{
			RunState: res.RunState, StoredMaxSeq: res.StoredMaxSeq,
			LeaseExpiresAt: res.LeaseExpiresAt, LeaseEpoch: res.LeaseEpoch,
		}
		// 待生效的控制意图随 attach 应答带回（MISON-41 返修 F3：这段映射此前缺失，
		// 于是 service 侧算好的 Control 永远到不了 daemon，重连的 daemon 只能把这一场
		// 跑到自然结束）。Kind 缺省按 cancel——terminal 分支的意图就是"把进程收掉"。
		if res.Control != nil {
			kind := res.ControlKind
			if kind == "" {
				kind = "cancel"
			}
			attached.Control = &protocol.PendingControl{
				Type: kind, RequestID: res.Control.RequestID, Source: res.Control.Source,
				Reason: res.Control.Reason, LeaseEpoch: res.Control.Epoch,
			}
		}
		h.ack(c, env.ID, attached)

	case protocol.TypeHeartbeat:
		p, err := protocol.DecodePayload[protocol.HeartbeatMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		if err := h.domain.RuntimeHeartbeat(ctx, c.sub, c.runtimeID); err != nil {
			h.ackErr(c, env, errCode(err), errMessage(err), errDetails(err))
			return
		}
		c.mu.Lock()
		c.busy = p.Busy
		if p.Slots > 0 {
			c.slots = p.Slots
		}
		c.mu.Unlock()
		h.ack(c, env.ID, map[string]any{"runtime_id": c.runtimeID})

	case protocol.TypeOrphanRecovered:
		h.ack(c, env.ID, nil)

	case protocol.TypePRCreated:
		// MISON-43：PR 上报接通 MISON-11 的 PR 生命周期（登记核心与 REST 同一颗，
		// 归属/围栏/流内去重在服务层收口）。载荷是严格解码（DisallowUnknownFields）：
		// 帧里没有 merged/CI 字段的位置，自报状态在协议层就被 bad_payload 挡下——
		// 状态回流只认服务端 VCS 读回（SPEC-P1-03 §4 可信源规则）。
		p, err := protocol.DecodePayload[protocol.PRCreateMsg](env)
		if err != nil {
			h.ackErr(c, env, "bad_payload", err.Error(), nil)
			return
		}
		res, err := h.domain.DaemonPRCreated(ctx, c.sub, service.DaemonPRInput{
			RunID: p.RunID, Epoch: p.LeaseEpoch, Seq: p.Seq,
			Provider: p.Provider, Repo: p.Repo, Number: p.Number,
			URL: p.URL, HeadSHA: p.HeadSHA, BaseSHA: p.BaseSHA, Title: p.Title,
		})
		if err != nil {
			h.dataPlaneErr(ctx, c, env, err)
			return
		}
		h.ack(c, env.ID, protocol.PRCreatedAckData{
			PRID: res.PRID, Number: res.Number, URL: res.URL, Replayed: res.Replayed,
			GateClass: res.GateClass, GateRequest: res.GateNote,
		})

	default:
		h.ackErr(c, env, "unknown_type", "未知消息类型: "+env.Type, nil)
	}
}

func (h *Handler) sendRunPrepare(ctx context.Context, c *daemonConn, run sqlc.Run, lease sqlc.Lease) {
	rp, err := h.domain.RunPrompt(ctx, c.sub, run.ID)
	if err != nil {
		observability.Logger(ctx).ErrorContext(ctx, "daemon: run.prepare prompt", "run_id", run.ID, "err", err)
		return
	}
	c.mu.Lock()
	harness := preferredHarness(c.harnessOrder, c.steerCap)
	c.mu.Unlock()
	// MISON-37：国产 harness 运行占比的打点——run.prepare 点名即一次派发。
	// 空点名（旧版 daemon 未上报 harness 集）记 other，不虚构选型。
	if harness == "" {
		harness = "other"
	}
	h.metrics.ObserveRunDispatch(harness)
	_ = c.push(protocol.TypeRunPrepare, protocol.RunPreparePayload{
		RunID: run.ID, LeaseEpoch: lease.Epoch, IssueID: run.IssueID, AgentID: run.AgentID,
		Model: rp.Model, Harness: harness,
		IdleTimeoutSecs: daemonIdleTimeout, WallTimeoutSecs: daemonWallTimeout,
	})
}

// preferredHarness 决定下发给 run.prepare 的 harness 名（MISON-31 选型链路的服务端点）：
// hello 上报顺序即 daemon 侧 `--harness auto` 的优先级，点名第 1 个；
// 无顺序信息（旧版 daemon 只报名字集合）时按名称稳定排序兜底——绝不用 map 随机序。
func preferredHarness(order []string, caps map[string]bool) string {
	if len(order) > 0 {
		return order[0]
	}
	var fallback string
	for name := range caps {
		if fallback == "" || name < fallback {
			fallback = name
		}
	}
	return fallback
}

func (h *Handler) sendRunStart(ctx context.Context, c *daemonConn, run sqlc.Run, epoch int64) {
	rp, err := h.domain.RunPrompt(ctx, c.sub, run.ID)
	if err != nil {
		observability.Logger(ctx).ErrorContext(ctx, "daemon: run.start prompt", "run_id", run.ID, "err", err)
		return
	}
	_ = c.push(protocol.TypeRunStart, protocol.RunStartPayload{
		RunID: run.ID, LeaseEpoch: epoch, Prompt: rp.Prompt,
		ContextRevision: rp.ContextRevision, ContextTruncated: rp.ContextTruncated,
		Skills: skillRefsToProtocol(rp.Skills), SkillsTruncated: rp.SkillsTruncated,
	})
}

// skillRefsToProtocol 把服务端的注入引用映射为线格式（MISON-33；nil 进 nil，空集不占键）。
func skillRefsToProtocol(refs []service.RunSkillRef) []protocol.SkillRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]protocol.SkillRef, 0, len(refs))
	for _, r := range refs {
		out = append(out, protocol.SkillRef{
			ID: r.ID, Name: r.Name, Revision: r.Revision,
			Skipped: r.Skipped, Truncated: r.Truncated,
		})
	}
	return out
}

func (c *daemonConn) markOffered(runID string, on bool) {
	c.mu.Lock()
	if on {
		c.offered[runID] = true
	} else {
		delete(c.offered, runID)
	}
	c.mu.Unlock()
}

// offerLoop 周期性地把绑定在该 runtime 的 queued run 以 claim.offer 推给 daemon。
func (h *Handler) offerLoop(ctx context.Context, c *daemonConn) {
	t := time.NewTicker(daemonOfferEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.closed:
			return
		case <-t.C:
		}
		c.mu.Lock()
		busy, slots := c.busy, c.slots
		c.mu.Unlock()
		if busy >= slots {
			continue
		}
		runs, err := h.domain.OfferableRuns(ctx, c.sub, c.runtimeID, int32(slots-busy))
		if err != nil {
			continue
		}
		live := make(map[string]bool, len(runs))
		for _, run := range runs {
			live[run.ID] = true
			c.mu.Lock()
			already := c.offered[run.ID]
			if !already {
				c.offered[run.ID] = true
			}
			c.mu.Unlock()
			if already {
				continue
			}
			_ = c.push(protocol.TypeClaimOffer, protocol.ClaimOfferPayload{
				OfferID: newEnvID(), RunID: run.ID, IssueID: run.IssueID,
				AgentID: run.AgentID, Attempt: run.Attempt, TTLSeconds: daemonOfferTTL,
			})
		}
		// 已不再 queued 的 run 从 offered 集合清掉。
		c.mu.Lock()
		for id := range c.offered {
			if !live[id] {
				delete(c.offered, id)
			}
		}
		c.mu.Unlock()
	}
}

// redeliverRunControls 在该 runtime 连上后，把它名下仍待执行控制意图的 run 重新下发
// （MISON-41：掉线期间的取消在重连后可补投）。单条投递失败只记日志，
// 后续 attach 应答与租约过期兜底仍会接住。
func (h *Handler) redeliverRunControls(ctx context.Context, c *daemonConn) {
	if h.domain == nil {
		return
	}
	cmds, err := h.domain.PendingRunControls(ctx, c.sub, c.runtimeID)
	if err != nil {
		h.logPrintf("daemonws: 待补投控制帧查询失败 runtime=%s: %v", c.runtimeID, err)
		return
	}
	for _, cmd := range cmds {
		switch cmd.Kind {
		case "interrupt":
			if perr := c.push(protocol.TypeRunInterrupt, protocol.RunInterruptPayload{
				RunID: cmd.RunID, RequestID: cmd.RequestID, Source: cmd.Source,
				Reason: cmd.Reason, LeaseEpoch: cmd.Epoch,
			}); perr != nil {
				h.logPrintf("daemonws: run.interrupt 补投失败 run=%s: %v", cmd.RunID, perr)
			}
		default:
			if perr := c.push(protocol.TypeRunCancel, protocol.RunCancelPayload{
				RunID: cmd.RunID, RequestID: cmd.RequestID, Source: cmd.Source,
				Reason: cmd.Reason, LeaseEpoch: cmd.Epoch,
			}); perr != nil {
				h.logPrintf("daemonws: run.cancel 补投失败 run=%s: %v", cmd.RunID, perr)
			}
		}
	}
}

func errCode(err error) string {
	var de *service.Error
	if errors.As(err, &de) {
		return de.Code
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "internal_error"
}

func errMessage(err error) string {
	var de *service.Error
	if errors.As(err, &de) {
		return de.Message
	}
	return err.Error()
}

func errDetails(err error) any {
	var de *service.Error
	if errors.As(err, &de) {
		return de.Details
	}
	return nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

var _ = domain.RunWorking // 保持 domain 依赖（状态常量在本文件语义里出现）
