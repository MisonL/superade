// Package daemon 是 SuperADE daemon 侧客户端（MISON-10）：
// 连接 server WS → 注册 runtime 能力 → 认领 offer → 拉起本机 harness
// （MISON-31 起经 registry 多适配器选型：Claude Code / Qwen Code，--harness auto 按优先级探测）
// → 把转录事件/用量/结论按 seq 上报并等 ack → 断线后 run.attach 续传。
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"github.com/superade/superade/internal/daemon/gc"
	"github.com/superade/superade/internal/daemon/isolation"
	"github.com/superade/superade/internal/daemon/protocol"
	"github.com/superade/superade/internal/harness"
	"github.com/superade/superade/internal/ids"
)

// Config 是 daemon 的运行参数。
type Config struct {
	ServerURL   string // ws://host/api/v1/daemon/ws
	Token       string // agent token
	WorkspaceID string
	RuntimeName string
	Slots       int
	// HarnessName 是 harness 选择："" 或 "auto" = 按 Registry 注册顺序自动选型
	// （MISON-31，探测通过的第 1 个为主）；显式名称 = 只用该 harness（Registry 里
	// 必须存在，且探测失败即启动失败，不静默换）。无 Registry 时保留 MISON-10
	// 的单适配器语义（"" 取 Adapter.Name()）。
	HarnessName string
	Adapter     harness.Adapter
	// Registry 非空时启用多 harness 注册表（cmd/daemon 与 superade daemon start
	// 构造 StandardRegistry）：hello 按优先级上报全部探测通过的 harness，
	// run.prepare.harness 由服务端点名、daemon 从表里取对应适配器。
	Registry *harness.Registry

	Workdir     string // 每个 run 的工作目录建在 Workdir/<run_id>
	RepoDir     string // 本机已有仓库路径：每个 run 从它 git worktree add 出独立工作目录
	RepoURL     string // 远程仓库地址（RepoDir 为空时 git clone）
	Branch      string
	TestCmd     string // 完成后在 workdir 里执行的声明测试命令
	IdleTimeout time.Duration
	WallTimeout time.Duration
	Log         *log.Logger

	// MISON-12 OS 级最小隔离：EgressAllow 为 per-run 出网主机 allowlist
	// （模型 API 域 + 所绑 VCS 域；空 = 不启用代理，沿用现状）；EnvAllow 为
	// 允许透传给 harness 的变量名；RunUID 在 root 下启用降权运行。
	EgressAllow []string
	EnvAllow    []string
	RunUID      *uint32

	// HeartbeatEvery 心跳间隔；测试可调小。
	HeartbeatEvery time.Duration
	// ReconnectBackoff 重连退避起点；测试可调小。
	ReconnectBackoff time.Duration
	// StopGrace 是取消/打断收进程树时每一级信号（SIGINT→SIGTERM→SIGKILL）的宽限期；
	// 零值取 2s。测试注入小值以确定性驱动升级链（MISON-41）。
	StopGrace time.Duration

	// MISON-40 工作副本回收：GCInterval 是孤儿巡检间隔（0 = 默认 30m；<0 = 关掉巡检，
	// 终态即时回收仍生效）；GCRetention 是孤儿保留窗口（0 = 默认 24h；<0 = 租约过期即收）。
	GCInterval  time.Duration
	GCRetention time.Duration
}

// Client 是 daemon 客户端。
type Client struct {
	cfg Config
	log *log.Logger
	// state 是跨连接保留的运行态（断线重连续传用）。
	mu     sync.Mutex
	runs   map[string]*runHandle
	conn   *wsConn
	connCh chan struct{} // conn 就绪信号（重连后唤醒等待者）

	// MISON-41：控制意图的迟到回执。run 句柄已结束时服务端可能还在补投取消
	// （重连补投/重试），这里留一小份"刚收掉的 run"记录，让重投能拿到同一结论
	// 而不是被当成没见过的 run。
	reaped map[string]reapedRecord

	// MISON-31 harness 选型态：entries 是优先级序的候选集；detected/primary 随
	// 每次 hello 的探测结果刷新（runLoop 按 run.prepare 点名的 harness 取适配器）。
	entries  []harnessEntry
	detected map[string]harnessEntry
	primary  string
	// maxEventPayload 是 welcome 协商的单事件上限（0 = 用协议默认值，MISON-41）。
	maxEventPayload atomic.Int64
}

// harnessEntry 是一个候选适配器；label 是 hello/run.prepare 协议里用的 harness 名。
type harnessEntry struct {
	label   string
	adapter harness.Adapter
}

// New 校验配置并建客户端。
func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.ServerURL) == "" || strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.New("daemon: ServerURL 与 Token 必填")
	}
	entries, err := normalizeHarnesses(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Slots <= 0 {
		cfg.Slots = 1
	}
	if cfg.Workdir == "" {
		// MISON-40：默认根固定为 <临时目录>/superade-daemon，而不是每次 MkdirTemp 的随机目录——
		// 进程崩溃/被杀留下的工作副本要在下次启动的同一根下才能被启动 GC 收掉（随机根等于永久失联）。
		cfg.Workdir = filepath.Join(os.TempDir(), "superade-daemon")
	}
	// GC 根规范化（绝对路径 + 解析 symlink，macOS 的 /var → /private/var）：daemon 拼出来的
	// 工作目录路径与 gc 包的越界判定必须同一口径，否则根下路径会因符号链接被误判为越界。
	if abs, err := filepath.Abs(cfg.Workdir); err == nil {
		cfg.Workdir = abs
	}
	if err := os.MkdirAll(cfg.Workdir, 0o700); err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(cfg.Workdir); err == nil {
		cfg.Workdir = real
	}
	if cfg.GCInterval == 0 {
		cfg.GCInterval = 30 * time.Minute
	}
	if cfg.GCRetention == 0 {
		cfg.GCRetention = gc.DefaultRetention
	}
	if cfg.HeartbeatEvery <= 0 {
		cfg.HeartbeatEvery = 15 * time.Second
	}
	if cfg.ReconnectBackoff <= 0 {
		cfg.ReconnectBackoff = 500 * time.Millisecond
	}
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = 2 * time.Second
	}
	lg := cfg.Log
	if lg == nil {
		lg = log.Default()
	}
	return &Client{cfg: cfg, log: lg, runs: map[string]*runHandle{}, reaped: map[string]reapedRecord{},
		connCh: make(chan struct{}, 1), entries: entries}, nil
}

// normalizeHarnesses 把 Config 的 Adapter/Registry/HarnessName 归一为优先级候选集。
func normalizeHarnesses(cfg Config) ([]harnessEntry, error) {
	want := strings.TrimSpace(cfg.HarnessName)
	if cfg.Registry != nil && len(cfg.Registry.OrderedAdapters()) > 0 {
		if want == "" || want == "auto" {
			out := make([]harnessEntry, 0, len(cfg.Registry.OrderedAdapters()))
			for _, a := range cfg.Registry.OrderedAdapters() {
				out = append(out, harnessEntry{label: a.Name(), adapter: a})
			}
			return out, nil
		}
		a, ok := cfg.Registry.Get(want)
		if !ok {
			return nil, fmt.Errorf("daemon: registry 中没有 harness %q（已注册: %s）",
				want, strings.Join(cfg.Registry.Names(), ", "))
		}
		return []harnessEntry{{label: want, adapter: a}}, nil
	}
	if cfg.Adapter == nil {
		return nil, errors.New("daemon: 需要 harness Adapter 或 Registry")
	}
	if want == "" || want == "auto" {
		want = cfg.Adapter.Name()
	}
	return []harnessEntry{{label: want, adapter: cfg.Adapter}}, nil
}

