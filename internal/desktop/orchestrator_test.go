package desktop

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProc 记录编排器对监管面的调用。
type fakeProc struct {
	mu      sync.Mutex
	spec    ProcSpec
	policy  Policy
	started int
	stopped int
	state   ProcState
	startEr error
}

func (f *fakeProc) Start(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started++
	if f.startEr != nil {
		return f.startEr
	}
	f.state.Phase = PhaseRunning
	return nil
}

func (f *fakeProc) Stop(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped++
	f.state.Phase = PhaseStopped
	return nil
}

func (f *fakeProc) State() ProcState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

type procRecorder struct {
	mu     sync.Mutex
	procs  []*fakeProc
	byName map[string]*fakeProc
}

func newRecorder() *procRecorder {
	return &procRecorder{byName: map[string]*fakeProc{}}
}

func (r *procRecorder) startProc(spec ProcSpec, p Policy) ProcStarter {
	f := &fakeProc{spec: spec, policy: p, state: ProcState{Name: spec.Name, Phase: PhaseIdle, PID: 900 + len(r.procs)}}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.procs = append(r.procs, f)
	r.byName[spec.Name] = f
	return f
}

func (r *procRecorder) get(name string) *fakeProc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byName[name]
}

// okDeps 是一个全依赖可用的最小注入组合。
func okDeps(t *testing.T, rec *procRecorder) Deps {
	t.Helper()
	return Deps{
		Env:       mapEnv{},
		BaseEnv:   func() []string { return []string{"PATH=/bin"} },
		Shell:     &fakeShell{avail: false, reason: "测试桩"},
		Probe:     func(context.Context, string) (int, error) { return 200, nil },
		StartProc: rec.startProc,
		Sleep:     func(context.Context, time.Duration) error { return nil },
		Alive:     func(int) bool { return false },
		KillGroup: func(int) error { return nil },
		GroupOf:   func(pid int) int { return pid },
		Now:       func() time.Time { return time.Now() },
		GOOS:      "linux",
		LookPath:  func(string) (string, error) { return "", os.ErrNotExist },
		Out:       &bytes.Buffer{},
	}
}

func baseRunOptions(t *testing.T) Options {
	t.Helper()
	dir := t.TempDir()
	return Options{
		DataDir:        dir,
		LogsDir:        filepath.Join(dir, "logs"),
		LockPath:       filepath.Join(dir, "desktop.lock"),
		StatePath:      filepath.Join(dir, "runtime.json"),
		AgentTokenFile: filepath.Join(dir, "agent-token"),
		KeyFile:        filepath.Join(dir, "keys.json"),
		ServerBin:      "/opt/bin/server",
		DaemonBin:      "/opt/bin/daemon",
		HTTPAddr:       DefaultHTTPAddr,
		BaseURL:        "http://127.0.0.1:8080",
		DaemonWSURL:    "ws://127.0.0.1:8080/api/v1/daemon/ws",
		UIURL:          DefaultUIURL,
		DatabaseURL:    "postgres://postgres@localhost:5432/superade?sslmode=disable",
		Frontend:       FrontendAuto,
	}
}

