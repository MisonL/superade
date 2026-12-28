package service

// daemon（MISON-10）：WS 上行消息的服务端落点。
//
// 三条硬规矩贯穿本文件：
//  1. 任何占用态写入都先 fence(lease_epoch) —— 旧代次的 daemon 一律被拒（双 daemon 并发）；
//  2. daemon 上报的转录事件按 (run_id, seq, 'daemon') 主键去重 —— 断线重放天然幂等；
//  3. 计费只在事件真正插入的同一事务里累加 —— 重放不会重复计费。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/daemon/protocol"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// maxRunEventPayload 是单条转录事件的正文字节上限（SPEC-P1-03 §2）。超限事件由
// daemon 按 protocol.SplitEventChunks 分块/截断后上报（MISON-41，不再提"对象存储
// 引用"——Phase 1 零外部依赖）；这里拒收只是兜底：非法/旧版 daemon 的超限直发
// 显式 nack，不静默丢。
const maxRunEventPayload = protocol.MaxEventPayloadBytes

// HarnessCapability 是 daemon 自报的单个 harness 能力。
type HarnessCapability struct {
	Name         string          `json:"name"`
	Version      string          `json:"version,omitempty"`
	Capabilities map[string]bool `json:"capabilities,omitempty"`
}

// RegisterRuntimeInput 是 WS hello 的注册入参。
type RegisterRuntimeInput struct {
	// SuggestedID 是 daemon 建议的 runtime id（仅首次插入生效；重连复用既有行）。
	SuggestedID string
	Name        string
	OS          string
	Arch        string
	Slots       int32
	Harnesses   []HarnessCapability
}

// RuntimeView 是注册结果（handler 据此回 welcome 并决定 offer 派发）。
type RuntimeView struct {
	Runtime    sqlc.Runtime
	AgentID    string
	LeaseTTL   time.Duration
	RenewAt    time.Duration
	MaxPayload int
}

// RegisterRuntime 幂等注册 runtime（按 workspace+name），并把发 token 的 agent 绑到它，
// 之后 offer 查询（agent.runtime_id）才认这条连接。注册写审计。
func (s *Service) RegisterRuntime(ctx context.Context, sub authz.Subject, in RegisterRuntimeInput) (RuntimeView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return RuntimeView{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbUpdate, "runtime", ""); err != nil {
		return RuntimeView{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return RuntimeView{}, errInvalid("runtime_name_required", "runtime name 不能为空")
	}
	caps, err := json.Marshal(map[string]any{
		"slots":     in.Slots,
		"harnesses": in.Harnesses,
	})
	if err != nil {
		return RuntimeView{}, newError(httpStatusInternal, "runtime_caps", err.Error())
	}
	id := strings.TrimSpace(in.SuggestedID)
	if id == "" {
		id = ids.New()
	}
	agentID := ""
	if sub.ActorType == string(domain.ActorAgent) {
		agentID = sub.ActorID
	}

	var out sqlc.Runtime
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		rt, err := q.UpsertRuntime(ctx, sqlc.UpsertRuntimeParams{
			ID: id, WorkspaceID: wsID, Name: name, Capabilities: caps,
			Os: optStr(in.OS), Arch: optStr(in.Arch),
		})
		if err != nil {
			return newError(httpStatusInternal, "upsert_runtime", err.Error())
		}
		if agentID != "" {
			// 绑定失败（agent 不存在/已删）直接报错：不注册一个派不出活的 runtime。
			if _, err := q.BindAgentRuntime(ctx, sqlc.BindAgentRuntimeParams{
				WorkspaceID: wsID, ID: agentID, RuntimeID: optStr(rt.ID),
			}); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("agent", agentID)
				}
				return newError(httpStatusInternal, "bind_agent_runtime", err.Error())
			}
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"runtime.register", "runtime", rt.ID, "", "",
			map[string]any{
				"name": rt.Name, "os": in.OS, "arch": in.Arch,
				"slots": in.Slots, "agent_id": agentID,
			}); err != nil {
			return err
		}
		out = rt
		return nil
	})
	if err != nil {
		return RuntimeView{}, err
	}
	return RuntimeView{
		Runtime: out, AgentID: agentID,
		LeaseTTL: s.leaseTTL, RenewAt: s.leaseTTL / 2, MaxPayload: maxRunEventPayload,
	}, nil
}

