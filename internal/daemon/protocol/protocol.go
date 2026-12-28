// Package protocol 定义 daemon<->server 的 WebSocket 封套与消息类型（SPEC-P1-03 §2）。
//
// 封套：{type,id,seq,ts,payload} + protocol_version。id 是消息唯一号，接收方逐条
// 以 ack{ref}/nack{ref,code,message} 应答；上行 run.event/run.usage/run.done 等
// 一律携带 lease.epoch，服务端对 lease 表做 CAS（旧代次拒绝 = fencing）。
// 断线重连后 daemon 用 run.attach{run_id,last_acked_seq} 续传，服务端以
// (run_id, seq, src='daemon') 主键去重：重放不会二次计费。
//
// 本包只放两端共用的编解码与常量，不放业务逻辑。
package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Version 是协议代次；两端 hello/welcome 时比对，不兼容即断连（fail fast，不静默降级）。
const Version = "superade.daemon.v1"

// MaxPayloadBytes 是单条 WS 封套的上限（两端 SetReadLimit 取它的 2 倍留余量）。
// 转录事件的实际落库上限是 MaxEventPayloadBytes；超限事件由 daemon 分块/截断后上报
// （MISON-41，见本文件「大输出」一节），不存在"塞一条超限事件"的合法路径。
const MaxPayloadBytes = 512 * 1024

// 下行（server -> daemon）消息类型。
const (
	TypeClaimOffer   = "claim.offer"
	TypeRunPrepare   = "run.prepare"
	TypeRunStart     = "run.start"
	TypeRunSteer     = "run.steer"
	TypeRunInterrupt = "run.interrupt"
	TypeRunCancel    = "run.cancel"
	TypeLeaseLost    = "lease.lost"
	TypeConfigSync   = "config.sync"
	TypeHealthProbe  = "health.probe"
	TypeAck          = "ack"  // server 对上行消息的应答
	TypeNack         = "nack" // server 对上行消息的拒绝（含 fenced）
)

// 上行（daemon -> server）消息类型。
const (
	TypeHello           = "hello"
	TypeWelcome         = "welcome"
	TypeClaimAccept     = "claim.accept"
	TypeClaimDeferred   = "claim.deferred"
	TypeRunPrepared     = "run.prepared"
	TypeLeaseRenew      = "lease.renew"
	TypeRunEvent        = "run.event"
	TypeRunUsage        = "run.usage"
	TypeRunDone         = "run.done"
	TypeRunFailed       = "run.failed"
	TypeRunCancelled    = "run.cancelled"   // run.cancel 的 ack：进程树已收，可落终态
	TypeRunInterrupted  = "run.interrupted" // run.interrupt 的 ack：执行体已停，run 挂起
	TypePRCreated       = "pr.created"      // MISON-43 接通：daemon 上报本场 run 产出的 PR
	TypeOrphanRecovered = "orphan.recovered"
	TypeHeartbeat       = "heartbeat"
	TypeRunAttach       = "run.attach"
)

// Envelope 是双向统一封套。
type Envelope struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Seq     int64           `json:"seq"` // 连接内单调递增（传输层观测用）；run 流内去重看 payload.Seq
	TS      time.Time       `json:"ts"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// NewEnvelope 构造封套；payload 结构体经 json 编码。
func NewEnvelope(typ, id string, seq int64, payload any) (Envelope, error) {
	env := Envelope{Type: typ, ID: id, Seq: seq, TS: time.Now().UTC()}
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return env, fmt.Errorf("protocol: encode %s: %w", typ, err)
		}
		env.Payload = raw
	}
	return env, nil
}

// DecodePayload 严格解出 payload 到 dst（未知字段报错：两端契约漂移要当场暴露）。
func DecodePayload[T any](env Envelope) (T, error) {
	var out T
	if len(env.Payload) == 0 {
		return out, errors.New("protocol: empty payload for " + env.Type)
	}
	dec := json.NewDecoder(bytes.NewReader(env.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("protocol: decode %s: %w", env.Type, err)
	}
	return out, nil
}

// ------------------------------------------------------------- 握手与注册

type HarnessInfo struct {
	Name         string          `json:"name"`
	Version      string          `json:"version,omitempty"`
	Capabilities map[string]bool `json:"capabilities"`
}

type HelloPayload struct {
	ProtocolVersion string        `json:"protocol_version"`
	RuntimeName     string        `json:"runtime_name"`
	OS              string        `json:"os,omitempty"`
	Arch            string        `json:"arch,omitempty"`
	Slots           int           `json:"slots"`
	Harnesses       []HarnessInfo `json:"harnesses"`
}

type WelcomePayload struct {
	ProtocolVersion   string `json:"protocol_version"`
	RuntimeID         string `json:"runtime_id"`
	LeaseTTLSeconds   int64  `json:"lease_ttl_seconds"`
	RenewEverySeconds int64  `json:"renew_every_seconds"`
	MaxPayloadBytes   int    `json:"max_payload_bytes"`
	// MaxEventPayloadBytes 是单条 run.event 落库上限，daemon 据此决定分块粒度
	// （MISON-41）。旧版服务端不发该字段时，daemon 用本包常量默认值。
	MaxEventPayloadBytes int `json:"max_event_payload_bytes,omitempty"`
}

// ------------------------------------------------------------- 认领与准备

type ClaimOfferPayload struct {
	OfferID    string `json:"offer_id"`
	RunID      string `json:"run_id"`
	IssueID    string `json:"issue_id"`
	AgentID    string `json:"agent_id"`
	Attempt    int32  `json:"attempt"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

type ClaimAcceptPayload struct {
	OfferID string `json:"offer_id"`
	RunID   string `json:"run_id"`
}

// ClaimAcceptedData 是 claim.accept 的 ack.data：daemon 从此持有 lease_epoch。
// DaemonSeqSeed（MISON-27）是该 run 已入库的最大 daemon 转录 seq：新一轮认领
// 必须从种子之后继续发号，否则打回返工后的事件会与上一轮在 (run_id,seq,src)
// 主键相撞、被断线重放去重逻辑静默吞掉。旧版 daemon 忽略该字段（行为同从前）。
type ClaimAcceptedData struct {
	RunID          string    `json:"run_id"`
	LeaseEpoch     int64     `json:"lease_epoch"`
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
	State          string    `json:"state"`
	DaemonSeqSeed  int64     `json:"daemon_seq_seed,omitempty"`
}

type ClaimDeferredPayload struct {
	OfferID string `json:"offer_id"`
	Reason  string `json:"reason"`
}

type RunPreparePayload struct {
	RunID      string `json:"run_id"`
	LeaseEpoch int64  `json:"lease_epoch"`
	IssueID    string `json:"issue_id"`
	AgentID    string `json:"agent_id"`
	RepoURL    string `json:"repo_url,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Model      string `json:"model,omitempty"`
	Harness    string `json:"harness,omitempty"`
	// WorkdirHint 是本机工作目录提示；workspace_unit 生命周期归 MISON-11。
	WorkdirHint     string `json:"workdir_hint,omitempty"`
	IdleTimeoutSecs int64  `json:"idle_timeout_seconds,omitempty"`
	WallTimeoutSecs int64  `json:"wall_timeout_seconds,omitempty"`
}

type RunStartPayload struct {
	RunID      string `json:"run_id"`
	LeaseEpoch int64  `json:"lease_epoch"`
	Prompt     string `json:"prompt"`
	// ResumeSessionRef：返工/续跑时携带上一段会话引用（能力协商 sessionReuse）。
	ResumeSessionRef string `json:"resume_session_ref,omitempty"`
	// ContextRevision / ContextTruncated：MISON-22 注入的 issue_context 版本与
	// 截断标记（daemon 侧据此记录日志，超限不静默）。
	ContextRevision  int32 `json:"context_revision,omitempty"`
	ContextTruncated bool  `json:"context_truncated,omitempty"`
	// Skills / SkillsTruncated：MISON-33 注入的技能引用（服务端已按预算截断正文进
	// prompt；这里带的是名字与 revision 的最小引用，daemon 记日志与 LaunchSpec 用）。
	Skills          []SkillRef `json:"skills,omitempty"`
	SkillsTruncated bool       `json:"skills_truncated,omitempty"`
}

// SkillRef 是一次 run 注入的技能最小引用（不含正文，正文已进 Prompt）。
type SkillRef struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Revision int32  `json:"revision"`
	// Skipped 整条省略（预算耗尽）；Truncated 正文截断。两者都要在 daemon 日志可见。
	Skipped   bool `json:"skipped,omitempty"`
	Truncated bool `json:"truncated,omitempty"`
}

type RunPreparedPayload struct {
	RunID      string `json:"run_id"`
	LeaseEpoch int64  `json:"lease_epoch"`
	Workdir    string `json:"workdir,omitempty"`
}

// ------------------------------------------------------------- 运行上报

type RunEventMsg struct {
	RunID      string          `json:"run_id"`
	LeaseEpoch int64           `json:"lease_epoch"`
	Seq        int64           `json:"seq"` // daemon 在本 run 内的流序号，从 1 递增
	Kind       string          `json:"kind"`
	Payload    json.RawMessage `json:"payload"`
	At         time.Time       `json:"at"`
}

type RunUsageMsg struct {
	RunID        string `json:"run_id"`
	LeaseEpoch   int64  `json:"lease_epoch"`
	Seq          int64  `json:"seq"` // 与其它上报共用同一 run 流序号（去重键）
	Model        string `json:"model,omitempty"`
	ProviderID   string `json:"provider_id,omitempty"`
	Input        int64  `json:"input"`
	Output       int64  `json:"output"`
	CacheRead    int64  `json:"cache_read,omitempty"`
	CostMicrousd int64  `json:"cost_microusd,omitempty"` // daemon 侧折算值；服务端按价目重算对账（MISON-23）
	UnknownCost  bool   `json:"unknown_cost"`
}

type RunDoneMsg struct {
	RunID      string `json:"run_id"`
	LeaseEpoch int64  `json:"lease_epoch"`
	Seq        int64  `json:"seq"`
	Summary    string `json:"summary"`
	HeadSHA    string `json:"head_sha,omitempty"`
	TestCmd    string `json:"test_cmd,omitempty"`
	TestExit   int    `json:"test_exit,omitempty"`
	HasTest    bool   `json:"has_test"`
	LogHash    string `json:"log_hash,omitempty"`
	CIRef      string `json:"ci_ref,omitempty"`
	// SessionRef 回传 harness 会话引用，供返工时 resume（能力 sessionReuse）。
	SessionRef string `json:"session_ref,omitempty"`
}

type RunFailedMsg struct {
	RunID        string `json:"run_id"`
	LeaseEpoch   int64  `json:"lease_epoch"`
	Seq          int64  `json:"seq"`
	FailureStage string `json:"failure_stage"` // prepare | start | runtime | stop
	ReasonCode   string `json:"reason_code"`
	Message      string `json:"message,omitempty"`
	Retryable    bool   `json:"retryable"`
}

// PRCreateMsg 是 pr.created 的上行帧（MISON-43）：daemon 在本场 run push 分支并开出
// PR 后，把 PR 的身份信息（provider/repo/number/url/head_sha）带上租约代次与流内
// seq 上报，服务端写进 PR 生命周期（pr_ref，source='daemon'），与 run.done 的证据
// 核验串成一条链。
//
// 载荷刻意只有"来历与身份"，没有任何状态字段（没有 merged、没有 CI 结论、没有
// review 结果）：状态回流以服务端 VCS 读回为唯一来源（SPEC-P1-03 §4 的可信源规则，
// agent/daemon 自述不作证据）。封套解码是严格的（DisallowUnknownFields），旧帧里
// 塞 "merged": true 会直接 bad_payload nack，自报状态在协议层就没有通道。
//
// Number/Repo 允许为空：空时服务端按 URL 末段推导编号、按 run 的项目绑定或 URL host
// 定位仓库（与 POST /runs/{id}/pr 同一套解析）。HeadSHA 必填——它是与 run.done 证据
// 对齐的锚点，对不上就在证据门被拒。
type PRCreateMsg struct {
	RunID      string `json:"run_id"`
	LeaseEpoch int64  `json:"lease_epoch"`
	Seq        int64  `json:"seq"` // 与其它上报共用同一 run 流序号（去重键）
	Provider   string `json:"provider,omitempty"`
	Repo       string `json:"repo,omitempty"` // repo.id；缺省按 run 项目绑定/URL 推导
	Number     int64  `json:"number,omitempty"`
	URL        string `json:"url"`
	HeadSHA    string `json:"head_sha"`
	BaseSHA    string `json:"base_sha,omitempty"`
	Title      string `json:"title,omitempty"`
}

// PRCreatedAckData 是 pr.created 的 ack.data：daemon 记日志用，也让本机看到服务端
// 实际登记/复用了哪条 PR 行与验收门动作（replayed = 断线重放命中既有行）。
type PRCreatedAckData struct {
	PRID      string `json:"pr_id"`
	Number    int64  `json:"number"`
	URL       string `json:"url"`
	Replayed  bool   `json:"replayed"`
	GateClass string `json:"gate_class"`
	// GateRequest：requested | replayed | deferred（run 未进 review，进 review 时补发）
	// | not_required（standard）| failed:<code>（业务拒绝，原因可见）。
	GateRequest string `json:"gate_request,omitempty"`
}

type LeaseRenewMsg struct {
	RunID      string `json:"run_id"`
	LeaseEpoch int64  `json:"lease_epoch"`
	RuntimeID  string `json:"runtime_id"`
	TTLSeconds int64  `json:"ttl_seconds,omitempty"`
}

type LeaseRenewedData struct {
	ExpiresAt time.Time `json:"expires_at"`
	Epoch     int64     `json:"epoch"`
}

type RunAttachMsg struct {
	RunID        string `json:"run_id"`
	LeaseEpoch   int64  `json:"lease_epoch"`
	LastAckedSeq int64  `json:"last_acked_seq"`
}

type RunAttachedData struct {
	RunState       string    `json:"run_state"`
	StoredMaxSeq   int64     `json:"stored_max_seq"` // 服务端已持久化的最大 daemon seq
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
	LeaseEpoch     int64     `json:"lease_epoch,omitempty"`
	// Control 非空表示服务端对该 run 有待生效的控制意图（cancelling/interrupted），
	// 语义与对应的下行控制帧一致（MISON-41）。
	Control *PendingControl `json:"control,omitempty"`
}

type HeartbeatMsg struct {
	Busy  int `json:"busy"`
	Slots int `json:"slots"`
}

// ------------------------------------------------------------- 下行控制

type RunSteerPayload struct {
	SteerID   string `json:"steer_id"`
	RunID     string `json:"run_id"`
	CommentID string `json:"comment_id"`
	Text      string `json:"text"`
}

// RunCancelPayload 是运行中取消的下行控制帧（MISON-41）。RequestID 由服务端生成，
// daemon 在 run.cancelled 里原样回显——同一个取消意图重连补投时复用同一个 id，
// ack 配对与去重都靠它；Source 是取消来源（user|agent|system），终态要写明。
// LeaseEpoch 是意图成立时的租约代次，daemon 无本地记录（重启后）也能用它回执。
type RunCancelPayload struct {
	RunID      string `json:"run_id"`
	RequestID  string `json:"request_id,omitempty"`
	Source     string `json:"source,omitempty"`
	Reason     string `json:"reason,omitempty"`
	LeaseEpoch int64  `json:"lease_epoch,omitempty"`
}

// RunInterruptPayload 是打断当前执行的软停控制帧：语义同包装链（SIGINT→SIGTERM→
// SIGKILL），但落非终态 interrupted（保留 run 等后续处置），不写 cancelled。
type RunInterruptPayload struct {
	RunID      string `json:"run_id"`
	RequestID  string `json:"request_id,omitempty"`
	Source     string `json:"source,omitempty"`
	Reason     string `json:"reason,omitempty"`
	LeaseEpoch int64  `json:"lease_epoch,omitempty"`
}

// RunCancelledMsg 是 run.cancel 的 ack：进程树收口的结果。Escalation 记录最后生效
// 的信号（sigint|sigterm|sigkill|already_gone|not_started|no_record），TreeGone 是
// 有界轮询确认后的结论——没收干净就带 ResidualPIDs 如实上报，服务端落痕不装成功。
type RunCancelledMsg struct {
	RunID        string `json:"run_id"`
	LeaseEpoch   int64  `json:"lease_epoch"`
	Seq          int64  `json:"seq"`
	RequestID    string `json:"request_id,omitempty"`
	Source       string `json:"source,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Escalation   string `json:"escalation"`
	TreeGone     bool   `json:"tree_gone"`
	ResidualPIDs int    `json:"residual_pids,omitempty"`
}

// RunInterruptedMsg 是 run.interrupt 的 ack：执行体已停、run 挂起在 interrupted。
type RunInterruptedMsg struct {
	RunID        string `json:"run_id"`
	LeaseEpoch   int64  `json:"lease_epoch"`
	Seq          int64  `json:"seq"`
	RequestID    string `json:"request_id,omitempty"`
	Source       string `json:"source,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Escalation   string `json:"escalation"`
	TreeGone     bool   `json:"tree_gone"`
	ResidualPIDs int    `json:"residual_pids,omitempty"`
	// SessionRef 回传 harness 会话引用（挂起后续跑用，能力 sessionReuse）。
	SessionRef string `json:"session_ref,omitempty"`
}

// RunAttachedData 的 Control 字段：重连 attach 时若该 run 有待生效的控制意图
// （cancelling / interrupted），服务端在这里带回原始意图，daemon 不必等补投。
type PendingControl struct {
	Type       string `json:"type"` // cancel | interrupt（与 attach 的 run_state 对应）
	RequestID  string `json:"request_id,omitempty"`
	Source     string `json:"source,omitempty"`
	Reason     string `json:"reason,omitempty"`
	LeaseEpoch int64  `json:"lease_epoch,omitempty"`
}

type LeaseLostPayload struct {
	RunID  string `json:"run_id"`
	Reason string `json:"reason"`
}

// ------------------------------------------------------------- 应答

type AckPayload struct {
	Ref  string          `json:"ref"`
	Data json.RawMessage `json:"data,omitempty"`
}

type NackPayload struct {
	Ref     string          `json:"ref"`
	Code    string          `json:"code"`
	Message string          `json:"message"`
	Details json.RawMessage `json:"details,omitempty"`
}

func NewAck(ref string, data any) (Envelope, error) {
	var raw json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return Envelope{}, fmt.Errorf("protocol: ack data: %w", err)
		}
		raw = b
	}
	return NewEnvelope(TypeAck, ref, 0, AckPayload{Ref: ref, Data: raw})
}

func NewNack(ref, code, msg string, details any) (Envelope, error) {
	var raw json.RawMessage
	if details != nil {
		b, err := json.Marshal(details)
		if err != nil {
			return Envelope{}, fmt.Errorf("protocol: nack details: %w", err)
		}
		raw = b
	}
	return NewEnvelope(TypeNack, newID(), 0, NackPayload{Ref: ref, Code: code, Message: msg, Details: raw})
}

// InboundTypes 是服务端受理的上行消息集合；不在表内的一律 nack unknown_type。
var InboundTypes = map[string]bool{
	TypeHello: true, TypeClaimAccept: true, TypeClaimDeferred: true,
	TypeRunPrepared: true, TypeLeaseRenew: true, TypeRunEvent: true,
	TypeRunUsage: true, TypeRunDone: true, TypeRunFailed: true,
	TypeRunCancelled: true, TypeRunInterrupted: true,
	TypePRCreated: true, TypeOrphanRecovered: true, TypeHeartbeat: true,
	TypeRunAttach: true,
	// 对下行控制消息的 ack/nack（下行投递可靠性的另一端）。
	TypeAck: true, TypeNack: true,
}

func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("n%d", time.Now().UTC().UnixNano())
	}
	return "n" + hex.EncodeToString(b[:])
}
