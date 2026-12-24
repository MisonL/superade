package domain

import "time"

// ID 是所有领域对象使用的字符串主键（ULID 形态由 store 层生成；此处保持无依赖）。
type ID string

// StatusCategory 描述生命周期分类，与 SPEC-P1-03 对齐。
type StatusCategory int

const (
	CatUnstarted StatusCategory = iota
	CatStarted
	CatDone
	CatCancelled
)

// Run 状态：见 SPEC-P1-03 §3。
const (
	RunQueued      = "queued"
	RunClaimed     = "claimed"
	RunPreparing   = "preparing"
	RunWorking     = "working"
	RunInterrupted = "interrupted"
	RunReview      = "review"
	RunBlocked     = "blocked"
	RunDeferred    = "deferred"
	RunCancelling  = "cancelling"
	RunCancelled   = "cancelled"
	RunOrphaned    = "orphaned"
	RunFailed      = "failed"
	RunMerged      = "merged"
	RunCoalesced   = "coalesced"
)

// Issue / Actor / Evidence 等最小类型，供上层与测试使用。
type ActorType string

// 站内通知 kind（MISON-17，SPEC-P1-02 §11 的 type 维度）：事件类型即偏好静音的粒度。
// '*' 是 user_notify_pref.kind 的通配值（关闭全部 inapp 通知），不作为通知本身的 kind 写入。
const (
	NotifyReview   = "review"   // run 进待评审（等人拍板）
	NotifyRejected = "rejected" // 评审打回（返工开始，相关人要知情）
	NotifyBlocked  = "blocked"  // run 阻塞（证据缺失/等人答复）
	NotifyMerged   = "merged"   // 合并完成（本轮交付闭环）
	// MISON-18（M5-C）软性预算告警：warn=用量到达预警阈值，over=超出预算上限。
	// 两者都只发信号不拦 run（预算是治理可见性，不是门禁），受众是 workspace owner/admin。
	NotifyBudgetWarn = "budget_warn"
	NotifyBudgetOver = "budget_over"
	NotifyKindAll    = "*" // 偏好通配：整渠道静音
)

// NotifyKinds 是允许落库与出现在偏好里的显式 kind 集合。
var NotifyKinds = []string{
	NotifyReview, NotifyRejected, NotifyBlocked, NotifyMerged,
	NotifyBudgetWarn, NotifyBudgetOver,
}

const (
	ActorUser  ActorType = "user"
	ActorAgent ActorType = "agent"
	ActorSys   ActorType = "system"
)

// Evidence 是产出证据（run.done 携带），服务端独立核验，不接受 agent 自证为唯一来源。
type Evidence struct {
	HeadSHA     string
	TestCmd     string
	TestExit    int
	HasTest     bool
	LogHash     string
	CIRef       string
	VerifiedBy  string // ci | daemon | human_override（SPEC-P1-02 §6）
	CollectedAt time.Time
}

// 证据核验来源（SPEC-P1-03 §4）：P1a 只有 ci 能放行 review；
// daemon 只是降级标记，human_override 需要 admin 且必须写审计。
const (
	VerifiedByCI     = "ci"
	VerifiedByDaemon = "daemon"
	VerifiedByHuman  = "human_override"
)

// CIVerified 报告证据是否由可信 CI 源核验（唯一可放行进 review 的来源）。
func (e Evidence) CIVerified() bool {
	return e.VerifiedBy == VerifiedByCI && e.HeadSHA != ""
}

// Lease 是一次运行时租约。epoch 单调递增：旧 epoch 的写入必须被拒（fencing），
// 这样断线重连的双 daemon 不会互相覆盖。
type Lease struct {
	RunID     string
	Epoch     int64
	RuntimeID string
	ExpiresAt time.Time
}

// Usable 报告该租约在 now 时刻是否仍属于有效持有者。
func (l Lease) Usable(now time.Time) bool {
	return l.Epoch >= 1 && l.ExpiresAt.After(now)
}