// RuntimeHeartbeat 刷新 runtime 心跳（status=online）。
func (s *Service) RuntimeHeartbeat(ctx context.Context, sub authz.Subject, runtimeID string) error {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return err
	}
	if err := s.authorize(ctx, sub, authz.VerbUpdate, "runtime", runtimeID); err != nil {
		return err
	}
	if _, err := s.q().TouchRuntimeHeartbeat(ctx, sqlc.TouchRuntimeHeartbeatParams{
		WorkspaceID: wsID, ID: runtimeID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("runtime", runtimeID)
		}
		return newError(httpStatusInternal, "heartbeat", err.Error())
	}
	return nil
}

// MarkRuntimeOffline 断连收尾：status=offline，调度不再向它 offer。
func (s *Service) MarkRuntimeOffline(ctx context.Context, sub authz.Subject, runtimeID string) error {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return err
	}
	if _, err := s.q().SetRuntimeOffline(ctx, sqlc.SetRuntimeOfflineParams{
		WorkspaceID: wsID, ID: runtimeID,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return newError(httpStatusInternal, "runtime_offline", err.Error())
	}
	return nil
}

// offerableRuns 列出可派给该 runtime 的 queued run；agent 主体只能看到绑定到自己 runtime 的。
func (s *Service) OfferableRuns(ctx context.Context, sub authz.Subject, runtimeID string, limit int32) ([]sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	if sub.ActorType == string(domain.ActorAgent) {
		ag, err := s.q().GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: sub.ActorID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, errNotFound("agent", sub.ActorID)
			}
			return nil, newError(httpStatusInternal, "get_agent", err.Error())
		}
		if ag.RuntimeID == nil || *ag.RuntimeID != runtimeID {
			return nil, errForbidden("agent_runtime_mismatch", "agent 未绑定到该 runtime")
		}
	}
	rows, err := s.q().ListOfferableRuns(ctx, sqlc.ListOfferableRunsParams{
		WorkspaceID: wsID, RuntimeID: optStr(runtimeID), Limit: limit,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_offerable_runs", err.Error())
	}
	return rows, nil
}

// requireAgentOwnsRun 是"agent 主体只能动自己名下的 run"这条归属判定的唯一实现：
// WS 数据面上报（MISON-10）与 REST 侧的认领/续租/迁移/取消/打断（MISON-47）共用，
// 不再各处写第二份。人类 actor 不受此限（控制面本来对人开放）。
func requireAgentOwnsRun(sub authz.Subject, run sqlc.Run) error {
	if sub.ActorType == string(domain.ActorAgent) && run.AgentID != sub.ActorID {
		return errForbidden("not_your_run", "agent 只能操作自己名下的 run")
	}
	return nil
}

// DaemonClaim 是 WS claim.accept 的落点：queued → ClaimRun；已被本 runtime 认领（重连重发）
// 则幂等返回现有租约，不重复迁移。
func (s *Service) DaemonClaim(ctx context.Context, sub authz.Subject, runID, runtimeID string, ttlSeconds int32) (ClaimResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return ClaimResult{}, err
	}
	run, err := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: runID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ClaimResult{}, errNotFound("run", runID)
		}
		return ClaimResult{}, newError(httpStatusInternal, "get_run", err.Error())
	}
	if err := requireAgentOwnsRun(sub, run); err != nil {
		return ClaimResult{}, err
	}
	if run.State == domain.RunQueued {
		return s.ClaimRun(ctx, sub, runID, runtimeID, ttlSeconds)
	}
	if domain.Occupied(run.State) {
		lease, lerr := s.LeaseOf(ctx, runID)
		if lerr == nil && lease.RuntimeID != nil && *lease.RuntimeID == runtimeID && lease.ExpiresAt.After(s.now()) {
			return ClaimResult{Run: run, Lease: lease}, nil
		}
	}
	return ClaimResult{}, errConflict("claim_rejected", "run 不在可认领状态").
		withDetails("run_id", runID, "state", run.State)
}

