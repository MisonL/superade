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
