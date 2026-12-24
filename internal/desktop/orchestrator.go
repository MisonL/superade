package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// ProcStarter 是编排器对 Supervisor 的最小依赖面（测试注入 fake）。
type ProcStarter interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	State() ProcState
}

// Deps 是编排器的全部注入点；零值字段由 NewOrchestrator 填默认实现。
type Deps struct {
	Env       Env
	BaseEnv   func() []string // 子进程环境基底，默认 os.Environ
	Shell     Shell
	Probe     func(ctx context.Context, url string) (int, error)
	Browser   func(ctx context.Context, uri string) error
	StartProc func(spec ProcSpec, p Policy) ProcStarter
	Sleep     func(ctx context.Context, d time.Duration) error
	Alive     func(pid int) bool
	KillGroup func(pgid int) error
	GroupOf   func(pid int) int
	Now       func() time.Time
	GOOS      string
	LookPath  func(string) (string, error)
	Out       io.Writer // 人类可读的运行提示（stderr 语义）
	Policy    Policy
	// 健康探测窗口：server 起进程后要等它 listen；数据库不通时进程会直接退出，
	// 由监管器状态提前终止等待。
	HealthTimeout time.Duration
	HealthEvery   time.Duration
	ReapTimeout   time.Duration
}

// Orchestrator 编排本机进程：单实例锁 → 残留回收 → server → 健康 →
// embedded daemon → 状态文件；Stop 逆序优雅收尾。
type Orchestrator struct {
	opts Options
	deps Deps

	lock    *InstanceLock
	server  ProcStarter
	daemon  ProcStarter
	started bool
	stopped bool
}