// RunDaemonSeq 返回该 run 的 daemon 转录流当前已入库的最大 seq。新认领方把它
// 作为发号种子（seq 从种子+1 继续），同一 run 打回返工后的第二轮事件才不会与
// 第一轮在 (run_id,seq,src='daemon') 主键上相撞、被去重逻辑当重放吞掉。
// 归属校验走 GetRun（agent 只能读自己名下 run 的 seed 由 handler 侧的 claim 流程保证）。
func (s *Service) RunDaemonSeq(ctx context.Context, sub authz.Subject, runID string) (int64, error) {
	if _, err := s.GetRun(ctx, sub, runID); err != nil {
		return 0, err
	}
	seq, err := s.q().MaxDaemonRunEventSeq(ctx, runID)
	if err != nil {
		return 0, newError(httpStatusInternal, "max_daemon_seq", err.Error())
	}
	return seq, nil
}

// RecordLeaseReject 给被租约围栏拒绝的占用态数据面写入补一条脊柱事件（MISON-27 回放的
// fenced_reject 标记）。独立事务：被拒的业务事务已回滚，痕迹不能陪葬。调用方只在
// fenced/lease_expired/lease_missing 且消息属于转录数据面时进入。
// 30s 抑制窗：nack 后旧 daemon 可能还有一段事件队列在排（每条一个 nack），没有窗口就会
// 按事件数刷写脊柱；同一 run 同一拒绝码半分钟最多留一条痕迹。失败只记日志，
// 绝不改写给 daemon 的 nack。
func (s *Service) RecordLeaseReject(ctx context.Context, sub authz.Subject, runID, msgType, code string) error {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return err
	}
	return s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: runID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", runID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if err := requireAgentOwnsRun(sub, run); err != nil {
			return err
		}
		var lastTS time.Time
		lerr := tx.QueryRow(ctx,
			`SELECT ts FROM event
			 WHERE workspace_id = $1 AND run_id = $2 AND verb = 'run.fenced_reject' AND reason = $3
			 ORDER BY seq DESC LIMIT 1`, wsID, runID, code).Scan(&lastTS)
		if lerr == nil && s.now().Sub(lastTS) < 30*time.Second {
			return nil // 抑制窗内已留痕
		}
		_, aerr := s.appendAudit(ctx, tx, wsID, sub, "run.fenced_reject", "run", run.ID, run.ID, code,
			map[string]any{"msg_type": msgType})
		return aerr
	})
}

// RunEventInput 是一条 daemon 转录事件的上报。
type RunEventInput struct {
	RunID   string
	Epoch   int64
	Seq     int64
	Kind    string
	Payload json.RawMessage
}

// ReportRunEvent 落一条 daemon 转录事件。返回 deduped=true 表示该 seq 已入库（断线重放），
// 调用侧把它当成功应答（ack）而不是错误。preparing 的 run 收到首个事件即转 working。
func (s *Service) ReportRunEvent(ctx context.Context, sub authz.Subject, in RunEventInput) (deduped bool, err error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return false, err
	}
	if in.Seq <= 0 {
		return false, errInvalid("seq_required", "run 事件 seq 必须为正数")
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" || len(kind) > 64 {
		return false, errInvalid("kind_invalid", "run 事件 kind 缺失或过长")
	}
	payload := []byte(in.Payload)
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	if len(payload) > maxRunEventPayload {
		return false, errInvalid("payload_too_large", "单条事件超过大小上限，应由 daemon 分块/截断后上报（MISON-41）")
	}
	if !json.Valid(payload) {
		return false, errInvalid("payload_invalid", "事件 payload 不是合法 JSON")
	}
	// 分块封套的自报头要核（MISON-41）：计数/区间/哈希形态/未截断必须全留。
	// 未核的自报值直接进证据链等于让 daemon 自己给自己发证明。
	if meta, ok := protocol.ChunkMetaOf(payload); ok {
		if cerr := protocol.ValidateChunk(meta, maxRunEventPayload); cerr != nil {
			return false, errInvalid("chunk_invalid", cerr.Error())
		}
	}
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: in.RunID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", in.RunID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if err := requireAgentOwnsRun(sub, run); err != nil {
			return err
		}
		if !domain.WindingDown(run.State) {
			return errConflict("run_not_occupied", "run 不在占用态，拒绝写入事件").
				withDetails("run_id", run.ID, "state", run.State)
		}
		if err := s.fence(ctx, tx, sub, run, &in.Epoch, ""); err != nil {
			return err
		}
		if _, ierr := q.InsertDaemonRunEvent(ctx, sqlc.InsertDaemonRunEventParams{
			RunID: run.ID, Seq: in.Seq, Kind: kind, Payload: payload, Attempt: run.Attempt,
		}); ierr != nil {
			if errors.Is(ierr, pgx.ErrNoRows) {
				deduped = true
				return nil
			}
			return newError(httpStatusInternal, "insert_run_event", ierr.Error())
		}
		if run.State == domain.RunPreparing {
			res, terr := s.applyRunTransition(ctx, tx, q, wsID, sub, run, TransitionInput{
				To: domain.RunWorking, Reason: "daemon 上报首个转录事件",
				LeaseEpoch: &in.Epoch, RuntimeID: derefStr(run.RuntimeID),
			})
			if terr != nil {
				return terr
			}
			if res.err() != nil {
				// 迁移被状态机拒绝不拖累事件本身（事件已落库，下次心跳/续租会暴露状态问题）。
				return nil
			}
		}
		return nil
	})
	return deduped, err
}