// Run 是 daemon 主循环：连接 → 服务 → 断线重连，直到 ctx 结束。
// MISON-40：并行跑工作副本 GC（启动即一轮收崩溃残留，之后按 GCInterval 巡检）。
func (c *Client) Run(ctx context.Context) error {
	if c.cfg.GCInterval > 0 {
		go c.gcLoop(ctx)
	}
	backoff := c.cfg.ReconnectBackoff
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := c.serve(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.log.Printf("daemon: 连接结束（%v），%s 后重连", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

// serve 跑一次连接生命周期（hello → welcome → 事件循环），断线返回错误。
func (c *Client) serve(ctx context.Context) error {
	conn, err := c.dial(ctx)
	if err != nil {
		return err
	}
	defer conn.close()

	// 1) hello / welcome：逐候选探测（能力协商），只上报可用 harness，
	//    列表顺序即 daemon 侧优先级（服务端 run.prepare 默认点名第 1 个）。
	infos, detected, primary, err := c.detectHarnesses(ctx)
	if err != nil {
		return err
	}
	hello := protocol.HelloPayload{
		ProtocolVersion: protocol.Version, RuntimeName: c.cfg.RuntimeName,
		OS: runtime.GOOS, Arch: runtime.GOARCH, Slots: c.cfg.Slots,
		Harnesses: infos,
	}
	if err := conn.send(protocol.TypeHello, hello); err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	// 握手应答是 welcome（不是 ack）：在 inbound 上等它。
	wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
	welcomeEnv, err := conn.waitInbound(wctx, protocol.TypeWelcome)
	wcancel()
	if err != nil {
		return fmt.Errorf("welcome: %w", err)
	}
	var welcome protocol.WelcomePayload
	if err := json.Unmarshal(welcomeEnv.Payload, &welcome); err != nil {
		return fmt.Errorf("welcome decode: %w", err)
	}
	if welcome.ProtocolVersion != protocol.Version {
		return fmt.Errorf("server protocol %q 不兼容", welcome.ProtocolVersion)
	}
	if welcome.MaxEventPayloadBytes > 0 {
		c.maxEventPayload.Store(int64(welcome.MaxEventPayloadBytes))
	}
	c.setConn(conn)
	c.mu.Lock()
	c.detected, c.primary = detected, primary
	c.mu.Unlock()

	// 2) 重连续传：对仍在跑的 run 发 run.attach，按服务端已落库 seq 裁剪重放。
	c.resumeActiveRuns(ctx, conn)

	// 3) 心跳 + 事件循环
	hb := time.NewTicker(c.cfg.HeartbeatEvery)
	defer hb.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-conn.done:
			return errors.New("连接断开")
		case <-hb.C:
			go func() {
				hctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_, _ = conn.call(hctx, protocol.TypeHeartbeat, protocol.HeartbeatMsg{
					Busy: c.busyCount(), Slots: c.cfg.Slots,
				})
			}()
		case env := <-conn.inbound:
			c.route(conn, env)
		}
	}
}

func (c *Client) dial(ctx context.Context) (*wsConn, error) {
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+c.cfg.Token)
	if c.cfg.WorkspaceID != "" {
		hdr.Set("X-Workspace-ID", c.cfg.WorkspaceID)
	}
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	ws, _, err := d.DialContext(ctx, c.cfg.ServerURL, hdr)
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(protocol.MaxPayloadBytes * 2)
	conn := &wsConn{ws: ws, pending: map[string]chan protocol.Envelope{},
		inbound: make(chan protocol.Envelope, 32), done: make(chan struct{})}
	go conn.readLoop()
	return conn, nil
}

func (c *Client) setConn(conn *wsConn) {
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	select {
	case c.connCh <- struct{}{}:
	default:
	}
}

// waitConn 等一条可用连接（断线重连后 runLoop 用它继续上报）。
func (c *Client) waitConn(ctx context.Context) (*wsConn, error) {
	for {
		c.mu.Lock()
		conn := c.conn
		c.mu.Unlock()
		if conn != nil && !conn.isClosed() {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.connCh:
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (c *Client) busyCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, rh := range c.runs {
		if !rh.finished.Load() {
			n++
		}
	}
	return n
}

// route 把下行消息分派给对应 run 的处理协程。
func (c *Client) route(conn *wsConn, env protocol.Envelope) {
	runID := payloadRunID(env)
	if env.Type == protocol.TypeClaimOffer {
		var offer protocol.ClaimOfferPayload
		if json.Unmarshal(env.Payload, &offer) == nil {
			runID = offer.RunID
		}
	}
	c.mu.Lock()
	rh := c.runs[runID]
	c.mu.Unlock()
	if rh == nil {
		switch env.Type {
		case protocol.TypeClaimOffer:
			// 没在跟的 run：新 offer 起新协程。
			var offer protocol.ClaimOfferPayload
			if err := json.Unmarshal(env.Payload, &offer); err != nil {
				return
			}
			rh = c.newRunHandle(offer)
			go c.runLoop(conn, rh)
		case protocol.TypeRunCancel, protocol.TypeRunInterrupt:
			// 取消/打断落在已经没有句柄的 run 上（daemon 重启、或 run 已结束而服务端
			// 还在补投）：没有执行体可收，照样回执让服务端收口（MISON-41）。
			go c.ackStopWithoutHandle(env)
		}
		return
	}
	select {
	case rh.in <- env:
	default:
	}
}

// stopFromEnv 解出一条取消/打断控制帧；非控制帧返回 ok=false。
func (c *Client) stopFromEnv(env protocol.Envelope) (*stopRequest, bool) {
	switch env.Type {
	case protocol.TypeRunCancel:
		p, err := protocol.DecodePayload[protocol.RunCancelPayload](env)
		if err != nil {
			return nil, false
		}
		return &stopRequest{
			kind: env.Type, requestID: p.RequestID, source: p.Source, reason: p.Reason, epoch: p.LeaseEpoch,
			runID: extractRunID(env),
		}, true
	case protocol.TypeRunInterrupt:
		p, err := protocol.DecodePayload[protocol.RunInterruptPayload](env)
		if err != nil {
			return nil, false
		}
		return &stopRequest{
			kind: env.Type, requestID: p.RequestID, source: p.Source, reason: p.Reason, epoch: p.LeaseEpoch,
			runID: extractRunID(env),
		}, true
	}
	return nil, false
}

func extractRunID(env protocol.Envelope) string { return payloadRunID(env) }

// ackStopWithoutHandle 给"没有本地句柄"的取消/打断回执：有近期收口记录就原样复述
// 结论（重投不产生第二种说法）；没有记录就如实报 no_record——且**不能**报"收干净"。
//
// 为什么 no_record 必须是 tree_gone=false（Verifier 返修 F2）：daemon 自身没有任何启动期
// 孤儿回收，而 harness 子进程是用 Setpgid 自成一组起的，daemon 被杀/重启时它们不会跟着
// 死。新 daemon 对一场没见过的 run 什么都不知道，报 tree_gone=true 等于在审计脊柱上
// 写一条"进程树已收干净"，而机器上那组进程可能还在跑。按未确认收干净上报（residual
// 取 1 作下界），服务端落 last_error_code=cancel_residual_process，让"这次没确认到"
// 在 run 行与回放里看得见。
func (c *Client) ackStopWithoutHandle(env protocol.Envelope) {
	req, ok := c.stopFromEnv(env)
	if !ok {
		return
	}
	runID := extractRunID(env)
	c.mu.Lock()
	rec, seen := c.reaped[runID]
	c.mu.Unlock()
	escalation, treeGone, residual, epoch, requestID, source, reason :=
		escalationNoRecord, false, 1, req.epoch, req.requestID, req.source, req.reason
	if seen {
		escalation, treeGone, residual, epoch = rec.escalation, rec.treeGone, rec.residual, rec.epoch
		if requestID == "" {
			requestID = rec.requestID
		}
		if source == "" {
			source = rec.source
		}
		if reason == "" {
			reason = rec.reason
		}
	}
	typ, payload := stopAckMessage(req.kind, runID, epoch, requestID, source, reason,
		escalation, treeGone, residual, "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.callWithReconnect(ctx, typ, payload); err != nil {
		c.log.Printf("daemon: run %s 的补投 %s 回执上报失败: %v", runID, env.Type, err)
		return
	}
	if !seen {
		c.rememberReaped(runID, &stopRequest{kind: req.kind, requestID: requestID, source: source, reason: reason, epoch: epoch},
			harness.ReapResult{Escalation: escalation, TreeGone: treeGone, ResidualPIDs: residual})
	}
}

// stopAckMessage 组一条取消/打断回执的上行消息。
func stopAckMessage(reqKind, runID string, epoch int64, requestID, source, reason, escalation string,
	treeGone bool, residual int, sessionRef string) (string, any) {
	if reqKind == protocol.TypeRunInterrupt {
		return protocol.TypeRunInterrupted, protocol.RunInterruptedMsg{
			RunID: runID, LeaseEpoch: epoch, RequestID: requestID, Source: source, Reason: reason,
			Escalation: escalation, TreeGone: treeGone, ResidualPIDs: residual, SessionRef: sessionRef,
		}
	}
	return protocol.TypeRunCancelled, protocol.RunCancelledMsg{
		RunID: runID, LeaseEpoch: epoch, RequestID: requestID, Source: source, Reason: reason,
		Escalation: escalation, TreeGone: treeGone, ResidualPIDs: residual,
	}
}

// rememberReaped 留一条近期收口记录（有界：只留最近 128 条），供迟到的重投配平。
func (c *Client) rememberReaped(runID string, req *stopRequest, res harness.ReapResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reaped == nil {
		c.reaped = map[string]reapedRecord{}
	}
	if len(c.reaped) >= 128 {
		for id, r := range c.reaped {
			if time.Since(r.at) > 30*time.Minute {
				delete(c.reaped, id)
			}
		}
		if len(c.reaped) >= 128 { // 都还新鲜：清掉最旧的一条，保持有界
			var oldestID string
			var oldest time.Time
			for id, r := range c.reaped {
				if oldestID == "" || r.at.Before(oldest) {
					oldestID, oldest = id, r.at
				}
			}
			delete(c.reaped, oldestID)
		}
	}
	kind := protocol.TypeRunCancelled
	if req.kind == protocol.TypeRunInterrupt {
		kind = protocol.TypeRunInterrupted
	}
	c.reaped[runID] = reapedRecord{
		kind: kind, epoch: req.epoch, requestID: req.requestID,
		source: req.source, reason: req.reason,
		escalation: res.Escalation, treeGone: res.TreeGone, residual: res.ResidualPIDs,
		at: time.Now(),
	}
}

func payloadRunID(env protocol.Envelope) string {
	var probe struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(env.Payload, &probe)
	return probe.RunID
}

type runHandle struct {
	runID string
	in    chan protocol.Envelope
	// epoch 由 claim.accept 的 ack 填；之后所有上报都带它（fencing）。
	epoch      atomic.Int64
	seq        atomic.Int64
	ackedSeq   atomic.Int64
	finished   atomic.Bool
	terminal   atomic.Bool // 已把终态结论（done/failed）上报出 attempt：退出即回收工作副本
	mu         sync.Mutex
	journal    []journalEntry // 未确认/重放用的事件日志
	workdir    string
	sessionRef string
	// MISON-12：隔离启用时声明测试命令同样跑在洗除环境/代理/降权之下。
	env      []string
	procAttr *syscall.SysProcAttr

	// MISON-41：取消/打断意图与收口结果。reapOnce 保证进程树只收一次
	// （打断升级成取消时复用同一次收口的结果）。
	stopMu   sync.Mutex
	stop     *stopRequest
	reapRes  *harness.ReapResult
	reapCh   chan struct{}
	reapOnce sync.Once
}

// stopRequest 是一条已生效的取消/打断意图（下行控制帧或 attach 带回）。
type stopRequest struct {
	runID     string
	kind      string // protocol.TypeRunCancel | protocol.TypeRunInterrupt
	requestID string
	source    string
	reason    string
	epoch     int64
}

// setStop 记下控制意图；取消可以覆盖尚未完成的打断（终局意图强于软停）。
func (rh *runHandle) setStop(req *stopRequest) {
	rh.stopMu.Lock()
	defer rh.stopMu.Unlock()
	if rh.stop == nil || (rh.stop.kind == protocol.TypeRunInterrupt && req.kind == protocol.TypeRunCancel) {
		rh.stop = req
	}
}

// getStop 返回当前控制意图（无则 nil）。返回副本，调用方拿去上报不会与并发修改打架。
func (rh *runHandle) getStop() *stopRequest {
	rh.stopMu.Lock()
	defer rh.stopMu.Unlock()
	if rh.stop == nil {
		return nil
	}
	cp := *rh.stop
	return &cp
}

// runReap 只执行一次进程树收口，结果留给 waitReap 取（MISON-41）。
func (rh *runHandle) runReap(fn func() harness.ReapResult) {
	rh.reapOnce.Do(func() {
		res := fn()
		rh.stopMu.Lock()
		rh.reapRes = &res
		rh.stopMu.Unlock()
		close(rh.reapCh)
	})
}

// waitReap 等收口结果；超时返回 ok=false（调用方按"未确认收干净"如实上报）。
func (rh *runHandle) waitReap(timeout time.Duration) (harness.ReapResult, bool) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-rh.reapCh:
		rh.stopMu.Lock()
		defer rh.stopMu.Unlock()
		if rh.reapRes == nil {
			return harness.ReapResult{}, false
		}
		return *rh.reapRes, true
	case <-t.C:
		return harness.ReapResult{}, false
	}
}