// NewOrchestrator 补全注入点默认值。
func NewOrchestrator(o Options, d Deps) *Orchestrator {
	if d.Env == nil {
		d.Env = OSEnv{}
	}
	if d.BaseEnv == nil {
		d.BaseEnv = os.Environ
	}
	if d.Shell == nil {
		d.Shell = boundShell()
	}
	if d.Probe == nil {
		d.Probe = HTTPStatusProbe
	}
	if d.StartProc == nil {
		d.StartProc = func(spec ProcSpec, p Policy) ProcStarter {
			s := NewSupervisor(spec, p)
			if d.Sleep != nil {
				s.WithSleep(d.Sleep)
			}
			if d.Out != nil {
				out := d.Out
				s.WithLogger(func(format string, args ...any) {
					fmt.Fprintf(out, "supervisor: "+format+"\n", args...)
				})
			}
			return s
		}
	}
	if d.Sleep == nil {
		d.Sleep = sleepCtx
	}
	if d.Alive == nil {
		d.Alive = processAlive
	}
	if d.KillGroup == nil {
		d.KillGroup = terminateProcessGroup
	}
	if d.GroupOf == nil {
		d.GroupOf = processGroupOf
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.GOOS == "" {
		d.GOOS = runtime.GOOS
	}
	if d.LookPath == nil {
		d.LookPath = exec.LookPath
	}
	if d.Out == nil {
		d.Out = io.Discard
	}
	if d.Policy == (Policy{}) {
		d.Policy = DefaultPolicy()
	}
	if d.HealthTimeout == 0 {
		d.HealthTimeout = 60 * time.Second
	}
	if d.HealthEvery == 0 {
		d.HealthEvery = time.Second
	}
	if d.ReapTimeout == 0 {
		d.ReapTimeout = 5 * time.Second
	}
	if d.Browser == nil {
		d.Browser = func(ctx context.Context, uri string) error {
			return OpenInSystemBrowser(ctx, d.GOOS, uri, d.LookPath, nil)
		}
	}
	return &Orchestrator{opts: o, deps: d}
}

// Start 执行编排。任一步失败都会把已启动的部分停干净再返回错误——
// 不留半启动状态。
func (oc *Orchestrator) Start(ctx context.Context) error {
	if oc.started {
		return errors.New("desktop: 编排已启动，Start 只能调用一次")
	}
	oc.started = true
	fail := func(err error) error {
		oc.cleanup(context.WithoutCancel(ctx))
		return err
	}

	for _, n := range oc.opts.Notices {
		oc.notify(n)
	}
	if err := os.MkdirAll(oc.opts.DataDir, 0o700); err != nil {
		return fail(fmt.Errorf("创建数据目录失败: %w", err))
	}
	if err := os.MkdirAll(oc.opts.LogsDir, 0o700); err != nil {
		return fail(fmt.Errorf("创建日志目录失败: %w", err))
	}

	lock, err := AcquireInstanceLock(oc.opts.LockPath)
	if err != nil {
		if errors.Is(err, ErrInstanceRunning) {
			return fail(fmt.Errorf("%w（锁文件 %s）；若确认无实例在跑，删除锁文件后重试", ErrInstanceRunning, oc.opts.LockPath))
		}
		return fail(err)
	}
	oc.lock = lock

	// 预检：server 二进制与数据库 DSN——缺了就不起，绝不静默半启动。
	if oc.opts.ServerBin == "" {
		return fail(&GuideError{
			Code:    "missing_server_bin",
			Message: "未找到 server 可执行文件",
			Recover: "make build 产出 bin/server（桌面会自动取同目录兄弟件）；或 --server-bin / SUPERADE_DESKTOP_SERVER_BIN 显式指定",
		})
	}
	if oc.opts.DatabaseURL == "" {
		return fail(&GuideError{
			Code:    "missing_database",
			Message: "SUPERADE_DATABASE_URL 未配置",
			Recover: "桌面数据默认全本地：先起 PostgreSQL（README 快速开始有 docker 命令）并 export SUPERADE_DATABASE_URL，再重跑 superade-desktop run",
		})
	}

	// 密钥：环境未提供三把 key 时，在数据目录首启生成（0600，只落本机）。
	envOverrides := map[string]string{
		"SUPERADE_HTTP_ADDR":    oc.opts.HTTPAddr,
		"SUPERADE_DATABASE_URL": oc.opts.DatabaseURL,
	}
	if !KeyEnvReady(oc.deps.Env) {
		created, kerr := EnsureKeyFile(oc.opts.KeyFile, keyReader())
		if kerr != nil {
			return fail(fmt.Errorf("server 密钥不可用: %w", kerr))
		}
		if created {
			oc.notify("首启已在数据目录生成服务密钥（0600）: " + oc.opts.KeyFile)
		}
		envOverrides["SUPERADE_KEY_FILE"] = oc.opts.KeyFile
	}

	// 崩溃/强杀残留回收：上次状态文件里记录的进程组若还活着，先收掉，
	// 否则新 server 会撞端口占用（「强杀后重开恢复」的自动路径）。
	oc.reapStale(ctx)

	// --- server
	serverSpec := ProcSpec{
		Name:    "server",
		Bin:     oc.opts.ServerBin,
		LogPath: filepath.Join(oc.opts.LogsDir, "server.log"),
		Env:     MergeEnv(oc.deps.BaseEnv(), envOverrides),
	}
	oc.server = oc.deps.StartProc(serverSpec, oc.deps.Policy)
	if err := oc.server.Start(ctx); err != nil {
		return fail(fmt.Errorf("server 子进程启动失败: %w", err))
	}

	// --- 健康探测（有界）
	if err := oc.waitHealthy(ctx); err != nil {
		return fail(err)
	}
	oc.notify("server 已就绪: " + oc.opts.BaseURL)

	// --- embedded daemon
	token, terr := AgentToken(oc.deps.Env, oc.opts)
	if terr != nil {
		oc.notify("agent token 不可用，embedded daemon 本次未启动: " + terr.Error())
	}
	switch {
	case oc.opts.SkipDaemon:
		oc.notify("--skip-daemon：embedded daemon 未启动")
	case token == "" && terr == nil:
		oc.notify("未配置 agent token，embedded daemon 未启动。启动方式：" +
			"export SUPERADE_AGENT_TOKEN=... 或写入 " + oc.opts.AgentTokenFile + "（0600）。" +
			"token 经 superade 登录后由服务端签发（POST /api/v1/agents/{id}/tokens），见 README 桌面小节。")
	case token != "":
		if oc.opts.DaemonBin == "" {
			return fail(&GuideError{
				Code:    "missing_daemon_bin",
				Message: "已配置 agent token 但未找到 daemon 可执行文件",
				Recover: "make build 产出 bin/daemon；或 --daemon-bin / SUPERADE_DESKTOP_DAEMON_BIN 显式指定",
			})
		}
		daemonOverrides := map[string]string{"SUPERADE_AGENT_TOKEN": token}
		if ws := oc.deps.Env.Get("SUPERADE_WORKSPACE_ID"); ws != "" {
			daemonOverrides["SUPERADE_WORKSPACE_ID"] = ws
		}
		daemonEnv := MergeEnv(oc.deps.BaseEnv(), daemonOverrides)
		daemonSpec := ProcSpec{
			Name:    "daemon",
			Bin:     oc.opts.DaemonBin,
			Args:    []string{"-server", oc.opts.DaemonWSURL},
			LogPath: filepath.Join(oc.opts.LogsDir, "daemon.log"),
			Env:     daemonEnv,
		}
		oc.daemon = oc.deps.StartProc(daemonSpec, oc.deps.Policy)
		if err := oc.daemon.Start(ctx); err != nil {
			return fail(fmt.Errorf("daemon 子进程启动失败: %w", err))
		}
		oc.notify("embedded daemon 已启动（WS → " + oc.opts.DaemonWSURL + "）")
	}

	// --- 状态文件（供 doctor 与残留回收；pid 尽力记录）
	st := RuntimeState{
		DesktopPID: os.Getpid(),
		BaseURL:    oc.opts.BaseURL,
		UIURL:      oc.opts.UIURL,
		StartedAt:  oc.deps.Now(),
	}
	if ps := oc.server.State(); ps.PID > 0 {
		st.ServerPID = ps.PID
		st.ServerPGID = oc.deps.GroupOf(ps.PID)
	}
	if oc.daemon != nil {
		if ds := oc.daemon.State(); ds.PID > 0 {
			st.DaemonPID = ds.PID
			st.DaemonPGID = oc.deps.GroupOf(ds.PID)
		}
	}
	if err := WriteRuntimeState(oc.opts.StatePath, st); err != nil {
		return fail(fmt.Errorf("写运行状态失败: %w", err))
	}
	return nil
}

// Decide 输出当前前端承载决策（webview 或浏览器降级）。编排已启动但
// 两条 UI 路都不通时，调用方必须把错误与手动指引呈现给用户。
func (oc *Orchestrator) Decide() (Decision, error) {
	wv := DetectWebview(oc.deps.Shell)
	br := DetectBrowser(oc.deps.GOOS, oc.deps.Env, oc.deps.LookPath)
	return DecideFrontend(oc.opts.Frontend, wv, br)
}

// Shell 暴露给 cmd 层做 Show/Run。
func (oc *Orchestrator) Shell() Shell { return oc.deps.Shell }

// UIURL 返回承载地址。
func (oc *Orchestrator) UIURL() string { return oc.opts.UIURL }

// States 返回被监管进程的当前状态（status 输出用）。
func (oc *Orchestrator) States() []ProcState {
	out := []ProcState{}
	if oc.server != nil {
		out = append(out, oc.server.State())
	}
	if oc.daemon != nil {
		out = append(out, oc.daemon.State())
	}
	return out
}

// Stop 逆序优雅停止：daemon → server → 状态清理 → 释放锁。幂等。
func (oc *Orchestrator) Stop(ctx context.Context) error {
	if oc.stopped {
		return nil
	}
	oc.stopped = true
	return oc.cleanup(ctx)
}

func (oc *Orchestrator) cleanup(ctx context.Context) error {
	var errs []error
	if oc.daemon != nil {
		if err := oc.daemon.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("停止 daemon: %w", err))
		}
	}
	if oc.server != nil {
		if err := oc.server.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("停止 server: %w", err))
		}
	}
	if err := ClearRuntimeState(oc.opts.StatePath); err != nil {
		errs = append(errs, fmt.Errorf("清理运行状态: %w", err))
	}
	if oc.lock != nil {
		if err := oc.lock.Release(); err != nil {
			errs = append(errs, fmt.Errorf("释放单实例锁: %w", err))
		}
		oc.lock = nil
	}
	return errors.Join(errs...)
}