// RunUsageInput 是一次用量上报（对应 run.usage 上行）。
type RunUsageInput struct {
	RunID        string
	Epoch        int64
	Seq          int64
	Model        string
	ProviderID   string
	InputTokens  int64
	OutputTokens int64
	CacheRead    int64
	CostMicrousd int64
	UnknownCost  bool
}

// ReportRunUsage 落用量：先以 kind='usage' 事件占 (run_id,seq) 去重位，插入成功才累加
// 到 run_usage。重放同一 seq 不会重复计费（SPEC-P1-03 §2）。
func (s *Service) ReportRunUsage(ctx context.Context, sub authz.Subject, in RunUsageInput) (applied bool, err error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return false, err
	}
	if in.Seq <= 0 {
		return false, errInvalid("seq_required", "usage seq 必须为正数")
	}
	if in.InputTokens < 0 || in.OutputTokens < 0 || in.CacheRead < 0 || in.CostMicrousd < 0 {
		return false, errInvalid("usage_negative", "用量字段不能为负")
	}
	payload, _ := json.Marshal(map[string]any{
		"model": in.Model, "provider_id": in.ProviderID,
		"input_tokens": in.InputTokens, "output_tokens": in.OutputTokens,
		"cache_read_input_tokens": in.CacheRead, "cost_microusd": in.CostMicrousd,
		"unknown_cost": in.UnknownCost,
	})
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: in.RunID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", in.RunID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if err := requireAgentOwnsRun(sub, run); err != nil {
			return err
		}
		if !domain.WindingDown(run.State) {
			return errConflict("run_not_occupied", "run 不在占用态，拒绝上报用量")
		}
		if err := s.fence(ctx, tx, sub, run, &in.Epoch, ""); err != nil {
			return err
		}
		if _, ierr := q.InsertDaemonRunEvent(ctx, sqlc.InsertDaemonRunEventParams{
			RunID: run.ID, Seq: in.Seq, Kind: "usage", Payload: payload, Attempt: run.Attempt,
		}); ierr != nil {
			if errors.Is(ierr, pgx.ErrNoRows) {
				applied = false // 重放：计费幂等，不重复累加
				return nil
			}
			return newError(httpStatusInternal, "insert_usage_event", ierr.Error())
		}
		unknown := in.UnknownCost
		if in.CostMicrousd == 0 {
			unknown = true
		}
		if _, uerr := q.ApplyRunUsage(ctx, sqlc.ApplyRunUsageParams{
			RunID: run.ID, InTok: in.InputTokens, OutTok: in.OutputTokens,
			CacheReadTok: in.CacheRead, ProviderID: optStr(in.ProviderID),
			UnknownCost: unknown, Model: optStr(in.Model), CostMicrousd: optInt8(in.CostMicrousd),
		}); uerr != nil {
			return newError(httpStatusInternal, "apply_run_usage", uerr.Error())
		}
		// MISON-23：用量落库与成本核验同一事务——要么一起成功，要么一起回滚重传，
		// 不允许出现"有用量、核验行缺失/半写"的静默中间态。
		if _, cerr := s.verifyRunCostTx(ctx, q, wsID, run); cerr != nil {
			return cerr
		}
		// MISON-18：用量入账后评估软性预算告警（同事务）。告警只写台账与通知，
		// 不影响本次上报的成立；评估出错随整体回滚，daemon 重连重放同 seq 可重试。
		if berr := s.evaluateBudgetAlertsTx(ctx, q, wsID, run.ID); berr != nil {
			return berr
		}
		applied = true
		return nil
	})
	return applied, err
}