// reapedRecord 是"已收掉/已结束"的 run 的迟到回执底账（供重投的取消帧配平）。
type reapedRecord struct {
	kind       string // protocol.TypeRunCancelled | protocol.TypeRunInterrupted
	epoch      int64
	requestID  string
	source     string
	reason     string
	escalation string
	treeGone   bool
	residual   int
	at         time.Time
}

// daemon 侧自产的 escalation 标签（与 harness 的几档并列）。
const (
	escalationNotStarted = "not_started" // harness 还没起起来就收到了取消/打断
	escalationNoRecord   = "no_record"   // daemon 重启后无该 run 的任何记录（执行体已不在）
	escalationTimeout    = "timeout"     // 等收口结果超时：按未确认收干净上报
)

type journalEntry struct {
	Seq  int64
	Kind string
	Raw  json.RawMessage
	At   time.Time
}

func (c *Client) newRunHandle(offer protocol.ClaimOfferPayload) *runHandle {
	rh := &runHandle{runID: offer.RunID, in: make(chan protocol.Envelope, 16), reapCh: make(chan struct{})}
	c.mu.Lock()
	c.runs[offer.RunID] = rh
	c.mu.Unlock()
	return rh
}

func (c *Client) dropRun(runID string) {
	c.mu.Lock()
	delete(c.runs, runID)
	c.mu.Unlock()
}

// resumeActiveRuns 在重连后对未完成的 run 发 run.attach 并重放未被服务端确认的事件。
func (c *Client) resumeActiveRuns(ctx context.Context, conn *wsConn) {
	c.mu.Lock()
	handles := make([]*runHandle, 0, len(c.runs))
	for _, rh := range c.runs {
		handles = append(handles, rh)
	}
	c.mu.Unlock()
	for _, rh := range handles {
		epoch := rh.epoch.Load()
		if epoch == 0 || rh.finished.Load() {
			continue
		}
		attachCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		ack, err := conn.call(attachCtx, protocol.TypeRunAttach, protocol.RunAttachMsg{
			RunID: rh.runID, LeaseEpoch: epoch, LastAckedSeq: rh.ackedSeq.Load(),
		})
		cancel()
		if err != nil {
			c.log.Printf("daemon: run.attach %s 失败: %v", rh.runID, err)
			continue
		}
		var data protocol.RunAttachedData
		if err := decodeAckData(ack, &data); err != nil {
			continue
		}
		// 服务端有待生效的取消/打断（掉线期间下的令）：合成一条同义控制帧投给该
		// run 的处理协程，与下行帧走同一条收口路径（MISON-41）。
		if data.Control != nil {
			c.deliverAttachControl(conn, rh, data)
		}
		rh.mu.Lock()
		entries := append([]journalEntry(nil), rh.journal...)
		rh.mu.Unlock()
		for _, e := range entries {
			if e.Seq <= data.StoredMaxSeq {
				continue
			}
			rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
			_, rerr := conn.call(rctx, protocol.TypeRunEvent, protocol.RunEventMsg{
				RunID: rh.runID, LeaseEpoch: epoch, Seq: e.Seq, Kind: e.Kind, Payload: e.Raw, At: e.At,
			})
			rcancel()
			if rerr != nil {
				c.log.Printf("daemon: 重放 seq=%d 失败: %v", e.Seq, rerr)
				break
			}
			if e.Seq > rh.ackedSeq.Load() {
				rh.ackedSeq.Store(e.Seq)
			}
		}
	}
}

// deliverAttachControl 把 attach 应答里的控制意图转成一条下行同型帧投入 run 队列；
// 队列满或已收口时不阻塞（服务端下次补投仍接得住）。
func (c *Client) deliverAttachControl(conn *wsConn, rh *runHandle, data protocol.RunAttachedData) {
	runID := rh.runID
	typ := protocol.TypeRunCancel
	payload := protocol.RunCancelPayload{
		RunID: runID, RequestID: data.Control.RequestID, Source: data.Control.Source,
		Reason: data.Control.Reason, LeaseEpoch: data.Control.LeaseEpoch,
	}
	if payload.LeaseEpoch == 0 {
		payload.LeaseEpoch = data.LeaseEpoch
	}
	if payload.LeaseEpoch == 0 {
		payload.LeaseEpoch = rh.epoch.Load()
	}
	if data.Control.Type == "interrupt" || data.Control.Type == protocol.TypeRunInterrupt {
		typ = protocol.TypeRunInterrupt
		payload := protocol.RunInterruptPayload{
			RunID: runID, RequestID: data.Control.RequestID, Source: data.Control.Source,
			Reason: data.Control.Reason, LeaseEpoch: payload.LeaseEpoch,
		}
		env, err := protocol.NewEnvelope(typ, "attach-ctrl-"+runID, 0, payload)
		if err == nil {
			c.pushToRun(rh, env)
		}
		return
	}
	env, err := protocol.NewEnvelope(typ, "attach-ctrl-"+runID, 0, payload)
	if err == nil {
		c.pushToRun(rh, env)
	}
}

// pushToRun 把一条下行帧塞进 run 处理队列（满则丢，服务端会重投）。
func (c *Client) pushToRun(rh *runHandle, env protocol.Envelope) {
	select {
	case rh.in <- env:
	default:
		c.log.Printf("daemon: run %s 控制帧入队失败（队列满），等下次补投", rh.runID)
	}
}

