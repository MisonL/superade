package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// ProcSpec 描述一个被监管的子进程。Env 为完整环境键值列表（"K=V"），
// nil 表示继承当前进程环境——编排器始终显式合成，避免半继承。
type ProcSpec struct {
	Name    string
	Bin     string
	Args    []string
	Env     []string
	LogPath string
}

// Policy 是崩溃有界重启策略：Window 时长内最多 MaxRestarts 次重启，
// 间隔 BaseBackoff×2^(n-1)（上限 30s）；超限进入 failed 终态而不是无限
// crash-loop。Stop 先发优雅信号，超过 StopTimeout 升级为强杀。
type Policy struct {
	MaxRestarts int
	Window      time.Duration
	BaseBackoff time.Duration
	StopTimeout time.Duration
}

// DefaultPolicy 适配「桌面拉起的常驻本机服务」：健康进程很少重启，
// 连挂 5 次说明环境有问题，停下来把日志位置交给人。
func DefaultPolicy() Policy {
	return Policy{
		MaxRestarts: 5,
		Window:      10 * time.Minute,
		BaseBackoff: time.Second,
		StopTimeout: 15 * time.Second,
	}
}

// 进程阶段。
const (
	PhaseIdle         = "idle"
	PhaseRunning      = "running"
	PhaseWaitingRetry = "waiting_retry"
	PhaseStopping     = "stopping"
	PhaseFailed       = "failed"
	PhaseStopped      = "stopped"
)

// ProcState 是监管器状态快照。
type ProcState struct {
	Name     string `json:"name"`
	Phase    string `json:"phase"`
	PID      int    `json:"pid,omitempty"`
	Restarts int    `json:"restarts"`
	LastExit string `json:"last_exit,omitempty"`
}

// Supervisor 监管单个子进程：启动、崩溃有界重启、优雅停机。
// 时间相关行为（退避 sleep、窗口判断）都是注入点，CI 单测不起真实等待。
type Supervisor struct {
	spec   ProcSpec
	policy Policy
	sleep  func(ctx context.Context, d time.Duration) error
	now    func() time.Time
	logf   func(format string, args ...any)

	mu            sync.Mutex
	started       bool
	stopRequested bool
	stopCh        chan struct{}
	stopChClosed  bool
	terminated    bool
	phase         string
	cmd           *exec.Cmd
	pid           int
	restarts      int
	windowStart   time.Time
	lastExit      string
	done          chan struct{}
	doneClosed    bool
}

// NewSupervisor 构造监管器；未 Start 前不产生任何副作用。
func NewSupervisor(spec ProcSpec, p Policy) *Supervisor {
	if p.MaxRestarts <= 0 {
		p.MaxRestarts = 1
	}
	if p.Window <= 0 {
		p.Window = 10 * time.Minute
	}
	if p.BaseBackoff <= 0 {
		p.BaseBackoff = time.Second
	}
	if p.StopTimeout <= 0 {
		p.StopTimeout = 15 * time.Second
	}
	return &Supervisor{
		spec:   spec,
		policy: p,
		sleep:  nil, // 置 nil 走内置 sleepImpl；WithSleep 可替换（测试）
		stopCh: make(chan struct{}),
		now:    time.Now,
		logf:   func(string, ...any) {},
		phase:  PhaseIdle,
		done:   make(chan struct{}),
	}
}

// WithSleep 替换退避等待实现（测试注入）。
func (s *Supervisor) WithSleep(f func(ctx context.Context, d time.Duration) error) *Supervisor {
	s.sleep = f
	return s
}

// WithClock 替换时间源（测试注入）。
func (s *Supervisor) WithClock(f func() time.Time) *Supervisor {
	s.now = f
	return s
}

// WithLogger 注入状态日志回调。
func (s *Supervisor) WithLogger(f func(format string, args ...any)) *Supervisor {
	s.logf = f
	return s
}

// Start 同步完成首次 spawn（失败立刻可知），随后在后台监管。
func (s *Supervisor) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return fmt.Errorf("desktop: %s 已启动", s.spec.Name)
	}
	s.started = true
	s.windowStart = s.now()
	s.mu.Unlock()

	if s.spec.Bin == "" {
		s.setTerminal(PhaseFailed, "可执行文件为空")
		return fmt.Errorf("desktop: %s 缺少可执行文件", s.spec.Name)
	}
	if err := s.spawn(); err != nil {
		s.setTerminal(PhaseFailed, err.Error())
		return fmt.Errorf("desktop: 启动 %s 失败: %w", s.spec.Name, err)
	}
	go s.monitor(ctx)
	return nil
}

// Stop 幂等请求优雅停止：置停机标记并唤醒监管循环，由监管循环统一
// 发信号、宽限、升级强杀；本函数只等终态。ctx 超时返回错误。
func (s *Supervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started || s.doneClosed {
		s.mu.Unlock()
		return nil
	}
	if !s.stopChClosed {
		s.stopChClosed = true
		close(s.stopCh)
	}
	s.stopRequested = true
	if s.phase == PhaseRunning || s.phase == PhaseWaitingRetry {
		s.phase = PhaseStopping
	}
	s.mu.Unlock()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("desktop: %s 停止未在期限内完成: %w", s.spec.Name, ctx.Err())
	}
}

// Done 在监管器进入终态（failed/stopped）后关闭。
func (s *Supervisor) Done() <-chan struct{} { return s.done }

// State 返回当前快照。
func (s *Supervisor) State() ProcState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ProcState{
		Name:     s.spec.Name,
		Phase:    s.phase,
		PID:      s.pid,
		Restarts: s.restarts,
		LastExit: s.lastExit,
	}
}

// monitor 等进程退出并按策略重启；停机请求（Stop 或父 ctx 取消）时
// 走「优雅信号 → 宽限 → 强杀」的单一收尸路径，预算耗尽进 failed。
func (s *Supervisor) monitor(ctx context.Context) {
	for {
		s.mu.Lock()
		cmd := s.cmd
		s.mu.Unlock()
		if cmd == nil {
			return
		}
		waitCh := make(chan error, 1)
		go func(c *exec.Cmd) { waitCh <- c.Wait() }(cmd)

		select {
		case werr := <-waitCh:
			outcome := exitOutcome(werr)

			s.mu.Lock()
			if s.terminated {
				s.mu.Unlock()
				return
			}
			if s.stopRequested || ctx.Err() != nil {
				s.finishLocked(PhaseStopped, "优雅停止完成（"+outcome+"）")
				s.mu.Unlock()
				return
			}
			s.lastExit = outcome
			if s.now().Sub(s.windowStart) > s.policy.Window {
				s.restarts = 0
				s.windowStart = s.now()
			}
			if s.restarts >= s.policy.MaxRestarts {
				s.finishLocked(PhaseFailed,
					fmt.Sprintf("重启预算耗尽（%d 次/%s）: 最后一次 %s", s.policy.MaxRestarts, s.policy.Window, outcome))
				s.mu.Unlock()
				s.logf("%s 重启预算耗尽，进入 failed；日志: %s", s.spec.Name, s.spec.LogPath)
				return
			}
			s.restarts++
			backoff := cappedBackoff(s.policy.BaseBackoff, s.restarts)
			s.phase = PhaseWaitingRetry
			attempt := s.restarts
			s.mu.Unlock()
			s.logf("%s 退出（%s），%s 后第 %d 次重启", s.spec.Name, outcome, backoff, attempt)

			if err := s.waitBackoff(ctx, backoff); err != nil {
				s.mu.Lock()
				if !s.terminated {
					s.finishLocked(PhaseStopped, "收到停机请求（重启等待中）")
				}
				s.mu.Unlock()
				return
			}

			s.mu.Lock()
			if s.stopRequested || ctx.Err() != nil {
				s.finishLocked(PhaseStopped, "收到停机请求")
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()

			if err := s.spawn(); err != nil {
				s.mu.Lock()
				if !s.terminated {
					s.finishLocked(PhaseFailed, fmt.Sprintf("重启失败: %v", err))
				}
				s.mu.Unlock()
				return
			}

		case <-s.stopCh:
			s.terminateRunning(cmd, waitCh)
			return
		case <-ctx.Done():
			s.terminateRunning(cmd, waitCh)
			return
		}
	}
}

// terminateRunning 停机收尸：先优雅信号（Windows 为终止），宽限
// StopTimeout 后升级 Kill，再落 stopped 终态。
func (s *Supervisor) terminateRunning(cmd *exec.Cmd, waitCh <-chan error) {
	if cmd.Process != nil {
		_ = terminateProcess(cmd.Process)
	}
	grace := time.NewTimer(s.policy.StopTimeout)
	defer grace.Stop()
	select {
	case <-waitCh:
	case <-grace.C:
		s.logf("%s 优雅停止超时，升级为强制终止", s.spec.Name)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-waitCh:
		case <-time.After(5 * time.Second):
			s.logf("%s Kill 后仍未回收（pid 可能已失联），请人工检查", s.spec.Name)
		}
	}
	s.mu.Lock()
	if !s.terminated {
		s.finishLocked(PhaseStopped, "收到停机请求")
	}
	s.mu.Unlock()
}

// spawn 启动一次子进程实例（调用方保证无在跑的 cmd）。
func (s *Supervisor) spawn() error {
	if err := os.MkdirAll(filepath.Dir(s.spec.LogPath), 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(s.spec.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("打开日志文件失败: %w", err)
	}
	cmd := exec.Command(s.spec.Bin, s.spec.Args...)
	cmd.Env = s.spec.Env
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.SysProcAttr = childSysProcAttr()
	fmt.Fprintf(logf, "\n===== superade-desktop: 启动 %s @ %s =====\n",
		s.spec.Name, time.Now().Format(time.RFC3339))
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		return err
	}
	// 子进程已持有 dup 后的 fd，父侧句柄即可关闭，避免长期占用。
	_ = logf.Close()

	s.mu.Lock()
	s.cmd = cmd
	s.pid = cmd.Process.Pid
	s.phase = PhaseRunning
	pid := s.pid
	s.mu.Unlock()
	s.logf("%s 已启动 pid=%d", s.spec.Name, pid)
	return nil
}

// finishLocked 设终态并关闭 done（幂等）。调用方须持有 s.mu。
func (s *Supervisor) finishLocked(phase, note string) {
	if s.terminated {
		return
	}
	s.terminated = true
	s.phase = phase
	if note != "" {
		s.lastExit = note
	}
	s.cmd = nil
	if !s.doneClosed {
		s.doneClosed = true
		close(s.done)
	}
}

func (s *Supervisor) setTerminal(phase, note string) {
	s.mu.Lock()
	s.finishLocked(phase, note)
	s.mu.Unlock()
}

// waitBackoff 退避等待：ctx 取消或收到停机请求都会立即醒来，
// Stop 不会被最长 30s 的重启退避卡住。
func (s *Supervisor) waitBackoff(ctx context.Context, d time.Duration) error {
	if s.sleep != nil {
		return s.sleep(ctx, d)
	}
	return s.sleepImpl(ctx, d)
}

func (s *Supervisor) sleepImpl(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = time.Millisecond
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.stopCh:
		return errStopRequested
	case <-t.C:
		return nil
	}
}

var errStopRequested = errors.New("desktop: stop requested")

func exitOutcome(err error) string {
	if err == nil {
		return "exit status 0（意外正常退出）"
	}
	return err.Error()
}

func cappedBackoff(base time.Duration, attempt int) time.Duration {
	if attempt <= 0 {
		attempt = 1
	}
	d := base
	limit := 30 * time.Second
	for i := 1; i < attempt && d < limit; i++ {
		d *= 2
	}
	if d > limit {
		return limit
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		d = time.Millisecond
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// MergeEnv 以 base 为底、按 overrides 覆盖/追加，产出子进程完整环境。
// overrides 的键大小写按平台语义原样处理（我们只写自己知道的 SUPERADE_* 键）。
func MergeEnv(base []string, overrides map[string]string) []string {
	dropped := make(map[string]bool, len(overrides))
	for k := range overrides {
		dropped[k+"="] = true
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		eq := -1
		for i := 0; i < len(kv); i++ {
			if kv[i] == '=' {
				eq = i
				break
			}
		}
		if eq < 0 {
			continue
		}
		if dropped[kv[:eq+1]] {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if v == "" {
			continue
		}
		out = append(out, k+"="+v)
	}
	return out
}