// RunAttachInput 是断线重连后的 run.attach。
type RunAttachInput struct {
	RunID string
	Epoch int64
}

// RunAttachResult 告诉 daemon 该 run 的当前态与已落库的最大 seq，据此裁剪重放队列。
type RunAttachResult struct {
	RunState       string
	StoredMaxSeq   int64
	LeaseEpoch     int64
	LeaseExpiresAt time.Time
	// Control 非空表示该 run 有待生效的取消/打断意图（MISON-41）：重连的 daemon
	// 不必等补投，attach 应答就带回原始意图（与意图事件同一 request_id）。
	Control *RunControlCommand
	// ControlKind 是 Control 的类型（cancel | interrupt）。
	ControlKind string
}

// AttachRun 校验 epoch 后返回 run 现状与已落库最大 daemon seq（只读）。
func (s *Service) AttachRun(ctx context.Context, sub authz.Subject, in RunAttachInput) (RunAttachResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return RunAttachResult{}, err
	}
	var out RunAttachResult
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: in.RunID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", in.RunID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if err := requireAgentOwnsRun(sub, run); err != nil {
			return err
		}
		// 已收口的 run（服务端把它落定终态，daemon 却可能还以为在跑）：attach 不报错，
		// 回一条取消指令把本地进程收掉——否则"取消已被租约过期兜底完成"的 run 会在
		// daemon 上继续跑到自然结束（MISON-41）。
		if domain.Terminal(run.State) || run.State == domain.RunReview || run.State == domain.RunFailed {
			lease, _ := q.GetLease(ctx, run.ID)
			maxSeq, merr := q.MaxDaemonRunEventSeq(ctx, run.ID)
			if merr != nil {
				return newError(httpStatusInternal, "max_daemon_seq", merr.Error())
			}
			cmd := RunControlCommand{
				RunID: run.ID, Source: "system", Reason: "run_already_" + run.State, Epoch: lease.Epoch,
			}
			out = RunAttachResult{
				RunState: run.State, StoredMaxSeq: maxSeq,
				LeaseEpoch: lease.Epoch, LeaseExpiresAt: lease.ExpiresAt,
				Control: &cmd, ControlKind: stopKindCancel,
			}
			return nil
		}
		if !domain.WindingDown(run.State) {
			return errConflict("run_not_occupied", "run 不在占用态，无需 attach").
				withDetails("state", run.State)
		}
		if err := s.fence(ctx, tx, sub, run, &in.Epoch, ""); err != nil {
			return err
		}
		maxSeq, err := q.MaxDaemonRunEventSeq(ctx, run.ID)
		if err != nil {
			return newError(httpStatusInternal, "max_daemon_seq", err.Error())
		}
		lease, err := q.GetLease(ctx, run.ID)
		if err != nil {
			return newError(httpStatusInternal, "get_lease", err.Error())
		}
		out = RunAttachResult{
			RunState: run.State, StoredMaxSeq: maxSeq,
			LeaseEpoch: lease.Epoch, LeaseExpiresAt: lease.ExpiresAt,
		}
		// 取消中 / 已中断的 run：把待生效的控制意图随 attach 应答带回（MISON-41）。
		if cmd, ok := s.controlForRun(ctx, run); ok {
			out.Control = &cmd
			out.ControlKind = stopControlType(run.State)
		}
		return nil
	})
	return out, err
}

// RunDoneInput 是 run.done 上行的落点。
type RunDoneInput struct {
	RunID    string
	Epoch    int64
	Evidence EvidenceInput
}