// runLoop 处理单个 run：claim → prepare → start → 流式上报 → usage → done/failed。
func (c *Client) runLoop(conn *wsConn, rh *runHandle) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer c.dropRun(rh.runID)
	defer func() {
		rh.finished.Store(true)
	}()

	// 1) 认领（重连后可能已认领：服务端幂等返回同一租约）。
	claimCtx, ccancel := context.WithTimeout(ctx, 10*time.Second)
	ack, err := conn.call(claimCtx, protocol.TypeClaimAccept, protocol.ClaimAcceptPayload{
		OfferID: rh.runID, RunID: rh.runID,
	})
	ccancel()
	if err != nil {
		c.log.Printf("daemon: claim %s 失败: %v", rh.runID, err)
		return
	}
	var accepted protocol.ClaimAcceptedData
	if err := decodeAckData(ack, &accepted); err != nil {
		c.log.Printf("daemon: claim.accepted 解析失败: %v", err)
		return
	}
	rh.epoch.Store(accepted.LeaseEpoch)
	// MISON-27：服务端告知已入库的最大转录 seq，本轮从种子之后继续发号。
	// 打回返工重认领若从 1 重排，新事件会与上一轮在 (run_id,seq,src) 主键相撞、
	// 被重放去重静默吞掉。
	rh.seq.Store(accepted.DaemonSeqSeed)

	// 2) 等 run.prepare
	var prep protocol.RunPreparePayload
	if !c.waitFor(ctx, rh, protocol.TypeRunPrepare, &prep, 30*time.Second) {
		if c.stopAckBeforeStart(rh) {
			return
		}
		c.log.Printf("daemon: run %s 未收到 run.prepare", rh.runID)
		return
	}
	// MISON-12：每 run 隔离单元（0700 目录、env 洗除、出网 allowlist 代理）。
	unit, isoErr := c.prepareUnit(rh.runID)
	if isoErr != nil {
		c.failRun(ctx, rh, "prepare", "isolation_failed", isoErr.Error(), false)
		return
	}
	workdir := filepath.Join(c.cfg.Workdir, rh.runID)
	if unit != nil {
		workdir = unit.Dir
		// 代理随 runLoop 退出必关；目录按下面的终态/保留窗口口径回收（MISON-40 起不再随手删）。
		defer unit.CloseProxy()
	}
	// MISON-40：终态退出（done/failed 已上报，log/diff 已入库）→ 即时回收工作副本；
	// 非终态退出（blocked 被拒、断线、等 run.prepare/run.start 超时）→ 保留现场，并把保留窗口
	// 从「进入保留状态」起算（F3），续跑复用同一副本；租约过期后由 GC 巡检按保留窗口收掉。
	defer func() {
		if rh.terminal.Load() {
			c.releaseWorkcopy(workdir)
			return
		}
		c.retainWorkcopy(workdir)
	}()
	if err := c.prepareWorkdir(ctx, workdir, rh.runID, unit != nil); err != nil {
		c.failRun(ctx, rh, "prepare", "workdir_failed", err.Error(), true)
		return
	}
	rh.workdir = workdir
	if unit != nil {
		rh.env = unit.ChildEnv
		if unit.ProcAttr != nil {
			rh.procAttr = unit.ProcAttr
		}
	}
	if _, err := conn.call(ctx, protocol.TypeRunPrepared, protocol.RunPreparedPayload{
		RunID: rh.runID, LeaseEpoch: rh.epoch.Load(), Workdir: workdir,
	}); err != nil {
		c.log.Printf("daemon: run.prepared 上报失败: %v", err)
		return
	}

	// 3) 等 run.start（带提示词）
	var start protocol.RunStartPayload
	if !c.waitFor(ctx, rh, protocol.TypeRunStart, &start, 30*time.Second) {
		if c.stopAckBeforeStart(rh) {
			return
		}
		c.log.Printf("daemon: run %s 未收到 run.start", rh.runID)
		return
	}

	// MISON-22：上下文摘要超限是显式可见的事实（server 侧已打 context_truncated 标记）。
	if start.ContextTruncated {
		c.log.Printf("daemon: run %s 的 issue_context 摘要已截断（revision %d）", rh.runID, start.ContextRevision)
	}

	// MISON-33：技能注入留痕——列出本轮实际注入/省略/截断的技能引用，超限不静默。
	if len(start.Skills) > 0 {
		c.log.Printf("daemon: run %s 注入技能 %v（truncated=%v）", rh.runID, skillRefLabels(start.Skills), start.SkillsTruncated)
	}
	if start.SkillsTruncated {
		c.log.Printf("daemon: run %s 的技能注入超出预算，已按上限截断或省略条目", rh.runID)
	}

	// 4) 跑 harness：事件进 chan，续租/取消走单独协程。
	events := make(chan harness.StreamEvent, 256)
	// MISON-31 选型链路：run.prepare 点名 harness（空 = 本连接主 harness），
	// 从注册表取适配器；点名不可用要显式失败，不静默换。
	adapter, harnessLabel, err := c.resolveAdapter(prep.Harness)
	if err != nil {
		c.failRun(ctx, rh, "start", "harness_unavailable", err.Error(), false)
		return
	}
	if c.stopAckBeforeStart(rh) {
		return
	}
	c.log.Printf("daemon: run %s 使用 harness %s", rh.runID, harnessLabel)
	sess, err := adapter.NewSession(ctx)
	if err != nil {
		c.failRun(ctx, rh, "start", "session_create_failed", err.Error(), true)
		return
	}
	spec := harness.LaunchSpec{
		WorktreePath: workdir, Prompt: start.Prompt, Model: prep.Model,
		AllowedEgress: c.cfg.EgressAllow,
		ResumeRef:     start.ResumeSessionRef,
		SkillsRef:     harnessSkillRefs(start.Skills),
		IdleTimeout:   c.cfg.IdleTimeout, WallTimeout: c.cfg.WallTimeout,
		OnEvent: func(ev harness.StreamEvent) {
			select {
			case events <- ev:
			default: // 消费过慢时丢最旧由事件泵保证不阻塞 harness
			}
		},
	}
	if unit != nil {
		spec.BaseEnv = unit.ChildEnv
		spec.ProcAttr = unit.ProcAttr
	}
	type runOut struct {
		res harness.RunResult
		err error
	}
	outCh := make(chan runOut, 1)
	go func() {
		res, rerr := sess.Run(ctx, spec)
		outCh <- runOut{res: res, err: rerr}
	}()

	// 续租协程
	renewEvery := time.Duration(welcomeRenewEvery) * time.Second
	if renewEvery <= 0 {
		renewEvery = 20 * time.Second
	}
	renewDone := make(chan struct{})
	go func() {
		t := time.NewTicker(renewEvery)
		defer t.Stop()
		for {
			select {
			case <-renewDone:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, rerr := c.callWithReconnect(rctx, protocol.TypeLeaseRenew, protocol.LeaseRenewMsg{
					RunID: rh.runID, LeaseEpoch: rh.epoch.Load(), RuntimeID: "",
				})
				rcancel()
				if rerr != nil {
					c.log.Printf("daemon: 续租 %s 失败: %v", rh.runID, rerr)
					cancel() // 租约丢了就停手，不再产生新事件
					return
				}
			}
		}
	}()
	defer close(renewDone)

	// 事件泵：每条事件编号、入日志、上报等 ack；同时响应 run.cancel / interrupt / lease.lost。
	// 超限正文不在这里整条丢弃：按 protocol.SplitEventChunks 切成有界若干块，
	// 每块自占一个 seq，装不下的尾巴标 truncated 并留全文哈希（MISON-41）。
	// 分块只是传输形态，run 的 log_hash 仍由 harness 在全量输出上算，不受影响。
	emit := func(kind string, text string, raw json.RawMessage, at time.Time) {
		if raw == nil {
			raw, _ = json.Marshal(map[string]any{"text": text})
		}
		if chunks := protocol.SplitEventChunks(kind, raw, c.eventLimit()); len(chunks) > 0 {
			c.log.Printf("daemon: run %s 事件超限已分段：%s", rh.runID, protocol.ChunkSummary(chunks[0].Meta))
			// 编码失败不"丢一块发其余"：EncodeEventChunks 会把留痕重算成实际送出的前缀
			// （少送即标 truncated），这里只负责把没送出去这件事喊出来（返修 F8）。
			payloads, encErr := protocol.EncodeEventChunks(chunks)
			if encErr != nil {
				c.log.Printf("daemon: run %s 超限事件有分块未能送出（已按截断留痕上报 %d/%d 块）: %v",
					rh.runID, len(payloads), len(chunks), encErr)
			}
			if len(payloads) == 0 {
				c.log.Printf("daemon: run %s 超限事件（%d 字节，full=%s）整条无法编码，已丢弃并在此留痕",
					rh.runID, len(raw), protocol.ChunkSHAOf(raw))
				return
			}
			for _, payload := range payloads {
				c.emitEvent(ctx, rh, kind, payload, at)
			}
			return
		}
		c.emitEvent(ctx, rh, kind, raw, at)
	}

	stopWatch := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopWatch:
				return
			case env := <-rh.in:
				switch env.Type {
				case protocol.TypeRunCancel, protocol.TypeRunInterrupt:
					req, ok := c.stopFromEnv(env)
					if !ok {
						continue
					}
					rh.setStop(req)
					// 分级收进程树（SIGINT→SIGTERM→SIGKILL），结果留给主循环回执；
					// 同一个 run 只收一次（打断升级成取消时复用首轮结果）。
					rh.runReap(func() harness.ReapResult {
						return c.reapSession(sess, rh.getStop())
					})
					cancel()
				case protocol.TypeLeaseLost:
					_ = sess.Stop(context.Background())
					cancel()
				case protocol.TypeRunSteer:
					// 能力协商：本 harness 未声明 steer_in_flight，服务端不会发；防御性忽略。
				}
			}
		}
	}()

	var (
		result   harness.RunResult
		runErr   error
		gotFinal bool
	)
	for !gotFinal {
		select {
		case ev := <-events:
			emit(ev.Kind, ev.Text, ev.Raw, time.Now().UTC())
		case out := <-outCh:
			result, runErr = out.res, out.err
			gotFinal = true
			// 把管道里剩余事件刷完（不丢尾部输出）。
			for {
				select {
				case ev := <-events:
					emit(ev.Kind, ev.Text, ev.Raw, time.Now().UTC())
				default:
					goto drained
				}
			}
		}
	}
