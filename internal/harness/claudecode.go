package harness

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ClaudeCodeAdapter 是首个 harness 适配器：以本机 Claude Code CLI 的 headless 模式
// （`claude -p --output-format stream-json --verbose`）驱动一次 run。
//
// 能力（ADR-018 §6 能力协商）：支持会话 resume（--resume）、中断（SIGINT）、用量解析；
// 不支持运行中 steer（headless 单轮 stream 没有注入通道）——路由层据此降级为"转后续 run"。
type ClaudeCodeAdapter struct {
	// ExecPath 允许测试注入假 CLI；默认从 PATH 找 claude。
	ExecPath string
}

func (a ClaudeCodeAdapter) bin() string {
	if a.ExecPath != "" {
		return a.ExecPath
	}
	return "claude"
}

func (a ClaudeCodeAdapter) Name() string { return "claude-code" }

func (a ClaudeCodeAdapter) Detect(ctx context.Context) (Capabilities, error) {
	if _, err := exec.LookPath(a.bin()); err != nil {
		return Capabilities{}, fmt.Errorf("claude-code: 二进制不可用: %w", err)
	}
	// 一次快速版本探针：能执行才算可用（缺凭据不影响 Detect，运行期才暴露）。
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pctx, a.bin(), "--version").CombinedOutput()
	if err != nil {
		return Capabilities{}, fmt.Errorf("claude-code: --version 探针失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return Capabilities{
		Resume:        true,
		SteerInFlight: false, // 能力协商：不支持运行中注入，降级为转后续 run
		Interrupt:     true,
		UsageSchema:   true,
		MCPSupport:    true,
		ModelSelect:   true,
	}, nil
}