// RunDone 把 run 落到 review（证据过核验门才进，默认拒绝）。对已完成 run 的重放幂等返回。
func (s *Service) RunDone(ctx context.Context, sub authz.Subject, in RunDoneInput) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	cur, err := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: in.RunID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Run{}, errNotFound("run", in.RunID)
		}
		return sqlc.Run{}, newError(httpStatusInternal, "get_run", err.Error())
	}
	if err := requireAgentOwnsRun(sub, cur); err != nil {
		return sqlc.Run{}, err
	}
	// 断线重放/重连重发 run.done：run 已结束则幂等成功，不报错也不重复迁移。
	// 终态成本核验由 TransitionRun 出口单点触发（见 run.go），重放路径不再补核。
	// cancelling/cancelled（取消先到）同样吸收：先到者为准，不产生第二个终态，
	// 取消回执（run.cancelled）负责把它收成 cancelled（MISON-41）。
	switch cur.State {
	case domain.RunReview, domain.RunMerged, domain.RunCancelling, domain.RunCancelled:
		return cur, nil
	}
	ev := in.Evidence
	// 返修 F8：本场若有超限转录，收尾时核分块是否齐、正文与自报哈希是否一致，
	// 缺口落成 chunk_incomplete 留痕（不阻断收尾，但必须查得到）。
	if cerr := s.checkRunChunkIntegrity(ctx, wsID, in.RunID); cerr != nil {
		s.logf("service: run %s 分块完整性核验未能执行: %v", in.RunID, cerr)
	}
	// MISON-37（联合验收发现的缺陷）：WS 的 run.done 是证据投递，不是核验来源自称。
	// 原来缺省盖 VerifiedByDaemon 会让 ci_mode=ci 的 daemon done 永远撞上
	// verifier 的 daemon_self_attested 拒绝（生产链路进不了 Review）。缺省留空即
	// "来源由服务端核验判定"：ci 走 VCS 回读、none 走隔离执行降级（verdict 记 daemon）；
	// HTTP transitions 里显式自称 verified_by=daemon 的调用仍按自报拒绝。
	return s.TransitionRun(ctx, sub, in.RunID, TransitionInput{
		To: domain.RunReview, Evidence: &ev, LeaseEpoch: &in.Epoch,
		RuntimeID: derefStr(cur.RuntimeID), Reason: ev.Summary,
	})
}

// RunFailedInput 是 run.failed 上行的落点。
type RunFailedInput struct {
	RunID     string
	Epoch     int64
	Reason    string
	Retryable bool
}

// DaemonRunFailed 把占用态 run 落到 failed（retryable 版本可被重新入队重试）。
func (s *Service) DaemonRunFailed(ctx context.Context, sub authz.Subject, in RunFailedInput) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	cur, err := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: in.RunID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Run{}, errNotFound("run", in.RunID)
		}
		return sqlc.Run{}, newError(httpStatusInternal, "get_run", err.Error())
	}
	if err := requireAgentOwnsRun(sub, cur); err != nil {
		return sqlc.Run{}, err
	}
	if !domain.Occupied(cur.State) {
		return cur, nil // 终态重放：幂等
	}
	if cur.State == domain.RunCancelling {
		// 取消中：failed 没有从 cancelling 出发的边，回执由 run.cancelled 收口
		// （cancel 先到者为准）；这里吸收而不是 nack，免得 daemon 把正常竞态当失败。
		return cur, nil
	}
	// 终态成本核验由 TransitionRun 出口单点触发（见 run.go）；failed 也是本轮收尾，
	// retryable 重试成功后终态核验会按新用量指纹重锚。
	return s.TransitionRun(ctx, sub, in.RunID, TransitionInput{
		To: domain.RunFailed, Reason: in.Reason, LeaseEpoch: &in.Epoch,
		RuntimeID: derefStr(cur.RuntimeID), Retryable: in.Retryable,
	})
}

// runEventChunkIncomplete 是分块留痕核验发现缺口时落的 server 事件 kind（返修 F8）。
const runEventChunkIncomplete = "chunk_incomplete"

// chunkIntegrityFinding 是一条缺口留痕：写清哪一场分块、缺哪几块、送到的正文与
// 自报是否一致，让"这里被截了"不只依赖 daemon 自报，服务端也能自己算一遍。
type chunkIntegrityFinding struct {
	EventKind        string `json:"event_kind"`
	FullSHA256       string `json:"full_sha256"`
	Count            int    `json:"count"`
	Received         int    `json:"received"`
	MissingIndexes   []int  `json:"missing_indexes,omitempty"`
	DuplicateIndexes []int  `json:"duplicate_indexes,omitempty"`
	KeptBytes        int    `json:"kept_bytes"`
	ActualKeptBytes  int    `json:"actual_kept_bytes"`
	KeptSHA256       string `json:"kept_sha256"`
	ActualKeptSHA256 string `json:"actual_kept_sha256"`
	Reason           string `json:"reason"`
}