drained:
	close(stopWatch)
	// 收口瞬间到达的取消/打断不能丢（否则服务端会停在 cancelling 等租约过期兜底）：
	// 扫一遍队列，意图若在此刻才被记下就当场收口。
	c.drainStopFrames(rh)
	if req := rh.getStop(); req != nil {
		rh.runReap(func() harness.ReapResult { return c.reapSession(sess, rh.getStop()) })
	}

	// 5) usage（先报，再报结论；同流序号，重放去重）
	if result.Usage.ModelIn > 0 || result.Usage.ModelOut > 0 || result.Usage.CacheRead > 0 {
		useq := rh.seq.Add(1)
		uctx, ucancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, uerr := c.callWithReconnect(uctx, protocol.TypeRunUsage, protocol.RunUsageMsg{
			RunID: rh.runID, LeaseEpoch: rh.epoch.Load(), Seq: useq,
			Model: result.Usage.Model, Input: result.Usage.ModelIn, Output: result.Usage.ModelOut,
			CacheRead: result.Usage.CacheRead, UnknownCost: result.Usage.UnknownCost,
		})
		ucancel()
		if uerr != nil {
			c.log.Printf("daemon: run.usage 上报失败: %v", uerr)
		}
	}

	// 6) 结论优先级：取消/打断意图 > 运行结果（先到者为准的另一半——意图已下达时
	//    不再把它当成功或失败上报，服务端按 cancelling/interrupted 收口，MISON-41）。
	if req := rh.getStop(); req != nil {
		res, ok := rh.waitReap(c.cfg.StopGrace*4 + 2*time.Second)
		if !ok {
			res = harness.ReapResult{Escalation: escalationTimeout, TreeGone: false, ResidualPIDs: 1}
			c.log.Printf("daemon: run %s 收进程结果超时（按未确认收干净上报）", rh.runID)
		}
		c.reportStop(rh, req, res, result.SessionRef)
		return
	}

	// 7) 结论：失败分类 → run.failed；成功 → 采证据 → run.done
	if runErr != nil {
		f := asFailure(runErr)
		c.failRun(ctx, rh, f.Stage, f.Reason, f.Message, f.Retryable)
		return
	}
	ev := c.collectEvidence(ctx, rh, result)
	// 6.8) MISON-43 投递步骤：push run 分支 + 按交接文件上报 pr.created。
	//      先于 run.done 上报，服务端核验时"已登记 PR"就在位——证据链一次成型；
	//      失败留痕进转录、不阻断结论上报（该拒的由证据门拒）。
	c.deliverPRReport(ctx, rh, func(kind, text string) {
		emit(kind, text, nil, time.Now().UTC())
	}, ev.HeadSHA)
	dctx, dcancel := context.WithTimeout(context.Background(), 15*time.Second)
	_, derr := c.callWithReconnect(dctx, protocol.TypeRunDone, protocol.RunDoneMsg{
		RunID: rh.runID, LeaseEpoch: rh.epoch.Load(), Seq: rh.seq.Add(1),
		Summary: result.Summary, HeadSHA: ev.HeadSHA, TestCmd: ev.TestCmd, TestExit: ev.TestExit,
		HasTest: ev.HasTest, LogHash: ev.LogHash, SessionRef: result.SessionRef,
	})
	dcancel()
	if derr != nil {
		// 服务端没确认终态（证据门未过 → 落 blocked；或投递失败）：保留工作副本，
		// 等 blocked 答复后续跑复用同一副本（MISON-11）；长期没人续跑由 GC 保留窗口收掉。
		c.log.Printf("daemon: run.done 上报失败: %v（工作副本保留，待续跑复用或 GC 保留窗口回收）", derr)
		return
	}
	rh.terminal.Store(true)
}

const welcomeRenewEvery = 20 // 默认续租间隔（秒）；服务端 welcome 会覆盖

// waitFor 等 rh.in 上指定类型的下行消息并解到 dst。
// 途中遇到 run.cancel / run.interrupt 时记下意图并立刻返回 false：harness 还没起来，
// 没有进程可收，调用方据 rh.getStop() 回执 not_started（MISON-41）。
func (c *Client) waitFor(ctx context.Context, rh *runHandle, typ string, dst any, timeout time.Duration) bool {
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return false
		case env := <-rh.in:
			if req, ok := c.stopFromEnv(env); ok {
				rh.setStop(req)
				return false
			}
			if env.Type != typ {
				continue
			}
			return json.Unmarshal(env.Payload, dst) == nil
		}
	}
}

// stopAckBeforeStart 处理"harness 还没起起来就收到取消/打断"：没有进程要收，
// 直接回执，让服务端的意图能收口而不是等租约过期（MISON-41）。
func (c *Client) stopAckBeforeStart(rh *runHandle) bool {
	req := rh.getStop()
	if req == nil {
		return false
	}
	c.reportStop(rh, req, harness.ReapResult{Escalation: escalationNotStarted, TreeGone: true}, "")
	return true
}

// reportStop 把一次进程树收口的结果上报（run.cancelled / run.interrupted），
// 并留一条收口记录供迟到的重投配平。ack 不占转录 seq：它不是转录事件，
// 幂等由服务端状态机保证。
func (c *Client) reportStop(rh *runHandle, req *stopRequest, res harness.ReapResult, sessionRef string) {
	escalation := res.Escalation
	if escalation == "" {
		escalation = escalationTimeout
	}
	epoch := rh.epoch.Load()
	if epoch == 0 {
		epoch = req.epoch
	}
	full := &stopRequest{
		runID: rh.runID, kind: req.kind, requestID: req.requestID,
		source: req.source, reason: req.reason, epoch: epoch,
	}
	typ, payload := stopAckMessage(req.kind, rh.runID, epoch, req.requestID, req.source, req.reason,
		escalation, res.TreeGone, res.ResidualPIDs, sessionRef)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := c.callWithReconnect(ctx, typ, payload); err != nil {
		c.log.Printf("daemon: run %s 的 %s 回执上报失败: %v", rh.runID, typ, err)
		return
	}
	c.log.Printf("daemon: run %s 已按 %s 收口（来源 %s，escalation=%s，tree_gone=%v，residual=%d）",
		rh.runID, typ, sourceLabel(req.source), escalation, res.TreeGone, res.ResidualPIDs)
	c.rememberReaped(rh.runID, full, res)
	// MISON-40 的接缝（评审 N1）：收口回执不一律当"终态即收"。只有"取消 + 进程树确认
	// 收干净"才置 terminal（runLoop 退出即 releaseWorkcopy）；tree_gone=false 的场次
	// （no_record / timeout / SIGKILL 后仍有残留）那组进程很可能还在写这份工作副本，
	// 删目录、摘 worktree 注册、删 superade/run/<runID> 分支等于把活体现场抹掉，按
	// 非终态保留、交给 GC 保留窗口。打断落非终态 interrupted：持有者可能带同代次
	// epoch 续跑，孤儿重派也会 reuse 同一 run 的副本（prepareWorkdir 按清单复用），
	// 所以打断回执一律保留现场。
	if stopReclaimsWorkcopy(req.kind, res.TreeGone) {
		rh.terminal.Store(true)
	}
}

// stopReclaimsWorkcopy 判定一次取消/打断收口回执后能否按"终态即收"回收工作副本
// （评审 N1）：取消且进程树确认收干净才收；tree_gone=false 与打断（非终态挂起）都保留。
func stopReclaimsWorkcopy(reqKind string, treeGone bool) bool {
	return treeGone && reqKind != protocol.TypeRunInterrupt
}

