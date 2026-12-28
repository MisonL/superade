//go:build unix

package harness

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 本文件钉 MISON-41 的收进程契约：取消/打断必须按 SIGINT→SIGTERM→SIGKILL 分级把
// 整个进程组收掉，并如实回报"用哪一级收的、收干净没有"。
//
// 存活判据按有界轮询取，不用单点取样（SIGKILL 之后到被 Wait 回收之间是僵尸期，
// kill(pid,0) 仍会成功）：断言"没了"要 waitGone，断言"还在"要在窗口内每轮都在。

func startGroup(t *testing.T, script string) (*exec.Cmd, chan struct{}, string) {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pids")
	full := strings.ReplaceAll(script, "__PIDFILE__", pidFile)
	cmd := exec.Command("/bin/sh", "-c", full)
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	})
	return cmd, done, pidFile
}

// pidsFrom 读测试脚本写下的 pid（第一行 = 组长，第二行 = 同组孙进程）。
func pidsFrom(t *testing.T, pidFile string, timeout time.Duration) []int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil {
			var out []int
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				pid, err := strconv.Atoi(line)
				if err != nil {
					t.Fatalf("解析 pid %q: %v", line, err)
				}
				out = append(out, pid)
			}
			if len(out) >= 2 {
				return out
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等不到 pid 文件内容（%s）", pidFile)
	return nil
}

func waitGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Kill(pid, 0)
		if err != nil && errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d 在 %s 内没有消失（漏杀）", pid, timeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestReapEscalatesPastIgnoredSigint(t *testing.T) {
	// 脚本忽略 SIGINT（trap 在起子进程之前设，子进程继承 SIG_IGN；还拉起一个同组
	// 子进程）：必须升级到 SIGTERM 才收得住。
	cmd, done, pidFile := startGroup(t, `
trap '' INT
echo $$ > __PIDFILE__
sleep 60 &
echo $! >> __PIDFILE__
wait
`)
	pids := pidsFrom(t, pidFile, 3*time.Second)
	res := reapGroup(cmd, done, 200*time.Millisecond)
	if res.Escalation != EscalationSigterm {
		t.Fatalf("忽略 SIGINT 时应升级到 SIGTERM，实际 escalation=%s", res.Escalation)
	}
	if !res.TreeGone || res.ResidualPIDs != 0 {
		t.Fatalf("进程组应确认收干净: %+v", res)
	}
	for _, pid := range pids {
		waitGone(t, pid, 3*time.Second)
	}
}

func TestReapEscalatesWhenLeaderExitsButChildIgnoresSigint(t *testing.T) {
	// 组长按 SIGINT 退出了，但它用 & 拉起的子进程明确忽略 SIGINT（非交互 shell 的
	// 异步命令本来就继承 SIGINT=ignore，这里显式写出来让行为与 /bin/sh 实现无关）：
	// 进程组没空就不能报"sigint 收住了"，要升级到 SIGTERM 把子进程带走。
	// 子进程装好 trap 写 ready 文件后组长才写 pid 文件：否则信号可能在 trap 生效前
	// 送达，子进程按默认动作直接死掉，用例会偶发地判成 sigint（CI 实测）。
	cmd, done, pidFile := startGroup(t, `
( trap '' INT; : > __PIDFILE__.ready; exec sleep 60 ) &
child=$!
while [ ! -f __PIDFILE__.ready ]; do sleep 0.01; done
echo $$ > __PIDFILE__
echo $child >> __PIDFILE__
wait
`)
	pids := pidsFrom(t, pidFile, 3*time.Second)
	res := reapGroup(cmd, done, 300*time.Millisecond)
	if res.Escalation != EscalationSigterm {
		t.Fatalf("组长退出但组内仍有忽略 SIGINT 的子进程时应升级到 SIGTERM，实际 %s", res.Escalation)
	}
	if !res.TreeGone || res.ResidualPIDs != 0 {
		t.Fatalf("升级后应确认整组收干净: %+v", res)
	}
	for _, pid := range pids {
		waitGone(t, pid, 3*time.Second)
	}
}

func TestReapEscalatesToSigkill(t *testing.T) {
	// SIGINT 与 SIGTERM 都被忽略：必须走到 SIGKILL。
	cmd, done, pidFile := startGroup(t, `
trap '' INT TERM
echo $$ > __PIDFILE__
sleep 60 &
echo $! >> __PIDFILE__
wait
`)
	pids := pidsFrom(t, pidFile, 3*time.Second)
	res := reapGroup(cmd, done, 200*time.Millisecond)
	if res.Escalation != EscalationSigkill {
		t.Fatalf("应升级到 SIGKILL，实际 escalation=%s", res.Escalation)
	}
	if !res.TreeGone {
		t.Fatalf("SIGKILL 后进程组应为空: %+v", res)
	}
	for _, pid := range pids {
		waitGone(t, pid, 3*time.Second)
	}
}