// checkRunChunkIntegrity 在 run 收尾时核验超限事件的分块：count 块是否齐、同一场的
// 自报头是否互相一致、实际送到的正文拼起来是否等于声明的 kept_sha256。
//
// 逐块受理时只跑 ValidateChunk（形态合法），这挡不住"少送一块"或"自报的 kept_sha256
// 与送到的内容不符"（MISON-41 返修 F8）。发现缺口只落留痕与日志、不改迁移结果——
// run 该进 review 还进 review，但转录缺了哪一段必须查得到。
func (s *Service) checkRunChunkIntegrity(ctx context.Context, wsID, runID string) error {
	rows, err := s.q().ListRunEventChunkRows(ctx, runID)
	if err != nil {
		return newError(httpStatusInternal, "list_chunk_rows", err.Error())
	}
	if len(rows) == 0 {
		return nil
	}
	type chunkGroup struct {
		src      string
		kind     string
		meta     protocol.ChunkMeta
		seen     map[int]int
		text     []byte
		headDiff bool
		lastSeq  int64
		full     bool
	}
	// 按 (src, seq) 连续性切组（返修 N3）：一条超限事件的块是同一事件泵连号送出的，
	// 所以"同流 + 连号 + 同一场（kind/full_sha256）+ 还没数齐"才算同一场分块。只按
	// kind+full_sha256 分组会把同一 run 里两次内容完全相同的超限输出并成一组，
	// 于是每块都"重复"——台账其实是完整的，却被报 duplicate_indexes 误报。
	var groups []*chunkGroup
	var cur *chunkGroup
	for _, row := range rows {
		meta, ok := protocol.ChunkMetaOf(row.Payload)
		if !ok {
			continue
		}
		kind := meta.Kind
		if kind == "" {
			kind = row.Kind
		}
		if cur == nil || cur.full || cur.src != row.Src || cur.kind != kind ||
			cur.meta.FullSHA256 != meta.FullSHA256 || row.Seq != cur.lastSeq+1 {
			cur = &chunkGroup{src: row.Src, kind: kind, meta: meta, seen: map[int]int{}}
			groups = append(groups, cur)
		}
		g := cur
		g.lastSeq = row.Seq
		if g.meta.Count != meta.Count || g.meta.KeptBytes != meta.KeptBytes || g.meta.KeptSHA256 != meta.KeptSHA256 {
			g.headDiff = true
		}
		g.seen[meta.Index]++
		var envelope struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(row.Payload, &envelope) == nil {
			g.text = append(g.text, envelope.Text...)
		}
		if len(g.seen) >= g.meta.Count {
			g.full = true
		}
	}
	var findings []chunkIntegrityFinding
	for _, g := range groups {
		var missing, dup []int
		for i := 0; i < g.meta.Count; i++ {
			switch g.seen[i] {
			case 0:
				missing = append(missing, i)
			case 1:
			default:
				dup = append(dup, i)
			}
		}
		actual := protocol.ChunkSHAOf(g.text)
		reason := ""
		switch {
		case len(missing) > 0:
			reason = "missing_indexes"
		case g.headDiff:
			reason = "header_mismatch"
		case len(dup) > 0:
			reason = "duplicate_indexes"
		case actual != g.meta.KeptSHA256:
			reason = "kept_sha256_mismatch"
		}
		if reason == "" {
			continue
		}
		findings = append(findings, chunkIntegrityFinding{
			EventKind: g.kind, FullSHA256: g.meta.FullSHA256, Count: g.meta.Count,
			Received: len(g.seen), MissingIndexes: missing, DuplicateIndexes: dup,
			KeptBytes: g.meta.KeptBytes, ActualKeptBytes: len(g.text),
			KeptSHA256: g.meta.KeptSHA256, ActualKeptSHA256: actual, Reason: reason,
		})
	}
	if len(findings) == 0 {
		return nil
	}
	for _, f := range findings {
		s.logf("service: run %s 超限分块留痕不完整（%s）count=%d received=%d missing=%v kept=%d actual=%d",
			runID, f.Reason, f.Count, f.Received, f.MissingIndexes, f.KeptBytes, f.ActualKeptBytes)
	}
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		for _, f := range findings {
			if aerr := s.appendServerEventTx(ctx, q, runID, runEventChunkIncomplete, f); aerr != nil {
				return aerr
			}
		}
		return nil
	})
	return err
}

func optInt8(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return &v
}