func sourceLabel(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// callWithReconnect 在连接断开时等重连再重试一次（续传路径）。
func (c *Client) callWithReconnect(ctx context.Context, typ string, payload any) (protocol.Envelope, error) {
	conn, err := c.waitConn(ctx)
	if err != nil {
		return protocol.Envelope{}, err
	}
	env, err := conn.call(ctx, typ, payload)
	if err == nil {
		return env, nil
	}
	// 连接可能刚断：等新连接再试一次（服务端按 (run_id,seq) 去重，重发安全）。
	conn, werr := c.waitConn(ctx)
	if werr != nil {
		return protocol.Envelope{}, err
	}
	return conn.call(ctx, typ, payload)
}

// drainStopFrames 非阻塞地把队列里已到达的取消/打断帧记到句柄上。
func (c *Client) drainStopFrames(rh *runHandle) {
	for {
		select {
		case env := <-rh.in:
			if req, ok := c.stopFromEnv(env); ok {
				rh.setStop(req)
			}
		default:
			return
		}
	}
}

// emitEvent 上报一条转录事件（占一个 run 流 seq，入 journal 供断线重放）。
func (c *Client) emitEvent(ctx context.Context, rh *runHandle, kind string, raw json.RawMessage, at time.Time) {
	seq := rh.seq.Add(1)
	rh.mu.Lock()
	rh.journal = append(rh.journal, journalEntry{Seq: seq, Kind: kind, Raw: raw, At: at})
	rh.mu.Unlock()
	ectx, ecancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ecancel()
	_, eerr := c.callWithReconnect(ectx, protocol.TypeRunEvent, protocol.RunEventMsg{
		RunID: rh.runID, LeaseEpoch: rh.epoch.Load(), Seq: seq, Kind: kind, Payload: raw, At: at,
	})
	if eerr != nil {
		c.log.Printf("daemon: run.event seq=%d 上报失败: %v", seq, eerr)
		return
	}
	if seq > rh.ackedSeq.Load() {
		rh.ackedSeq.Store(seq)
	}
}

// eventLimit 取单事件正文上限（welcome 协商值优先，缺省用协议常量，MISON-41）。
func (c *Client) eventLimit() int {
	if v := c.maxEventPayload.Load(); v > 0 {
		return int(v)
	}
	return protocol.MaxEventPayloadBytes
}

// reapSession 按会话能力收进程树：支持 Reaper 的适配器走分级收口并回报结果，
// 不支持的退回 Interrupt（只发 SIGINT）+ Stop（TERM/KILL 兜底），并如实标注
// escalation=stop_fallback（不谎报"按进程组收干净"）。
func (c *Client) reapSession(sess harness.Session, req *stopRequest) harness.ReapResult {
	grace := c.cfg.StopGrace
	if grace <= 0 {
		grace = 2 * time.Second
	}
	kind := "cancelled"
	if req != nil && req.kind == protocol.TypeRunInterrupt {
		kind = "interrupted"
	}
	if r, ok := sess.(harness.Reaper); ok {
		return r.Reap(context.Background(), harness.ReapRequest{Grace: grace, StopKind: kind})
	}
	_ = sess.Interrupt(context.Background())
	time.Sleep(grace)
	_ = sess.Stop(context.Background())
	return harness.ReapResult{Escalation: "stop_fallback", TreeGone: false, ResidualPIDs: 1}
}

func (c *Client) failRun(ctx context.Context, rh *runHandle, stage, reason, msg string, retryable bool) {
	fctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := c.callWithReconnect(fctx, protocol.TypeRunFailed, protocol.RunFailedMsg{
		RunID: rh.runID, LeaseEpoch: rh.epoch.Load(), Seq: rh.seq.Add(1),
		FailureStage: stage, ReasonCode: reason, Message: msg, Retryable: retryable,
	})
	if err != nil {
		c.log.Printf("daemon: run.failed 上报失败: %v（工作副本保留，待 GC 保留窗口回收）", err)
		return
	}
	rh.terminal.Store(true) // 服务端确认 failed 终态：runLoop 退出时回收工作副本（MISON-40）
}

func asFailure(err error) *harness.Failure {
	var f *harness.Failure
	if errors.As(err, &f) {
		return f
	}
	return &harness.Failure{Stage: "runtime", Reason: "harness_error", Message: err.Error(), Retryable: true}
}

// prepareUnit 按 OS 隔离策略建每 run 的隔离单元；未配置 EgressAllow 时保持
// 既有目录布局（返回 nil = 不做额外隔离，行为与 MISON-10 一致，向后兼容测试）。
func (c *Client) prepareUnit(runID string) (*isolation.Unit, error) {
	if len(c.cfg.EgressAllow) == 0 && c.cfg.RunUID == nil {
		return nil, nil
	}
	ws := c.cfg.WorkspaceID
	if ws == "" {
		ws = "default"
	}
	pol, err := isolation.New(isolation.Policy{
		Root: c.cfg.Workdir, WorkspaceID: ws, RunID: runID,
		EgressAllow: c.cfg.EgressAllow, RunUID: c.cfg.RunUID,
	})
	if err != nil {
		return nil, err
	}
	u, created, err := pol.PrepareUnit()
	if err != nil {
		// PrepareUnit 可能已建出（半）目录：按校验过的分区键清理——但只有「空目录」或「带本 run 清单」
		// 才会真删；既有非空无主目录原样保留、原因落日志（MISON-40 F1，不碰别人的目录）。
		c.cleanupPreparedDir(ws, runID)
		return nil, err
	}
	u.ChildEnv = pol.Env(u)
	u.ProcAttr = pol.SysProcAttr()
	// MISON-40：隔离单元一建好就落归属清单（GC 只认带清单的目录；kind=plain 表示工作副本尚未拉起）。
	// 已有合法清单（续跑复用同一单元）时不覆盖——worktree 清单里记着 RepoDir/Branch，覆盖会丢续跑信息。
	m, merr := gc.ReadManifest(u.Dir)
	if merr != nil {
		// 无效清单的目录来路不明：不覆盖不接管，显式失败（终止回收路径会保留并记日志）。
		return nil, fmt.Errorf("isolation: 已有目录的归属清单无效: %w", merr)
	}
	if m != nil && m.RunID != runID {
		return nil, fmt.Errorf("isolation: 目录 %s 的归属清单属于 run %s（本 run %s）", u.Dir, m.RunID, runID)
	}
	if m == nil {
		// MISON-40 F1：没有清单的既有目录不认领——可能是旧版本崩溃留下的唯一现场。
		// 只有本次新建的空壳（或碰巧空着的既有目录）才写清单接管。
		if !created && !dirIsEmpty(u.Dir) {
			return nil, fmt.Errorf("isolation: 目录 %s 已存在、非空且没有 superade 归属清单，拒绝接管（不动既有内容）", u.Dir)
		}
		if werr := gc.WriteManifest(u.Dir, gc.Manifest{RunID: runID, WorkspaceID: ws, Kind: gc.KindPlain}); werr != nil {
			// 清单写不出 = 该目录从此无主（GC 不敢收）：只在新建空壳时收掉它并显式失败。
			if created {
				_ = u.Recycle()
			}
			return nil, fmt.Errorf("isolation: 写工作副本清单失败: %w", werr)
		}
	}
	c.log.Printf("daemon: run %s 隔离机制: %v -> %s", runID, pol.Applied(u), u.Dir)
	return u, nil
}

// cleanupPreparedDir 清掉 prepareUnit 失败时可能建出的分区目录（按校验过的分区键拼接，只删自己的布局）。
// gc.RemoveCreatedUnit 自带归属证据要求：非空且无本 run 清单的既有目录不会被递归删，错误落日志。
func (c *Client) cleanupPreparedDir(ws, runID string) {
	if err := gc.RemoveCreatedUnit(c.cfg.Workdir, ws, runID); err != nil {
		c.log.Printf("daemon: 隔离单元失败后未清理目录（保留既有内容）: %v", err)
	}
}

// dirIsEmpty 报告目录是否为空（只读目录项判断，无权限读时按非空处理——保守不清）。
func dirIsEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

// writeWorkdirManifest 是 prepareWorkdir 落首次归属清单（kind=plain）的写入口。提成包级变量
// 只为测试注入「写清单自身失败」（磁盘满/权限在单测里没有可复现的自然触发点）；生产路径恒为
// gc.WriteManifest。清单写成功之后的失败不在此列——那时目录已有归属，GC 认得、收得掉（MISON-40 F4）。
var writeWorkdirManifest = gc.WriteManifest

// prepareWorkdir 准备隔离工作目录并写归属清单（MISON-40）：
//   - 已有本 run 的完成态工作副本（清单 kind=worktree/clone）→ 复用（blocked 续跑/中断续跑）；
//   - 已有本 run 的目录但只是半成品（kind=plain：隔离单元空壳或上次拉起中途失败）→
//     空壳就地建副本（保住隔离目录 0700 权限），有残留则清掉重建；
//   - 已有同名目录但无归属清单、或清单属于别的 run → 拒绝复用/覆盖（可见失败，不碰别人的目录）；
//   - 本机仓库 → git worktree add -B superade/run/<runID>（分支带 run 标识，ADR-010 §1）；
//     远端地址 → clone；都没有 → 空目录（无仓库场景，证据里的 head_sha 会缺失）。
func (c *Client) prepareWorkdir(ctx context.Context, workdir, runID string, isolated bool) error {
	if fi, err := os.Lstat(workdir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("工作目录 %s 是 symlink，拒绝使用", workdir)
		}
		m, merr := gc.ReadManifest(workdir)
		if merr != nil {
			return fmt.Errorf("已有目录取不到合法归属清单: %w", merr)
		}
		if m == nil {
			return fmt.Errorf("目录 %s 已存在但没有 superade 归属清单，拒绝复用或覆盖", workdir)
		}
		if m.RunID != runID {
			return fmt.Errorf("目录 %s 的清单属于 run %s（本 run %s），拒绝复用", workdir, m.RunID, runID)
		}
		if m.Kind == gc.KindWorktree || m.Kind == gc.KindClone {
			c.log.Printf("daemon: run %s 复用已有工作副本（%s）: %s", runID, m.Kind, workdir)
			return nil
		}
		// kind=plain：隔离单元空壳或上次拉起中途失败。
		if !dirIsEmpty(workdir) {
			// 半成品残留（上次 clone/worktree 中途失败）——本 run 自己的，清掉重建。
			if rerr := os.RemoveAll(workdir); rerr != nil {
				return fmt.Errorf("清理半成品工作目录失败: %w", rerr)
			}
			c.log.Printf("daemon: run %s 清理半成品工作目录后重建: %s", runID, workdir)
		}
		if rerr := os.Remove(gc.ManifestPath(workdir)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("清理半成品清单失败: %w", rerr)
		}
	}
	ws := c.cfg.WorkspaceID
	if ws == "" {
		ws = "default"
	}
	// MISON-40 F4：先建目录并落归属标记，再做 git 动作——中途失败留下的是「有清单的半成品」，
	// GC 认得、收得掉；先建副本后写清单的旧序在写清单失败时会留下永久无主残账（worktree 注册与
	// superade/run/<runID> 分支都在，却没有清单，Release/Pass 都不敢碰）。
	// MISON-54：MkdirAll / 首次写清单自身失败（磁盘满、权限）时目录已建出却还没有归属清单，
	// 之后 GC 只能按 kept_unmarked 永久留着——失败路径上收掉它。RemoveCreatedUnit 的归属证据
	// 判据不变：只有空目录或带本 run 清单的半成品才删，非空无主目录（崩溃现场）拒绝并留日志。
	// 分区键按目录布局取：隔离单元 root/<ws>/<runID>，平铺 root/<runID>。
	partition := ""
	if isolated {
		partition = ws
	}
	cleanupUnmarked := func() {
		if rerr := gc.RemoveCreatedUnit(c.cfg.Workdir, partition, runID); rerr != nil {
			c.log.Printf("daemon: run %s 工作目录准备失败后未清理目录（保留既有内容）: %v", runID, rerr)
		}
	}
	mode := os.FileMode(0o755)
	if isolated {
		mode = 0o700
	}
	if err := os.MkdirAll(workdir, mode); err != nil {
		cleanupUnmarked()
		return err
	}
	if isolated {
		// git 按 umask 建目录会丢权限的情况在此一并兜住：隔离单元必须 0700（MISON-12）。
		if cerr := os.Chmod(workdir, 0o700); cerr != nil {
			cleanupUnmarked()
			return fmt.Errorf("隔离目录 0700 权限设置失败: %w", cerr)
		}
	}
	if werr := writeWorkdirManifest(workdir, gc.Manifest{RunID: runID, WorkspaceID: ws, Kind: gc.KindPlain}); werr != nil {
		cleanupUnmarked()
		return fmt.Errorf("写归属清单失败: %w", werr)
	}
	// finish 把清单升级到实际形态（worktree/clone）；plain 已写好，无需再写。
	finish := func(m gc.Manifest) error { return gc.WriteManifest(workdir, m) }
	switch {
	case c.cfg.RepoDir != "":
		branch := gc.RunBranch(runID)
		repo := c.cfg.RepoDir
		if abs, aerr := filepath.Abs(repo); aerr == nil {
			repo = abs
		}
		if real, rerr := filepath.EvalSymlinks(repo); rerr == nil {
			repo = real
		}
		// 先 prune 掉本仓的悬挂注册（目录已不在的），避免旧注册挡住同名分支/路径的 add。
		if out, perr := c.gitRun(ctx, repo, "worktree", "prune"); perr != nil {
			c.log.Printf("daemon: git worktree prune（建副本前）失败: %v: %s", perr, out)
		}
		out, err := c.gitRun(ctx, repo, "worktree", "add", "-B", branch, workdir, "HEAD")
		if err != nil {
			return fmt.Errorf("git worktree add: %v: %s", err, strings.TrimSpace(out))
		}
		return finish(gc.Manifest{
			RunID: runID, WorkspaceID: ws, Kind: gc.KindWorktree, RepoDir: repo, Branch: branch,
		})
	case c.cfg.RepoURL != "":
		args := []string{"clone", "--depth", "1"}
		if c.cfg.Branch != "" {
			args = append(args, "--branch", c.cfg.Branch)
		}
		args = append(args, c.cfg.RepoURL, workdir)
		if out, err := c.gitRun(ctx, "", args...); err != nil {
			return fmt.Errorf("git clone: %v: %s", err, strings.TrimSpace(out))
		}
		return finish(gc.Manifest{RunID: runID, WorkspaceID: ws, Kind: gc.KindClone})
	default:
		return nil // 无仓库场景：plain 清单已写（目录已建好）
	}
}