// waitHealthy 在 HealthTimeout 内轮询 server /healthz。监管器进入非运行
// 态（进程连挂）时提前退出，把日志位置指给人。
func (oc *Orchestrator) waitHealthy(ctx context.Context) error {
	deadline := oc.deps.Now().Add(oc.deps.HealthTimeout)
	var last string
	for {
		status, err := oc.deps.Probe(ctx, oc.opts.BaseURL+"/healthz")
		if err == nil && status < 500 {
			return nil
		}
		if err != nil {
			last = err.Error()
		} else {
			last = fmt.Sprintf("healthz HTTP %d（数据库多半未就绪）", status)
		}
		if st := oc.server.State(); st.Phase == PhaseFailed || st.Phase == PhaseStopped {
			return fmt.Errorf("server 进程已退出（%s: %s），日志: %s",
				st.Phase, st.LastExit, filepath.Join(oc.opts.LogsDir, "server.log"))
		}
		if oc.deps.Now().After(deadline) {
			return fmt.Errorf("server 健康探测 %s 内未通过（最后: %s），日志: %s",
				oc.deps.HealthTimeout, last, filepath.Join(oc.opts.LogsDir, "server.log"))
		}
		if err := oc.deps.Sleep(ctx, oc.deps.HealthEvery); err != nil {
			return errors.New("等待 server 健康时被中断: " + err.Error())
		}
	}
}

