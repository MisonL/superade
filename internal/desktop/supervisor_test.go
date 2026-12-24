//go:build unix

package desktop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestHelperProcess 不是真测试：子进程以 -test.run=^TestHelperProcess$
// 重入本测试二进制，按 SUPERADE_DESKTOP_HELPER_MODE 模拟崩溃/常驻行为
// （Go 标准做法）。父测试通过 helperSpec 拉起它。
func TestHelperProcess(t *testing.T) {
	if os.Getenv("SUPERADE_DESKTOP_TEST_HELPER") != "1" {
		return
	}
	switch os.Getenv("SUPERADE_DESKTOP_HELPER_MODE") {
	case "crash":
		fmt.Fprintln(os.Stderr, "helper crashing on purpose")
		os.Exit(3)
	case "crash-once":
		marker := os.Getenv("SUPERADE_DESKTOP_HELPER_MARKER")
		if marker != "" {
			if _, err := os.Stat(marker); errors.Is(err, fs.ErrNotExist) {
				_ = os.WriteFile(marker, []byte("crashed"), 0o600)
				os.Exit(4)
			}
		}
		waitForTermHelper()
	case "hold":
		waitForTermHelper()
	case "holdlock":
		lk, err := AcquireInstanceLock(os.Getenv("SUPERADE_DESKTOP_HELPER_LOCKFILE"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "holdlock acquire failed:", err)
			os.Exit(5)
		}
		_ = lk
		waitForTermHelper()
	}
	os.Exit(0)
}

func waitForTermHelper() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM, syscall.SIGINT)
	<-c
	os.Exit(0)
}

func helperSpec(t *testing.T, mode string) ProcSpec {
	t.Helper()
	return ProcSpec{
		Name:    "helper-" + mode,
		Bin:     os.Args[0],
		Args:    []string{"-test.run=^TestHelperProcess$", "-test.timeout=2m"},
		Env:     append(os.Environ(), "SUPERADE_DESKTOP_TEST_HELPER=1", "SUPERADE_DESKTOP_HELPER_MODE="+mode),
		LogPath: t.TempDir() + "/helper.log",
	}
}

func fastPolicy(maxRestarts int) Policy {
	return Policy{
		MaxRestarts: maxRestarts,
		Window:      time.Hour,
		BaseBackoff: time.Millisecond,
		StopTimeout: 5 * time.Second,
	}
}

// recordSleep 注入即时返回的等待并记录退避时长。
func recordSleep(dst *[]time.Duration) func(ctx context.Context, d time.Duration) error {
	return func(_ context.Context, d time.Duration) error {
		*dst = append(*dst, d)
		return nil
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

// 崩溃重启有上限：预算耗尽进 failed 终态、不再无限拉起，且日志已归集。
func TestSupervisorCrashRestartCap(t *testing.T) {
	var sleeps []time.Duration
	spec := helperSpec(t, "crash")
	s := NewSupervisor(spec, fastPolicy(3)).WithSleep(recordSleep(&sleeps))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-s.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("监管器未进入终态")
	}
	st := s.State()
	if st.Phase != PhaseFailed {
		t.Fatalf("期望 failed 终态，得到 %s（%s）", st.Phase, st.LastExit)
	}
	if st.Restarts != 3 {
		t.Fatalf("期望重启 3 次后停手，实际 restarts=%d", st.Restarts)
	}
	if !strings.Contains(st.LastExit, "重启预算耗尽") {
		t.Errorf("LastExit 应说明预算耗尽: %q", st.LastExit)
	}
	if len(sleeps) != 3 {
		t.Errorf("期望 3 次退避等待，实际 %d", len(sleeps))
	}
	// 日志归集到数据目录文件。
	raw, err := os.ReadFile(spec.LogPath)
	if err != nil {
		t.Fatalf("读日志: %v", err)
	}
	if !strings.Contains(string(raw), "helper crashing on purpose") {
		t.Errorf("日志文件应含子进程输出: %q", string(raw))
	}
}

// 崩溃一次后重开成功：进入 running 且重启计数正确；Stop 优雅收掉。
func TestSupervisorRestartThenStable(t *testing.T) {
	marker := t.TempDir() + "/marker"
	spec := helperSpec(t, "crash-once")
	spec.Env = append(spec.Env, "SUPERADE_DESKTOP_HELPER_MARKER="+marker)
	var sleeps []time.Duration
	s := NewSupervisor(spec, fastPolicy(3)).WithSleep(recordSleep(&sleeps))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, 20*time.Second, func() bool {
		st := s.State()
		return st.Phase == PhaseRunning && st.Restarts == 1
	}, "崩溃一次后未在期限内重启成功")
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if st := s.State(); st.Phase != PhaseStopped {
		t.Fatalf("期望 stopped，实际 %s", st.Phase)
	}
}

// 优雅停机：SIGTERM 到进程退出、期间不计入重启。
func TestSupervisorGracefulStop(t *testing.T) {
	spec := helperSpec(t, "hold")
	var sleeps []time.Duration
	s := NewSupervisor(spec, fastPolicy(3)).WithSleep(recordSleep(&sleeps))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, 20*time.Second, func() bool {
		st := s.State()
		return st.Phase == PhaseRunning && st.PID > 0
	}, "helper 未进入 running")
	pid := s.State().PID
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if st := s.State(); st.Phase != PhaseStopped || st.Restarts != 0 {
		t.Fatalf("期望 stopped/0 次重启，实际 %+v", st)
	}
	if processAlive(pid) {
		t.Fatal("Stop 之后 helper 进程仍存活")
	}
}

// 父 ctx 取消等同优雅停止（信号处理路径）。
func TestSupervisorCtxCancelStops(t *testing.T) {
	s := NewSupervisor(helperSpec(t, "hold"), fastPolicy(2))
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, 20*time.Second, func() bool { return s.State().Phase == PhaseRunning }, "未 running")
	cancel()
	select {
	case <-s.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("ctx 取消后监管器未收尾")
	}
	if st := s.State(); st.Phase != PhaseStopped {
		t.Fatalf("期望 stopped，实际 %s", st.Phase)
	}
}

func TestCappedBackoff(t *testing.T) {
	base := time.Second
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{1, 1 * time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{10, 30 * time.Second}, // 上限封顶
	}
	for _, c := range cases {
		if got := cappedBackoff(base, c.attempt); got != c.want {
			t.Errorf("cappedBackoff(%v, %d) = %v, want %v", base, c.attempt, got, c.want)
		}
	}
}

func TestMergeEnv(t *testing.T) {
	base := []string{"PATH=/bin", "HOME=/h", "SUPERADE_HTTP_ADDR=:8080"}
	got := MergeEnv(base, map[string]string{"SUPERADE_HTTP_ADDR": "127.0.0.1:8080", "NEW": "x"})
	joined := strings.Join(got, ";")
	if strings.Contains(joined, "SUPERADE_HTTP_ADDR=:8080") {
		t.Fatalf("旧值应被覆盖: %v", got)
	}
	if !strings.Contains(joined, "SUPERADE_HTTP_ADDR=127.0.0.1:8080") || !strings.Contains(joined, "NEW=x") {
		t.Fatalf("覆盖/追加缺失: %v", got)
	}
	if !strings.Contains(joined, "PATH=/bin") {
		t.Fatalf("基础项丢失: %v", got)
	}
}