func TestOrchestratorStartStopHappyPath(t *testing.T) {
	rec := newRecorder()
	o := baseRunOptions(t)
	d := okDeps(t, rec)
	oc := NewOrchestrator(o, d)
	ctx := context.Background()

	if err := oc.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	sp := rec.get("server")
	if sp == nil || sp.started != 1 {
		t.Fatalf("server 应被启动: %+v", sp)
	}
	if got := sp.spec.Env; !strings.Contains(strings.Join(got, ";"), "SUPERADE_DATABASE_URL=") ||
		!strings.Contains(strings.Join(got, ";"), "SUPERADE_HTTP_ADDR=127.0.0.1:8080") ||
		!strings.Contains(strings.Join(got, ";"), "SUPERADE_KEY_FILE="+o.KeyFile) {
		t.Errorf("server 子进程环境不完整: %v", got)
	}
	// 无 token：daemon 不启动，且必须给出明确指引。
	if rec.get("daemon") != nil {
		t.Error("无 agent token 不应启动 daemon")
	}
	// 首启密钥自动落数据目录（0600）。
	fi, err := os.Stat(o.KeyFile)
	if err != nil {
		t.Fatalf("密钥文件: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("密钥权限 %o", fi.Mode().Perm())
	}
	// 状态文件写了 pid。
	st, err := ReadRuntimeState(o.StatePath)
	if err != nil {
		t.Fatalf("状态文件: %v", err)
	}
	if st.ServerPID == 0 || st.ServerPGID == 0 || st.DesktopPID != os.Getpid() {
		t.Errorf("状态文件内容异常: %+v", st)
	}

	if err := oc.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if sp.stopped != 1 {
		t.Errorf("server 应被停止，stopped=%d", sp.stopped)
	}
	if _, err := ReadRuntimeState(o.StatePath); !os.IsNotExist(err) {
		t.Errorf("Stop 后状态文件应清理: %v", err)
	}
	// 锁已释放。
	lk, err := AcquireInstanceLock(o.LockPath)
	if err != nil {
		t.Fatalf("Stop 后应可重取锁: %v", err)
	}
	_ = lk.Release()
}

func TestOrchestratorDaemonWithToken(t *testing.T) {
	rec := newRecorder()
	o := baseRunOptions(t)
	d := okDeps(t, rec)
	d.Env = mapEnv{"SUPERADE_AGENT_TOKEN": "tok-pass-test", "SUPERADE_WORKSPACE_ID": "ws-1"}
	oc := NewOrchestrator(o, d)
	if err := oc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer oc.Stop(context.Background())

	dp := rec.get("daemon")
	if dp == nil || dp.started != 1 {
		t.Fatalf("配了 token 应启动 daemon: %+v", dp)
	}
	if len(dp.spec.Args) != 2 || dp.spec.Args[0] != "-server" || dp.spec.Args[1] != o.DaemonWSURL {
		t.Errorf("daemon -server 参数: %v", dp.spec.Args)
	}
	envJoined := strings.Join(dp.spec.Env, ";")
	if !strings.Contains(envJoined, "SUPERADE_AGENT_TOKEN=tok-pass-test") {
		t.Errorf("token 应经环境变量注入 daemon 子进程")
	}
	if !strings.Contains(envJoined, "SUPERADE_WORKSPACE_ID=ws-1") {
		t.Errorf("workspace 应透传: %v", dp.spec.Env)
	}
}

func TestOrchestratorSingleInstance(t *testing.T) {
	rec := newRecorder()
	o := baseRunOptions(t)
	first := NewOrchestrator(o, okDeps(t, rec))
	if err := first.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer first.Stop(context.Background())

	rec2 := newRecorder()
	second := NewOrchestrator(o, okDeps(t, rec2))
	err := second.Start(context.Background())
	if !errors.Is(err, ErrInstanceRunning) {
		t.Fatalf("第二个实例应因单实例锁被拒，得到 %v", err)
	}
	if len(rec2.procs) != 0 {
		t.Error("被拒实例不应拉起任何子进程")
	}
}

func TestOrchestratorPreflightErrors(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*Options)
		wantCode string
	}{
		{"缺 server 二进制", func(o *Options) { o.ServerBin = "" }, "missing_server_bin"},
		{"缺数据库配置", func(o *Options) { o.DatabaseURL = "" }, "missing_database"},
		{"有 token 缺 daemon 二进制", func(o *Options) { o.DaemonBin = "" }, "missing_daemon_bin"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := newRecorder()
			o := baseRunOptions(t)
			c.mutate(&o)
			d := okDeps(t, rec)
			if c.wantCode == "missing_daemon_bin" {
				d.Env = mapEnv{"SUPERADE_AGENT_TOKEN": "tok-pass-test"}
			}
			oc := NewOrchestrator(o, d)
			err := oc.Start(context.Background())
			var ge *GuideError
			if !errors.As(err, &ge) || ge.Code != c.wantCode {
				t.Fatalf("期望 GuideError %s，得到 %v", c.wantCode, err)
			}
			if ge.Recover == "" {
				t.Error("预检错误必须带恢复指引")
			}
			// 失败路径不留半启动的进程与锁。
			for _, p := range rec.procs {
				if p.started > 0 && p.stopped == 0 {
					t.Errorf("%s 已启动但未回滚停止", p.spec.Name)
				}
			}
			lk, lerr := AcquireInstanceLock(o.LockPath)
			if lerr != nil {
				t.Errorf("失败后锁应已释放: %v", lerr)
			} else {
				_ = lk.Release()
			}
		})
	}
}

