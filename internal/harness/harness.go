package harness

import (
	"context"
	"encoding/json"
	"errors"
	"syscall"
	"time"
)

// Capabilities 描述某 harness 支持的能力（能力协商 + 优雅降级）。
type Capabilities struct {
	Resume        bool
	SteerInFlight bool // 运行中注入
	Interrupt     bool
	UsageSchema   bool // 报告 token/成本
	MCPSupport    bool
	ModelSelect   bool
}

// CapsMap 把能力声明投影为协议键值表（daemon hello 上报与 doctor 探测输出共用口径）。
func CapsMap(c Capabilities) map[string]bool {
	return map[string]bool{
		"resume": c.Resume, "steer_in_flight": c.SteerInFlight, "interrupt": c.Interrupt,
		"usage_schema": c.UsageSchema, "mcp_support": c.MCPSupport, "model_select": c.ModelSelect,
	}
}

type LaunchSpec struct {
	WorktreePath  string
	Branch        string
	Prompt        string
	Model         string
	MCPServers    []string
	AllowedEgress []string

	// OnEvent 非空时逐条收到 harness 转录事件（channel 满时丢弃并计数，绝不阻塞进程读取）。
	OnEvent func(StreamEvent)
	// Env 是运行期注入的额外环境变量（key=value），不落盘、不进日志。
	Env []string
	// BaseEnv 非空时替代 os.Environ() 作为子进程基础环境（OS 级隔离的洗除结果）。
	BaseEnv []string
	// ProcAttr 非 nil 时以该属性启动进程（root 下降权；nil 沿用当前身份）。
	ProcAttr *syscall.SysProcAttr
	// IdleTimeout 无输出看门狗；WallTimeout 整段运行上限。零值取默认。
	IdleTimeout time.Duration
	WallTimeout time.Duration
	// ResumeRef 是上一次 run 的会话引用（能力 sessionReuse），用于返工续跑。
	ResumeRef string
	// ExtraArgs 追加到 harness 命令行（daemon 侧测试注入用）。
	ExtraArgs []string
	// SkillsRef 是本次 run 注入的技能最小引用（MISON-33：正文已由服务端拼进 Prompt，
	// 这里只带名字/revision 供日志与后续能力使用；适配器不解读该字段）。
	SkillsRef []SkillRef
}

// SkillRef 是一次 run 所用技能的最小引用（daemon 组装 LaunchSpec 时从 run.start 填充）。
type SkillRef struct {
	ID        string
	Name      string
	Revision  int32
	Skipped   bool // 整条省略（注入预算耗尽）
	Truncated bool // 正文被截
}

// StreamEvent 是一条 harness 转录事件（进 run_event，不入审计链）。
type StreamEvent struct {
	Kind      string          `json:"kind"` // init | assistant | user | result | stderr
	Text      string          `json:"text"`
	Raw       json.RawMessage `json:"raw,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
}

type Evidence struct {
	HeadSHA  string
	TestCmd  string
	TestExit int
	HasTest  bool
	LogHash  string
}

type RunResult struct {
	Summary  string
	Evidence Evidence
	Usage    Usage
	// SessionRef 是 harness 会话引用（claude 的 session_id），返工续跑用。
	SessionRef string
	// DroppedEvents 报告转录事件因消费方过慢被丢了多少条（可观测，不静默）。
	DroppedEvents int
}

type Usage struct {
	ModelIn      int64
	ModelOut     int64
	CacheRead    int64
	Model        string
	UnknownCost  bool
	UnknownModel bool
}

// Failure 描述一次 harness 运行失败（映射到 run.failed 的 stage/reason_code）。
type Failure struct {
	Stage     string // prepare | start | runtime | stop
	Reason    string
	Message   string
	Retryable bool
	Err       error
}

func (f *Failure) Error() string {
	if f.Err != nil {
		return f.Reason + ": " + f.Err.Error()
	}
	return f.Reason + ": " + f.Message
}

func (f *Failure) Unwrap() error { return f.Err }

// 进程树收口的终局标签（run.cancelled / run.interrupted 的 escalation 字段口径）。
const (
	EscalationSigint      = "sigint"       // SIGINT 就收住了
	EscalationSigterm     = "sigterm"      // 升级到 SIGTERM 才收住
	EscalationSigkill     = "sigkill"      // 升级到 SIGKILL 才收住
	EscalationAlreadyGone = "already_gone" // 下达时子进程已退出
	EscalationNoProcess   = "no_process"   // 这个会话还没起过子进程
	EscalationKillNoGroup = "kill"         // 非 Unix：无进程组语义，只终止直接子进程
)

// ReapResult 报告一次进程树收口的过程与终局（MISON-41：取消要能说清怎么收的、
// 收干净没有，不能只回一句"已取消"）。
type ReapResult struct {
	// Escalation 是最后生效的信号（见上面的常量）。
	Escalation string
	// TreeGone 表示有界轮询内该执行体已不可寻址。Unix 按进程组确认（含 harness
	// 自己拉起的工具子进程）；Windows 无进程组语义，只确认直接子进程，
	// 孙进程残留属 ADR-020 记下的已知边界（Job Object 后续项）。
	TreeGone bool
	// ResidualPIDs 是残留进程的下界：0 = 确认收干净；≥1 = 仍有成员可寻址
	// （无进程组枚举接口时按"至少一个"报，绝不报 0 冒充收干净）。
	ResidualPIDs int
}

// ReapRequest 是一次进程树收口的参数。
type ReapRequest struct {
	// Grace 是每一级信号后的宽限期（SIGINT → SIGTERM → SIGKILL 逐级用它计时）。
	Grace time.Duration
	// StopKind 写进会话的停止标记（cancelled | interrupted），决定 execute
	// 回给上层的 Failure.Reason 口径。
	StopKind string
}

// Reaper 是会话的分级收进程能力：SIGINT → SIGTERM → SIGKILL，每级给宽限期，
// 收完再回报 escalation（Session.Interrupt 只发一次 SIGINT，看门狗用它；
// 取消/打断要的是"确保停了 + 知道是怎么停的"）。
type Reaper interface {
	Reap(ctx context.Context, in ReapRequest) ReapResult
}

// WaitReapTarget 在 grace 窗口内等会话登记当前子进程：Run 已调用但子进程还没
// Start 完的那条窄缝里到达的取消，不能当作"没进程可收"直接放过，否则一个已取消
// 的 run 的 harness 会在后台跑完。返回 nil 表示窗口内始终没有子进程。
func WaitReapTarget[T any](get func() *T, grace time.Duration) *T {
	if grace <= 0 {
		grace = 500 * time.Millisecond
	}
	deadline := time.Now().Add(grace)
	for {
		if p := get(); p != nil {
			return p
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Session 是一个 run 的会话抽象（统一 chat/terminal 型 harness，绝不 scrape PTY）。
type Session interface {
	Run(ctx context.Context, spec LaunchSpec) (RunResult, error)
	Resume(ctx context.Context, sessionRef string, spec LaunchSpec) (RunResult, error)
	Steer(ctx context.Context, injectID, msg string) (accepted bool, reason string) // 幂等，带 id
	Interrupt(ctx context.Context) error
	Stop(ctx context.Context) error
}

// Adapter 是某 harness CLI 的适配契约，自报能力。
type Adapter interface {
	Name() string
	Detect(ctx context.Context) (Capabilities, error)
	NewSession(ctx context.Context) (Session, error)
}

var ErrCapabilityUnsupported = errors.New("harness: capability not supported by this adapter")