// gitRun 在 dir 执行 git 子命令（带超时；dir 为空时不加 -C，如 clone）。返回合并输出。
func (c *Client) gitRun(ctx context.Context, dir string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	out, err := exec.CommandContext(cctx, "git", full...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// ------------------------------------------------------------ MISON-40 工作副本 GC

// gcLoop 周期回收孤儿工作副本：启动即一轮（收上次崩溃/中断的残留），之后按 GCInterval 巡检。
// 终态 run 的副本由 runLoop 的 release 即时回收，不等巡检。
func (c *Client) gcLoop(ctx context.Context) {
	c.gcPass(ctx)
	t := time.NewTicker(c.cfg.GCInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.gcPass(ctx)
		}
	}
}

// gcPass 跑一轮 GC：占用中的 run 不动并续租；其余带清单的副本在租约过期且超过保留窗口后回收。
// 删除条数与失败原因逐条进日志（observability.md：daemon 侧复用日志约定，指标只在 server）。
func (c *Client) gcPass(ctx context.Context) {
	c.mu.Lock()
	active := make(map[string]bool, len(c.runs))
	for id, rh := range c.runs {
		if !rh.finished.Load() {
			active[id] = true
		}
	}
	c.mu.Unlock()
	leaseTTL := 3 * c.cfg.GCInterval
	if leaseTTL < time.Minute {
		leaseTTL = time.Minute
	}
	rep, err := gc.Pass(gc.Options{
		Ctx: ctx, Root: c.cfg.Workdir, Retention: c.cfg.GCRetention,
		Active:             func(runID string) bool { return active[runID] },
		RefreshActiveLease: true, LeaseTTL: leaseTTL,
		Logf: func(format string, args ...any) { c.log.Printf("daemon: "+format, args...) },
	})
	if err != nil {
		c.log.Printf("daemon: gc 巡检失败: %v", err)
		return
	}
	c.log.Printf("daemon: gc 巡检 %s", rep.Summary())
}

// releaseWorkcopy 在 run 终态（done/failed 已上报）即时回收它的工作副本：摘 worktree 注册、
// 删 run 临时分支、删目录、清清单。失败落日志（不静默），由后续 GC 巡检重试。
func (c *Client) releaseWorkcopy(workdir string) {
	if workdir == "" {
		return
	}
	act, err := gc.Release(gc.ReleaseOptions{
		Root: c.cfg.Workdir, Dir: workdir,
		Logf: func(format string, args ...any) { c.log.Printf("daemon: "+format, args...) },
	})
	if err != nil {
		c.log.Printf("daemon: 工作副本回收失败 %s: %v（留待后续 GC 巡检重试）", workdir, err)
		return
	}
	if act.Decision == "keep_unmarked" {
		c.log.Printf("daemon: 工作副本未回收 %s: %s", workdir, act.Reason)
	}
}

// retainWorkcopy 在 run 非终态退出（blocked/断线/超时）时保留现场，并把保留窗口从此刻起算
// （MISON-40 F3）：这类 run 已不在占用表里、不会再被续租，若窗口仍从副本创建时刻起算，
// --wall-timeout > --gc-retention 时 blocked 现场会在答复续跑前被收掉。
// 窗口取 GCRetention；若配置为 <=0（「租约过期即收」），保底给 3×GCInterval（至少 1 分钟），
// 免得刚留下的现场下一轮巡检就没了。
func (c *Client) retainWorkcopy(workdir string) {
	if workdir == "" {
		return
	}
	window := c.cfg.GCRetention
	if window <= 0 {
		window = 3 * c.cfg.GCInterval
		if window < time.Minute {
			window = time.Minute
		}
	}
	applied, err := gc.RetainLease(gc.RetainLeaseOptions{
		Root: c.cfg.Workdir, Dir: workdir, Window: window,
		Logf: func(format string, args ...any) { c.log.Printf("daemon: "+format, args...) },
	})
	if err != nil {
		c.log.Printf("daemon: 工作副本保留窗口续期失败 %s: %v（现场仍保留，按原窗口判定）", workdir, err)
		return
	}
	if !applied {
		c.log.Printf("daemon: 非终态退出但目录没有归属清单，保留窗口未续期: %s", workdir)
	}
}

// collectEvidence 采集可核验证据：HEAD sha（若 workdir 是 git 仓库）+ 声明测试命令的退出码。
func (c *Client) collectEvidence(ctx context.Context, rh *runHandle, res harness.RunResult) harness.Evidence {
	ev := harness.Evidence{LogHash: res.Evidence.LogHash}
	if out, err := exec.CommandContext(ctx, "git", "-C", rh.workdir, "rev-parse", "HEAD").Output(); err == nil {
		ev.HeadSHA = strings.TrimSpace(string(out))
	}
	if strings.TrimSpace(c.cfg.TestCmd) != "" {
		ev.TestCmd = c.cfg.TestCmd
		ev.HasTest = true
		cmd := exec.CommandContext(ctx, "sh", "-c", c.cfg.TestCmd)
		cmd.Dir = rh.workdir
		if rh.env != nil {
			cmd.Env = rh.env
		}
		if rh.procAttr != nil {
			cmd.SysProcAttr = rh.procAttr
		}
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				ev.TestExit = ee.ExitCode()
			} else {
				ev.TestExit = 1
			}
		}
	}
	return ev
}

