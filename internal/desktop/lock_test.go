package desktop

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestInstanceLockMutualExclusion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop.lock")

	first, err := AcquireInstanceLock(path)
	if err != nil {
		t.Fatalf("首次获取锁: %v", err)
	}
	// 锁文件记录持有者 pid（doctor 与人工排查用）。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读锁文件: %v", err)
	}
	if !strings.Contains(string(raw), strconv.Itoa(os.Getpid())) {
		t.Errorf("锁文件应含当前 pid，得到 %q", string(raw))
	}

	second, err := AcquireInstanceLock(path)
	if !errors.Is(err, ErrInstanceRunning) {
		t.Fatalf("期望互斥 ErrInstanceRunning，得到 err=%v lockHeld=%v", err, second != nil)
	}

	if err := first.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	third, err := AcquireInstanceLock(path)
	if err != nil {
		t.Fatalf("释放后重取应成功: %v", err)
	}
	_ = third.Release()
}

// TestInstanceLockProcessDeathReleases 钉住「强杀后重开恢复」的地基：
// 持锁进程被强杀（等同桌面被 kill -9）后，内核必须自动释放锁。
func TestInstanceLockProcessDeathReleases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "desktop.lock")
	helper := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.timeout=2m")
	helper.Env = append(os.Environ(),
		"SUPERADE_DESKTOP_TEST_HELPER=1",
		"SUPERADE_DESKTOP_HELPER_MODE=holdlock",
		"SUPERADE_DESKTOP_HELPER_LOCKFILE="+path)
	if err := helper.Start(); err != nil {
		t.Fatalf("启动持锁 helper: %v", err)
	}
	t.Cleanup(func() {
		if helper.Process != nil {
			_ = helper.Process.Kill()
		}
	})

	deadline := time.Now().Add(20 * time.Second)
	held := false
	for time.Now().Before(deadline) {
		// 拿不到锁 = helper 正在持有。
		if err := probeLockBusy(path); err != nil {
			held = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !held {
		t.Fatal("helper 未在期限内持有锁")
	}

	if err := helper.Process.Kill(); err != nil {
		t.Fatalf("强杀 helper: %v", err)
	}
	_ = helper.Wait()

	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		lk, err := AcquireInstanceLock(path)
		if err == nil {
			_ = lk.Release()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("持锁进程死亡后锁应随进程消亡自动释放")
}

// probeLockBusy 尝试获取再释放；成功说明当前无人持锁。
func probeLockBusy(path string) error {
	lk, err := AcquireInstanceLock(path)
	if err != nil {
		return err
	}
	_ = lk.Release()
	return nil
}