func TestOrchestratorHealthFailAborts(t *testing.T) {
	rec := newRecorder()
	o := baseRunOptions(t)
	d := okDeps(t, rec)
	d.Probe = func(context.Context, string) (int, error) { return 503, nil }
	// 假时钟每次推进 100ms，配合 500ms 超时确保等待有界。
	base := time.Now()
	ticks := 0
	d.Now = func() time.Time { ticks++; return base.Add(time.Duration(ticks) * 100 * time.Millisecond) }
	d.HealthTimeout = 500 * time.Millisecond
	d.HealthEvery = 10 * time.Millisecond

	oc := NewOrchestrator(o, d)
	err := oc.Start(context.Background())
	if err == nil {
		t.Fatal("健康探测不通过应报错")
	}
	if !strings.Contains(err.Error(), "server.log") {
		t.Errorf("错误应指向日志位置: %v", err)
	}
	sp := rec.get("server")
	if sp == nil || sp.started != 1 || sp.stopped != 1 {
		t.Errorf("server 应被启动并回滚停止: %+v", sp)
	}
	lk, lerr := AcquireInstanceLock(o.LockPath)
	if lerr != nil {
		t.Errorf("中止后锁应释放: %v", lerr)
	} else {
		_ = lk.Release()
	}
}

func TestOrchestratorReapsStaleGroups(t *testing.T) {
	rec := newRecorder()
	o := baseRunOptions(t)
	// 预置上次的状态：server 进程组 4321 还活着。
	if err := WriteRuntimeState(o.StatePath, RuntimeState{
		DesktopPID: 1, ServerPID: 4321, ServerPGID: 4321, StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	d := okDeps(t, rec)
	var killed []int
	d.Alive = func(pid int) bool { return pid == 4321 }
	d.KillGroup = func(pgid int) error { killed = append(killed, pgid); return nil }
	oc := NewOrchestrator(o, d)
	if err := oc.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer oc.Stop(context.Background())
	if len(killed) != 1 || killed[0] != 4321 {
		t.Errorf("应回收残留进程组 4321，实际 %v", killed)
	}
}

func TestOrchestratorDecideExposesFallback(t *testing.T) {
	rec := newRecorder()
	o := baseRunOptions(t)
	d := okDeps(t, rec)
	oc := NewOrchestrator(o, d)
	dec, err := oc.Decide()
	if err != nil {
		// linux 无图形会话 + 无绑定 shell → 两路皆无是合法终态。
		var ge *GuideError
		if !errors.As(err, &ge) || ge.Code != "desktop_no_frontend" {
			t.Fatalf("意外错误: %v", err)
		}
		return
	}
	if dec.Kind != FrontendBrowser {
		t.Errorf("默认应降级浏览器: %+v", dec)
	}
}

func TestOrchestratorDoubleStart(t *testing.T) {
	rec := newRecorder()
	oc := NewOrchestrator(baseRunOptions(t), okDeps(t, rec))
	if err := oc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer oc.Stop(context.Background())
	if err := oc.Start(context.Background()); err == nil {
		t.Fatal("重复 Start 应报错")
	}
}

func TestOrchestratorNoticesGoToOut(t *testing.T) {
	rec := newRecorder()
	o := baseRunOptions(t)
	d := okDeps(t, rec)
	buf := &bytes.Buffer{}
	d.Out = buf
	oc := NewOrchestrator(o, d)
	if err := oc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer oc.Stop(context.Background())
	out := buf.String()
	if !strings.Contains(out, "未配置 agent token") {
		t.Errorf("无 token 的指引应打给调用方: %q", out)
	}
	if !strings.Contains(out, "server 已就绪") {
		t.Errorf("就绪通知缺失: %q", out)
	}
}
