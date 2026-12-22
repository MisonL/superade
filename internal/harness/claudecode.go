package harness

import "context"

// ClaudeCodeAdapter 是 P1a 首个 harness 适配骨架：以 headless `-p` + JSON 流驱动。
// 此处仅提供可编译的接口实现，真实进程编排在 MISON-4。
type ClaudeCodeAdapter struct{}

func (ClaudeCodeAdapter) Name() string { return "claude-code" }

func (ClaudeCodeAdapter) Detect(context.Context) (Capabilities, error) {
	return Capabilities{
		Resume:        true,
		SteerInFlight: false, // 不支持时路由层降级为"转后续 run"
		Interrupt:     true,
		UsageSchema:   true,
		MCPSupport:    true,
		ModelSelect:   true,
	}, nil
}

type claudeSession struct{}

func (claudeSession) Run(context.Context, LaunchSpec) (RunResult, error) {
	return RunResult{Summary: "not implemented: MISON-4 wires headless process"}, nil
}
func (claudeSession) Resume(context.Context, string, LaunchSpec) (RunResult, error) {
	return RunResult{}, ErrCapabilityUnsupported
}
func (claudeSession) Steer(context.Context, string, string) (bool, string) {
	return false, "steer unsupported: not in capabilities"
}
func (claudeSession) Interrupt(context.Context) error { return nil }
func (claudeSession) Stop(context.Context) error      { return nil }

func (a ClaudeCodeAdapter) NewSession(context.Context) (Session, error) {
	return claudeSession{}, nil
}