func TestReapSigintEnoughAndAlreadyGone(t *testing.T) {
	// 收到 SIGINT 自己把子进程带走再退出：SIGINT 一级就收住。
	// 不写裸 `sleep 60 & wait`：非交互 shell 的后台命令按 POSIX 继承 SIGINT=ignore，
	// 组长退了子进程还在，是否升级取决于 /bin/sh 的实现（dash 与 bash 行为不同）。
	// 等 pid 文件写出来（trap 已装、child 已赋值）再发信号：否则信号可能抢在 trap
	// 生效前送达，组长按默认动作退出，子进程留下来，用例偶发判成 sigterm（CI 实测）。
	cmd, done, pidFile := startGroup(t, `
child=""
trap 'kill $child 2>/dev/null; exit 0' INT
sleep 60 &
child=$!
echo $$ > __PIDFILE__
echo $child >> __PIDFILE__
wait
`)
	pids := pidsFrom(t, pidFile, 3*time.Second)
	res := reapGroup(cmd, done, 500*time.Millisecond)
	if res.Escalation != EscalationSigint {
		t.Fatalf("默认应按 SIGINT 收住，实际 %s", res.Escalation)
	}
	if !res.TreeGone {
		t.Fatalf("应为已收干净: %+v", res)
	}
	for _, pid := range pids {
		waitGone(t, pid, 3*time.Second)
	}
	// 进程已经自己退出：报 already_gone，不谎报信号链。
	cmd2, done2, _ := startGroup(t, `exit 0`)
	<-done2
	res2 := reapGroup(cmd2, done2, 100*time.Millisecond)
	if res2.Escalation != EscalationAlreadyGone || !res2.TreeGone {
		t.Fatalf("已退出应报 already_gone: %+v", res2)
	}
	// 没起过进程（cmd.Process 为 nil）：no_process。
	res3 := reapGroup(&exec.Cmd{}, closedChan(), 50*time.Millisecond)
	if res3.Escalation != EscalationNoProcess || !res3.TreeGone {
		t.Fatalf("无进程应报 no_process: %+v", res3)
	}
}

func closedChan() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// TestSessionReapEndToEnd 用假 CLI 走适配器：Reap 要能把 harness 连它自己拉起的
// 子进程一起收掉，并回报结果；同时 execute 以 cancelled 口径结束，不是"假装成功"。
func TestSessionReapEndToEnd(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pids")
	bin := filepath.Join(dir, "fake-claude")
	script := `#!/bin/sh
case "$1" in
  --version) echo 0.0.0-fake; exit 0 ;;
esac
trap '' INT
echo $$ > "` + pidFile + `"
sleep 60 &
echo $! >> "` + pidFile + `"
echo '{"type":"system","subtype":"init","session_id":"s-reap","model":"fake"}'
while :; do sleep 0.05; done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a := ClaudeCodeAdapter{ExecPath: bin}
	sess, err := a.NewSession(context.Background())
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, ok := sess.(Reaper); !ok {
		t.Fatal("claude-code 会话应实现 Reaper")
	}
	type out struct {
		res RunResult
		err error
	}
	ch := make(chan out, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var events int
	go func() {
		res, rerr := sess.Run(ctx, LaunchSpec{
			WorktreePath: dir, Prompt: "x",
			IdleTimeout: 30 * time.Second, WallTimeout: 30 * time.Second,
			OnEvent: func(StreamEvent) { events++ },
		})
		ch <- out{res: res, err: rerr}
	}()
	pids := pidsFrom(t, pidFile, 5*time.Second)
	res := sess.(Reaper).Reap(context.Background(), ReapRequest{Grace: 200 * time.Millisecond, StopKind: "cancelled"})
	if res.Escalation != EscalationSigterm || !res.TreeGone {
		t.Fatalf("Reap 结果不符: %+v", res)
	}
	for _, pid := range pids {
		waitGone(t, pid, 3*time.Second)
	}
	select {
	case o := <-ch:
		var f *Failure
		if o.err == nil || !errors.As(o.err, &f) {
			t.Fatalf("被取消的 run 应回报失败事实: err=%v", o.err)
		}
		if f.Reason != "cancelled" {
			t.Fatalf("stop 标记应是 cancelled，实际 %s", f.Reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Reap 之后 sess.Run 没有收口")
	}
	// 已收口后再 Reap：会话里没有当前进程，报 no_process（不是假的 sigkill）。
	again := sess.(Reaper).Reap(context.Background(), ReapRequest{Grace: 50 * time.Millisecond})
	if again.Escalation != EscalationNoProcess {
		t.Fatalf("重复 Reap 应报 no_process: %+v", again)
	}
}
