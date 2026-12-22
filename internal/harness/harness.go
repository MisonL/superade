package harness

import (
	"context"
	"errors"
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

type LaunchSpec struct {
	WorktreePath  string
	Branch        string
	Prompt        string
	Model         string
	MCPServers    []string
	AllowedEgress []string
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
}

type Usage struct {
	ModelIn      int64
	ModelOut     int64
	UnknownModel bool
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