// Version 返回 CLI 版本串（daemon 注册能力时上报，best-effort）。
func (a ClaudeCodeAdapter) Version(ctx context.Context) string {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pctx, a.bin(), "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// NewSession 建一个空会话；Run/Resume 期间由 session 持有子进程。
func (a ClaudeCodeAdapter) NewSession(context.Context) (Session, error) {
	return &claudeSession{bin: a.bin()}, nil
}

const (
	defaultIdleTimeout = 10 * time.Minute
	defaultWallTimeout = 30 * time.Minute
	defaultKillGrace   = 5 * time.Second
)

type claudeSession struct {
	bin string
	mu  sync.Mutex
	cur *claudeProc
}

type claudeProc struct {
	cmd      *exec.Cmd
	stopMu   sync.Mutex
	stopKind string // "" | interrupted | stopped | idle_timeout | wall_timeout | cancelled
	done     chan struct{}
}

func (p *claudeProc) markStop(kind string) {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	if p.stopKind == "" {
		p.stopKind = kind
	}
}

func (p *claudeProc) stopReason() string {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	return p.stopKind
}

func (s *claudeSession) Run(ctx context.Context, spec LaunchSpec) (RunResult, error) {
	return s.execute(ctx, spec)
}

func (s *claudeSession) Resume(ctx context.Context, sessionRef string, spec LaunchSpec) (RunResult, error) {
	if strings.TrimSpace(sessionRef) == "" {
		return RunResult{}, errors.New("claude-code: resume 需要非空 session ref")
	}
	spec.ResumeRef = sessionRef
	return s.execute(ctx, spec)
}

func (s *claudeSession) Steer(context.Context, string, string) (bool, string) {
	return false, "steer_in_flight unsupported: claude-code headless 模式无运行中注入通道（能力协商降级为后续 run）"
}

func (s *claudeSession) Interrupt(ctx context.Context) error {
	s.mu.Lock()
	p := s.cur
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	p.markStop("interrupted")
	return interruptGroup(p.cmd)
}

func (s *claudeSession) Stop(ctx context.Context) error {
	s.mu.Lock()
	p := s.cur
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	p.markStop("stopped")
	terminateGroup(p.cmd, defaultKillGrace)
	return nil
}

// Reap 实现 Reaper：取消/打断时按进程组 SIGINT→SIGTERM→SIGKILL 收口并回报终局，
// 让服务端拿到"怎么收的、收干净没有"的事实（MISON-41）。
func (s *claudeSession) Reap(_ context.Context, in ReapRequest) ReapResult {
	kind := in.StopKind
	if kind == "" {
		kind = "cancelled"
	}
	// 子进程可能还在 Start 的窄缝里：等它一下再收，不当作"没进程可收"。
	p := WaitReapTarget(func() *claudeProc {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur
	}, in.Grace)
	if p == nil {
		return ReapResult{Escalation: EscalationNoProcess, TreeGone: true}
	}
	p.markStop(kind)
	return reapGroup(p.cmd, p.done, in.Grace)
}

// Close 回收进程与管道；幂等。
func (s *claudeSession) Close(ctx context.Context) error {
	_ = s.Stop(ctx)
	return nil
}

type claudeStreamLine struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
	NumTurns  int    `json:"num_turns"`
	// usage 字段（result 事件）
	Usage *struct {
		InputTokens          int64 `json:"input_tokens"`
		OutputTokens         int64 `json:"output_tokens"`
		CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
	} `json:"usage"`
	// system/init 的模型名
	Model string `json:"model"`
	// assistant/user 消息体
	Message *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// extractText 从 assistant/user 的 content 数组里拼出文本（text / tool_result 块）。
func extractText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
		Name    string          `json:"name"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var sb strings.Builder
	for _, b := range blocks {
		switch b.Type {
		case "text":
			sb.WriteString(b.Text)
			sb.WriteString("\n")
		case "tool_use":
			sb.WriteString("[tool_use] " + b.Name + "\n")
		case "tool_result":
			// content 可能是字符串或数组
			var s string
			if json.Unmarshal(b.Content, &s) == nil {
				sb.WriteString(s)
				sb.WriteString("\n")
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

func (s *claudeSession) execute(ctx context.Context, spec LaunchSpec) (RunResult, error) {
	wall := spec.WallTimeout
	if wall <= 0 {
		wall = defaultWallTimeout
	}
	idle := spec.IdleTimeout
	if idle <= 0 {
		idle = defaultIdleTimeout
	}
	runCtx, cancelWall := context.WithTimeout(ctx, wall)
	defer cancelWall()

	args := []string{"-p", "--output-format", "stream-json", "--verbose"}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	if spec.ResumeRef != "" {
		args = append(args, "--resume", spec.ResumeRef)
	}
	args = append(args, spec.ExtraArgs...)

	cmd := exec.Command(s.bin, args...)
	if spec.WorktreePath != "" {
		cmd.Dir = spec.WorktreePath
	}
	cmd.Stdin = strings.NewReader(spec.Prompt)
	base := spec.BaseEnv
	if base == nil {
		base = os.Environ()
	}
	cmd.Env = append(base, spec.Env...)
	if spec.ProcAttr != nil {
		cmd.SysProcAttr = spec.ProcAttr
	}
	setProcessGroup(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return RunResult{}, &Failure{Stage: "start", Reason: "pipe_failed", Retryable: true, Err: err}
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return RunResult{}, &Failure{Stage: "start", Reason: "pipe_failed", Retryable: true, Err: err}
	}
	if err := cmd.Start(); err != nil {
		return RunResult{}, &Failure{Stage: "start", Reason: "harness_start_failed", Retryable: true, Err: err}
	}

	p := &claudeProc{cmd: cmd, done: make(chan struct{})}
	s.mu.Lock()
	s.cur = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.cur == p {
			s.cur = nil
		}
		s.mu.Unlock()
	}()

	// 取消落在 Run 与 Reap 认领之间的窄缝时（ctx 已取消、没人来收），自己把进程收口：
	// 已取消的 run 不该让 harness 在后台跑完（MISON-41）。
	if ctx.Err() != nil {
		p.markStop("cancelled")
		go reapGroup(cmd, p.done, defaultKillGrace)
	}

	// stderr 限量收集，只用于失败诊断（不把原文刷进日志/事件流）。
	var stderrBuf limitedBuffer
	go func() {
		_, _ = io.Copy(&stderrBuf, stderrPipe)
	}()

	// 无输出看门狗：超过 idle 没有新行 → 判 idle_timeout 并中断进程。
	var idleFired atomic.Bool
	idleTimer := time.AfterFunc(idle, func() {
		if p.stopReason() == "" {
			idleFired.Store(true)
			p.markStop("idle_timeout")
		}
		_ = interruptGroup(cmd)
		go func() {
			time.Sleep(defaultKillGrace)
			terminateGroup(cmd, time.Second)
		}()
	})
	defer idleTimer.Stop()

	// 墙钟到点：中断并给宽限期。
	go func() {
		select {
		case <-runCtx.Done():
			if ctx.Err() == nil { // 是墙钟超时而非外部取消
				p.markStop("wall_timeout")
				_ = interruptGroup(cmd)
			}
		case <-p.done:
		}
	}()

	var (
		res       RunResult
		sawResult bool
		resultErr bool
		resultSub string
		lastText  string
		logHash   = sha256.New()
	)
	emit := func(ev StreamEvent) {
		if spec.OnEvent != nil {
			spec.OnEvent(ev) // 约定：回调不得阻塞（daemon 侧只做内存入队）
		}
	}

	reader := bufio.NewReaderSize(stdout, 64*1024)
	for {
		line, rerr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			idleTimer.Reset(idle)
			logHash.Write(trimmed)
			logHash.Write([]byte{'\n'})
			var ln claudeStreamLine
			if jerr := json.Unmarshal(trimmed, &ln); jerr != nil {
				emit(StreamEvent{Kind: "raw", Text: string(trimmed), Raw: append(json.RawMessage(nil), trimmed...)})
			} else {
				ev := StreamEvent{Kind: ln.Type, SessionID: ln.SessionID, Raw: append(json.RawMessage(nil), trimmed...)}
				switch ln.Type {
				case "system":
					ev.Kind = "init"
					ev.Text = ln.Subtype
				case "assistant":
					if ln.Message != nil {
						ev.Text = extractText(ln.Message.Content)
						if ev.Text != "" {
							lastText = ev.Text
						}
					}
				case "user":
					if ln.Message != nil {
						ev.Text = extractText(ln.Message.Content)
					}
				case "result":
					ev.Text = ln.Result
					sawResult = true
					resultErr = ln.IsError
					resultSub = ln.Subtype
					res.Summary = ln.Result
					res.SessionRef = ln.SessionID
					if ln.Usage != nil {
						res.Usage.ModelIn = ln.Usage.InputTokens
						res.Usage.ModelOut = ln.Usage.OutputTokens
						res.Usage.CacheRead = ln.Usage.CacheReadInputTokens
					}
				}
				emit(ev)
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				emit(StreamEvent{Kind: "stderr", Text: rerr.Error()})
			}
			break
		}
	}

	waitErr := cmd.Wait()
	close(p.done)

	if res.Summary == "" && lastText != "" {
		res.Summary = lastText
	}

	stopKind := p.stopReason()
	if stopKind == "idle_timeout" || idleFired.Load() {
		return res, &Failure{Stage: "runtime", Reason: "idle_timeout", Retryable: true,
			Message: "harness 超过 " + idle.String() + " 无输出，已中断"}
	}
	if stopKind == "wall_timeout" {
		return res, &Failure{Stage: "runtime", Reason: "wall_timeout", Retryable: true,
			Message: "harness 超过 " + wall.String() + " 未完成，已中断"}
	}
	if stopKind == "stopped" || stopKind == "interrupted" {
		return res, &Failure{Stage: "runtime", Reason: stopKind, Retryable: true,
			Message: "run 被 " + stopKind + " 终止"}
	}
	if stopKind == "cancelled" {
		// 服务端下发的取消是终局意图：不再自动重派（retryable=false），
		// 由 daemon 以 run.cancelled 回执收口（MISON-41）。
		return res, &Failure{Stage: "runtime", Reason: "cancelled", Retryable: false,
			Message: "run 被取消，进程树已收"}
	}
	if waitErr != nil || resultErr {
		reason := "harness_exit_nonzero"
		msg := strings.TrimSpace(stderrBuf.String())
		if sawResult && resultErr {
			reason = "harness_result_error"
			if resultSub != "" {
				reason = "harness_" + resultSub
			}
			if len(res.Summary) > 0 {
				msg = res.Summary
			}
		}
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return res, &Failure{Stage: "runtime", Reason: reason, Message: msg, Retryable: waitErr == nil, Err: waitErr}
	}
	if !sawResult {
		return res, &Failure{Stage: "runtime", Reason: "missing_result_event", Retryable: true,
			Message: "流结束但未见 result 事件"}
	}
	// LogHash 供 daemon 侧组装 evidence（证据不可自证，服务端还要核）。
	res.Evidence.LogHash = "sha256:" + hex.EncodeToString(logHash.Sum(nil))
	return res, nil
}

// limitedBuffer 只留最后 N 字节（stderr 诊断不撑爆内存）。
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max == 0 {
		b.max = 8 * 1024
	}
	b.buf.Write(p)
	if b.buf.Len() > b.max {
		s := b.buf.String()
		b.buf.Reset()
		b.buf.WriteString(s[len(s)-b.max:])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