// reapStale 回收上次运行残留的子进程组（见 README「强杀后重开」）。
// 只处理本数据目录状态文件记录的进程组；判活与信号都走注入点。
func (oc *Orchestrator) reapStale(ctx context.Context) {
	st, err := ReadRuntimeState(oc.opts.StatePath)
	if err != nil {
		if !isNotExist(err) {
			oc.notify("运行状态文件不可读，跳过残留回收: " + err.Error())
		}
		return
	}
	for _, pgid := range []int{st.ServerPGID, st.DaemonPGID} {
		if pgid <= 0 || !oc.deps.Alive(pgid) {
			continue
		}
		oc.notify(fmt.Sprintf("发现上次桌面残留的进程组 pgid=%d（强杀未清），发送优雅终止", pgid))
		if err := oc.deps.KillGroup(pgid); err != nil {
			oc.notify(fmt.Sprintf("终止残留进程组 %d 失败: %v（如端口被占请手动清理）", pgid, err))
			continue
		}
		deadline := oc.deps.Now().Add(oc.deps.ReapTimeout)
		for oc.deps.Alive(pgid) && oc.deps.Now().Before(deadline) {
			if err := oc.deps.Sleep(ctx, 200*time.Millisecond); err != nil {
				return
			}
		}
		if oc.deps.Alive(pgid) {
			oc.notify(fmt.Sprintf("残留进程组 %d 未在 %s 内退出，可能继续占用端口——请人工处理后重试", pgid, oc.deps.ReapTimeout))
		}
	}
}

func (oc *Orchestrator) notify(msg string) {
	fmt.Fprintf(oc.deps.Out, "superade-desktop: %s\n", msg)
}

func currentGOOS() string { return runtime.GOOS }

func defaultLookPath(name string) (string, error) { return exec.LookPath(name) }

func isNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }
