package domain

// 本文件是 SPEC-P1-03 §3 run 状态机的权威实现：迁移表 + 边上的守卫条件。
// 服务端是唯一真相源：任何状态写入都必须先过 CanTransition 与 Guard，
// 非法迁移（含跳步）由 handler 映射成 409。

// runTransitions 逐条对应 SPEC-P1-03 §3 的有向边。空切片表示终态。
var runTransitions = map[string][]string{
	RunQueued:      {RunClaimed, RunCoalesced, RunDeferred, RunCancelled},
	RunDeferred:    {RunQueued, RunCancelled},
	RunClaimed:     {RunPreparing, RunQueued, RunCancelling}, // 租约过期回收 -> queued
	RunPreparing:   {RunWorking, RunQueued, RunFailed, RunCancelling},
	RunWorking:     {RunWorking, RunInterrupted, RunReview, RunBlocked, RunFailed, RunOrphaned, RunCancelling},
	RunInterrupted: {RunWorking, RunReview, RunCancelling},
	RunReview:      {RunMerged, RunQueued}, // merged 仅 actor=user；queued = 打回返工
	RunBlocked:     {RunQueued, RunCancelled},
	RunOrphaned:    {RunQueued, RunCancelling},
	RunCancelling:  {RunCancelled},
	RunFailed:      {RunQueued}, // 仅 retryable 且 attempt<max，见 Guard
	RunMerged:      {},
	RunCancelled:   {},
	RunCoalesced:   {},
}

// CanTransition 报告 from -> to 是否为状态图上的合法边。未知状态一律 false。
func CanTransition(from, to string) bool {
	if !IsState(from) || !IsState(to) {
		return false
	}
	for _, t := range runTransitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// NextStates 返回某状态的全部合法后继（供 API 文档与自检）。
func NextStates(from string) []string {
	return append([]string(nil), runTransitions[from]...)
}

// IsState 报告 s 是否是已知状态。
func IsState(s string) bool {
	_, ok := runTransitions[s]
	return ok
}

// Terminal 报告某状态是否终态（无后继边）。
// failed 不算终态：它还能在 retryable 且未超上限时回 queued；超上限由调用方拒绝再迁移。
func Terminal(state string) bool {
	return IsState(state) && len(runTransitions[state]) == 0
}

// Occupied 报告该状态是否占用某 agent/runtime（需租约、取消 ack 或过期回收）。
func Occupied(state string) bool {
	switch state {
	case RunClaimed, RunPreparing, RunWorking, RunInterrupted:
		return true
	default:
		return false
	}
}

// WindingDown 报告该状态是否"执行体可能仍在收尾"：占用态之外，cancelling 也算——
// 服务端已下达 run.cancel，daemon 还要发尾部事件、续租与最终 ack（MISON-41）。
// 它不等于 Occupied：cancelling 不主张"我还在跑"，不参与认领串行与是否重派的判定。
func WindingDown(state string) bool {
	return Occupied(state) || state == RunCancelling
}

// UserOnly 报告该迁移是否只允许人类 actor（SPEC-P1-03 §1 端点级鉴权）。
// review -> queued（打回返工）必须 user；review -> merged 在 ADR-019 分级验收门下
// 放行实现 agent（见 Guard 的 GateSatisfied），其余进 merged 的口子不放开。
func UserOnly(from, to string) bool {
	if from == RunReview {
		return true
	}
	return to == RunMerged
}

// NeedsEvidence 报告进入 to 前是否必须已通过证据核验。
// 只有 review 需要证据（Working/Interrupted -> Review）。
func NeedsEvidence(to string) bool {
	return to == RunReview
}

// NeedsLease 报告 agent 驱动该迁移前是否需要持有有效租约。
// queued -> claimed 本身负责建租约，因此排除。
func NeedsLease(from string) bool {
	return Occupied(from)
}

// GuardInput 是判定边上附加条件所需的输入。
type GuardInput struct {
	From        string
	To          string
	ActorType   ActorType
	Attempt     int
	MaxAttempts int
	Retryable   bool
	HasEvidence bool
	HasLease    bool
	// GateSatisfied = ADR-019 验收门已满足（常规路径证据齐备自合；关键路径 Verifier
	// 「可合并」结论，或 60 分钟降级留痕完成）。仅影响 agent 的 review->merged；
	// 由 service 侧计算后传入（Guard 保持纯函数，不查库）。
	GateSatisfied bool
	// GateRejectAuthorized = 本次 review->queued 由第二路评审阻断结论（修后可合并 /
	// 不可合并）触发的服务端自动返修派发（MISON-39 返修）。仅 RecordGateVerdict 的
	// 内部路径能置真（HTTP/daemon 请求体没有这个字段），agent 打回本身不放开。
	GateRejectAuthorized bool
}

// GuardErr 是守卫不通过的原因。
type GuardErr struct {
	Code string
	Msg  string
}

func (g *GuardErr) Error() string { return g.Code + ": " + g.Msg }

// Guard 在 CanTransition 之上校验迁移的附加条件（SPEC-P1-03 §3 不变量）。
// 判定顺序固定：先 actor 与证据形状，再看条件边，避免某条边的规则被另一条短路。
// 返回 nil 表示这条边既合法、条件也满足。
func Guard(in GuardInput) error {
	if !CanTransition(in.From, in.To) {
		return &GuardErr{Code: "illegal_transition",
			Msg: in.From + " -> " + in.To + " 不是合法迁移"}
	}
	if UserOnly(in.From, in.To) && in.ActorType != ActorUser {
		// ADR-019：两条受控例外——
		//   review->merged：仅实现 agent 且验收门满足（GateSatisfied）；
		//   review->queued：仅服务端在阻断结论后的自动返修派发（GateRejectAuthorized）。
		// system actor 与其它 user-only 边不变。
		agentMerge := in.To == RunMerged && in.ActorType == ActorAgent && in.GateSatisfied
		gateReject := in.To == RunQueued && in.ActorType == ActorAgent && in.GateRejectAuthorized
		if !agentMerge && !gateReject {
			return &GuardErr{Code: "actor_not_allowed",
				Msg: "只有 user 可以推进该迁移（agent 仅允许过门自合与验收门阻断打回）"}
		}
	}
	if NeedsEvidence(in.To) && !in.HasEvidence {
		// 形状缺失（没附证据）与附了但未通过可信核验是两个错误码：
		// 前者是调用方漏传，后者由 service 侧的证据核验给出。
		return &GuardErr{Code: "missing_evidence",
			Msg: "进入 review 必须附证据（head_sha / test_cmd / log_hash）"}
	}
	if in.To == RunQueued && (in.From == RunFailed || in.From == RunReview) {
		// 重派/打回都受 max_attempts 约束，否则可以无限重跑。
		if in.From == RunFailed && !in.Retryable {
			return &GuardErr{Code: "not_retryable", Msg: "failed -> queued 需要 retryable"}
		}
		if in.Attempt >= in.MaxAttempts {
			return &GuardErr{Code: "attempts_exhausted",
				Msg: "attempt 已达上限，不再自动重派"}
		}
	}
	return nil
}