func capsMap(c harness.Capabilities) map[string]bool {
	return harness.CapsMap(c)
}

// detectHarnesses 按优先级探测候选：多候选（--harness auto）时跳过探测失败的项、
// 取第 1 个可用为主；单候选（显式点名或旧配置）探测失败即报错，不静默换。
func (c *Client) detectHarnesses(ctx context.Context) ([]protocol.HarnessInfo, map[string]harnessEntry, string, error) {
	detected := map[string]harnessEntry{}
	var infos []protocol.HarnessInfo
	primary := ""
	for _, e := range c.entries {
		caps, err := e.adapter.Detect(ctx)
		if err != nil {
			if len(c.entries) == 1 {
				return nil, nil, "", fmt.Errorf("harness detect: %w", err)
			}
			c.log.Printf("daemon: harness %s 不可用，跳过上报: %v", e.label, err)
			continue
		}
		infos = append(infos, protocol.HarnessInfo{
			Name: e.label, Version: harness.VersionOf(ctx, e.adapter), Capabilities: capsMap(caps),
		})
		detected[e.label] = e
		if primary == "" {
			primary = e.label
		}
	}
	if len(infos) == 0 {
		return nil, nil, "", errors.New("daemon: 无可用 harness（全部探测失败）")
	}
	return infos, detected, primary, nil
}

// resolveAdapter 按 run.prepare 点名的 harness 取适配器；空点名回落主 harness。
func (c *Client) resolveAdapter(name string) (harness.Adapter, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	want := strings.TrimSpace(name)
	if want == "" {
		want = c.primary
	}
	e, ok := c.detected[want]
	if !ok {
		avail := make([]string, 0, len(c.detected))
		for k := range c.detected {
			avail = append(avail, k)
		}
		sort.Strings(avail)
		return nil, "", fmt.Errorf("harness %s 在本 runtime 不可用（已探测: %s）", want, strings.Join(avail, ", "))
	}
	return e.adapter, want, nil
}

// ---------------------------------------------------------------- wsConn

// wsConn 是一条 WS 连接的收发封装：call 发上行并等对应 ack/nack；inbound 收下行主动消息。
type wsConn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
	seq     atomic.Int64
	mu      sync.Mutex
	pending map[string]chan protocol.Envelope
	closed  bool
	done    chan struct{}
	inbound chan protocol.Envelope
	once    sync.Once
}

func (c *wsConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *wsConn) close() {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		close(c.done)
		_ = c.ws.Close()
	})
}

func (c *wsConn) readLoop() {
	defer c.close()
	for {
		var env protocol.Envelope
		if err := c.ws.ReadJSON(&env); err != nil {
			return
		}
		if env.Type == protocol.TypeAck || env.Type == protocol.TypeNack {
			var ref struct {
				Ref string `json:"ref"`
			}
			_ = json.Unmarshal(env.Payload, &ref)
			c.mu.Lock()
			ch := c.pending[ref.Ref]
			delete(c.pending, ref.Ref)
			c.mu.Unlock()
			if ch != nil {
				ch <- env
			}
			continue
		}
		select {
		case c.inbound <- env:
		case <-c.done:
			return
		}
	}
}

// send 只发不等应答（hello 用：它的应答是 welcome 而非 ack）。
func (c *wsConn) send(typ string, payload any) error {
	id := "c" + ids.New()
	env, err := protocol.NewEnvelope(typ, id, c.seq.Add(1), payload)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	werr := c.ws.WriteJSON(env)
	c.writeMu.Unlock()
	if werr != nil {
		c.close()
	}
	return werr
}

// waitInbound 等一条指定类型的下行主动消息（跳过其它类型）。
func (c *wsConn) waitInbound(ctx context.Context, typ string) (protocol.Envelope, error) {
	for {
		select {
		case env := <-c.inbound:
			if env.Type == typ {
				return env, nil
			}
		case <-ctx.Done():
			return protocol.Envelope{}, ctx.Err()
		case <-c.done:
			return protocol.Envelope{}, errors.New("daemon: 连接已断开")
		}
	}
}

// decodeAckData 解出 ack 封套里的 data 字段（ack.payload 是 {ref,data} 包一层）。
func decodeAckData(env protocol.Envelope, dst any) error {
	var ap protocol.AckPayload
	if err := json.Unmarshal(env.Payload, &ap); err != nil {
		return err
	}
	if len(ap.Data) == 0 {
		return errors.New("ack 无 data")
	}
	return json.Unmarshal(ap.Data, dst)
}

func (c *wsConn) call(ctx context.Context, typ string, payload any) (protocol.Envelope, error) {
	id := "c" + ids.New()
	env, err := protocol.NewEnvelope(typ, id, c.seq.Add(1), payload)
	if err != nil {
		return protocol.Envelope{}, err
	}
	ch := make(chan protocol.Envelope, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return protocol.Envelope{}, errors.New("daemon: 连接已断开")
	}
	c.pending[id] = ch
	c.mu.Unlock()
	c.writeMu.Lock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	werr := c.ws.WriteJSON(env)
	c.writeMu.Unlock()
	if werr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		c.close()
		return protocol.Envelope{}, werr
	}
	select {
	case resp := <-ch:
		if resp.Type == protocol.TypeNack {
			var nk protocol.NackPayload
			_ = json.Unmarshal(resp.Payload, &nk)
			return resp, fmt.Errorf("%s: %s (%s)", typ, nk.Message, nk.Code)
		}
		return resp, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return protocol.Envelope{}, ctx.Err()
	case <-c.done:
		return protocol.Envelope{}, errors.New("daemon: 连接已断开")
	}
}

// skillRefLabels 把注入引用压成人读标签（name@revision，截断/省略显式标注）。
func skillRefLabels(refs []protocol.SkillRef) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		label := r.Name + "@" + strconv.Itoa(int(r.Revision))
		if r.Truncated {
			label += "(截断)"
		}
		if r.Skipped {
			label += "(省略)"
		}
		out = append(out, label)
	}
	return out
}

// harnessSkillRefs 把线格式引用映射进 LaunchSpec（MISON-33；适配器不解读，仅供
// 日志与后续能力使用）。
func harnessSkillRefs(refs []protocol.SkillRef) []harness.SkillRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]harness.SkillRef, 0, len(refs))
	for _, r := range refs {
		out = append(out, harness.SkillRef{
			ID: r.ID, Name: r.Name, Revision: r.Revision,
			Skipped: r.Skipped, Truncated: r.Truncated,
		})
	}
	return out
}
