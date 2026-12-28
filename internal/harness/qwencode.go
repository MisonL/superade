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

// QwenCodeAdapter 是第二个 harness 适配器（MISON-31 · P1b 国产 CLI）：
// 以本机 Qwen Code CLI 的无头模式（`qwen --output-format stream-json`，提示词走 stdin）
// 驱动一次 run。协议按其在用版本（0.30.0）实测的公开事件形态适配——
// clean-room：只对接公开 CLI 接口，不引用其任何实现代码。
//
// 能力（ADR-018 §6 能力协商）：支持会话 resume（--resume <session_id>）、中断（SIGINT）、
// 用量解析（result.usage 的 input/output/cache_read tokens）、模型选择（-m）；
// 不支持运行中 steer（无头单轮 stream 无注入通道，ACP/daemon 模式属后续 harness 增强）——
// 路由层据此降级为"转后续 run"，与 claude-code 同一降级矩阵（见 SPEC-P1-03 §2）。
type QwenCodeAdapter struct {
	// ExecPath 允许注入 CLI 路径（测试假 CLI / SUPERADE_QWEN_BIN）；默认从 PATH 找 qwen。
	ExecPath string
}

func (a QwenCodeAdapter) bin() string {
	if a.ExecPath != "" {
		return a.ExecPath
	}
	return "qwen"
}

func (a QwenCodeAdapter) Name() string { return "qwen-code" }

func (a QwenCodeAdapter) Detect(ctx context.Context) (Capabilities, error) {
	if _, err := exec.LookPath(a.bin()); err != nil {
		return Capabilities{}, fmt.Errorf("qwen-code: 二进制不可用: %w", err)
	}
	// 与 claude-code 同口径：版本探针能执行才算可用（缺凭据不影响 Detect，运行期才暴露）。
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pctx, a.bin(), "--version").CombinedOutput()
	if err != nil {
		return Capabilities{}, fmt.Errorf("qwen-code: --version 探针失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return Capabilities{
		Resume:        true,
		SteerInFlight: false, // 能力协商：无头模式不支持运行中注入，降级为转后续 run
		Interrupt:     true,
		UsageSchema:   true,
		MCPSupport:    true,
		ModelSelect:   true,
	}, nil
}

// Version 返回 CLI 版本串（daemon hello 上报，best-effort）。
func (a QwenCodeAdapter) Version(ctx context.Context) string {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pctx, a.bin(), "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// NewSession 建一个空会话；Run/Resume 期间由 session 持有子进程。
func (a QwenCodeAdapter) NewSession(context.Context) (Session, error) {
	return &qwenSession{bin: a.bin()}, nil
}

type qwenSession struct {
	bin string
	mu  sync.Mutex
	cur *qwenProc
}

type qwenProc struct {
	cmd      *exec.Cmd
	stopMu   sync.Mutex
	stopKind string // "" | interrupted | stopped | idle_timeout | wall_timeout | cancelled
	done     chan struct{}
}

func (p *qwenProc) markStop(kind string) {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	if p.stopKind == "" {
		p.stopKind = kind
	}
}

func (p *qwenProc) stopReason() string {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	return p.stopKind
}

func (s *qwenSession) Run(ctx context.Context, spec LaunchSpec) (RunResult, error) {
	return s.execute(ctx, spec)
}

func (s *qwenSession) Resume(ctx context.Context, sessionRef string, spec LaunchSpec) (RunResult, error) {
	if strings.TrimSpace(sessionRef) == "" {
		return RunResult{}, errors.New("qwen-code: resume 需要非空 session ref（空值会落到会话选择器的交互模式）")
	}
	spec.ResumeRef = sessionRef
	return s.execute(ctx, spec)
}

func (s *qwenSession) Steer(context.Context, string, string) (bool, string) {
	return false, "steer_in_flight unsupported: qwen-code 无头模式无运行中注入通道（能力协商降级为后续 run）"
}

func (s *qwenSession) Interrupt(context.Context) error {
	s.mu.Lock()
	p := s.cur
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	p.markStop("interrupted")
	return interruptGroup(p.cmd)
}

func (s *qwenSession) Stop(context.Context) error {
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

// Reap 实现 Reaper（与 claude-code 同一口径，见 MISON-41）。
func (s *qwenSession) Reap(_ context.Context, in ReapRequest) ReapResult {
	kind := in.StopKind
	if kind == "" {
		kind = "cancelled"
	}
	p := WaitReapTarget(func() *qwenProc {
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

// qwenStreamLine 对应 `qwen -o stream-json` 的逐行事件（0.30.0 实测形态）。
// 事件族与 claude-code 兼容（system/init、assistant、user、result，另有
// stream_event 局部事件原样透传），result 额外带 error.message/terminal_reason
// 用于失败诊断。
type qwenStreamLine struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
	NumTurns  int    `json:"num_turns"`
	Usage     *struct {
		InputTokens          int64 `json:"input_tokens"`
		OutputTokens         int64 `json:"output_tokens"`
		CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
	} `json:"usage"`
	Model string `json:"model"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Message *struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

func (s *qwenSession) execute(ctx context.Context, spec LaunchSpec) (RunResult, error) {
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

	// 提示词走 stdin（qwen 帮助文档口径：stdin 或命令行参数皆可；stdin 不落
	// ps 可见的 argv，大提示也不受 ARG_MAX 限制）。-p 在其新版 CLI 已标 deprecated，
	// 只传 stdin 即进入无头单轮。
	args := []string{"--output-format", "stream-json"}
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

	p := &qwenProc{cmd: cmd, done: make(chan struct{})}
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

	// 取消落在 Run 与 Reap 认领之间的窄缝时（ctx 已取消、没人来收），自己把进程收口
	// （与 claude-code 同一口径，MISON-41）。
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
		resultMsg string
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
			var ln qwenStreamLine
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
					if ln.Error != nil {
						resultMsg = strings.TrimSpace(ln.Error.Message)
					}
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
			// qwen 的 result.error.message 比 stderr 更定位（如 401 未配 key）；
			// 缺省时退回 result 正文。
			if resultMsg != "" {
				msg = resultMsg
			} else if len(res.Summary) > 0 {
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
