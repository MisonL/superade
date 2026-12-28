//go:build unix

package harness

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// setProcessGroup 让 harness 子进程自成进程组：Interrupt/Stop 能连同它拉起的
// 工具子进程一起收掉，不留孤儿（ADR-008 §4 执行隔离）。
func setProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func groupOf(cmd *exec.Cmd) int {
	if cmd.Process == nil {
		return 0
	}
	pid := cmd.Process.Pid
	// Setpgid 后进程组长 pid == pgid；-pid 负号是 kill 的进程组寻址。
	return -pid
}

func interruptGroup(cmd *exec.Cmd) error {
	pg := groupOf(cmd)
	if pg == 0 {
		return nil
	}
	return syscall.Kill(pg, syscall.SIGINT)
}

func terminateGroup(cmd *exec.Cmd, grace time.Duration) {
	pg := groupOf(cmd)
	if pg == 0 {
		return
	}
	_ = syscall.Kill(pg, syscall.SIGTERM)
	go func() {
		time.Sleep(grace)
		_ = syscall.Kill(pg, syscall.SIGKILL)
	}()
}

// reapGroup 按 SIGINT → SIGTERM → SIGKILL 分级收掉整个进程组，并回报最后生效的信号
// 与是否收干净（MISON-41 取消/打断的落终态依据）。
//
// 两个判据都用有界轮询，不用单点取样：
//   - 子进程退出用 done（execute 在 cmd.Wait() 之后关闭）：只看 kill(-pgid,0)
//     会把"已死但还没被 Wait 回收的僵尸"读成存活（假红），也可能在僵尸恰好被收的
//     那一瞬读成已清（假绿）。
//   - 进程组清空用 kill(-pgid,0)==ESRCH 轮询：组长退出后进程组只要还有成员就仍可
//     寻址，所以这一步专门用来抓 harness 拉起的孙进程。
//
// 每一级信号要"组长已退出 + 组已清空"同时成立才算收住；组长退了但组里还有成员
// （典型：后台子进程忽略 SIGINT）要升级到下一级信号，而不是带着残留收手。
func reapGroup(cmd *exec.Cmd, done <-chan struct{}, grace time.Duration) ReapResult {
	if grace <= 0 {
		grace = defaultKillGrace
	}
	pg := groupOf(cmd)
	if pg == 0 {
		return ReapResult{Escalation: EscalationNoProcess, TreeGone: true}
	}
	steps := []struct {
		sig  syscall.Signal
		name string
	}{
		{syscall.SIGINT, EscalationSigint},
		{syscall.SIGTERM, EscalationSigterm},
		{syscall.SIGKILL, EscalationSigkill},
	}
	if exited(done) {
		gone, residual := waitGroupGone(pg, grace)
		return ReapResult{Escalation: EscalationAlreadyGone, TreeGone: gone, ResidualPIDs: residual}
	}
	for _, st := range steps {
		err := syscall.Kill(pg, st.sig)
		if errors.Is(err, syscall.ESRCH) {
			// 进程组已经没有人了（连僵尸都被收走）：这一级信号不必等。
			return ReapResult{Escalation: st.name, TreeGone: true}
		}
		if err != nil {
			continue // EPERM 一类的发送失败：不谎报，直接升级下一级信号
		}
		if !waitDone(done, grace) {
			continue // 子进程没退，升级下一个信号
		}
		// 组长退出了不等于组空了：非交互 shell 用 & 拉起的后台子进程按 POSIX 继承
		// SIGINT=ignore，组长按 SIGINT 退出后它们还活着（CI 的 dash 上实测）。这一级
		// 要"组长已退出 + 进程组清空"同时成立才算收住；组没空就升级下一级信号，
		// 不能报一个 sigint + 残留就收手、把还活着的子进程留在机器上。
		if gone, _ := waitGroupGone(pg, grace); gone {
			return ReapResult{Escalation: st.name, TreeGone: true}
		}
	}
	// 三级信号都没能收掉（不可中断等待、或子进程已成僵尸等着被 Wait）：
	// 如实报残留，绝不回 TreeGone=true。
	gone, residual := groupGone(pg)
	if !exited(done) {
		gone = false
		if residual == 0 {
			residual = 1
		}
	}
	return ReapResult{Escalation: EscalationSigkill, TreeGone: gone, ResidualPIDs: residual}
}

func exited(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func waitDone(done <-chan struct{}, grace time.Duration) bool {
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// groupGone 单次探测进程组是否已空。ESRCH = 组内没有成员（或组号已被复用后无权限，
// 那也当不可寻址处理）。
func groupGone(pg int) (bool, int) {
	err := syscall.Kill(pg, syscall.Signal(0))
	if err == nil {
		return false, 1
	}
	if errors.Is(err, syscall.ESRCH) {
		return true, 0
	}
	return true, 0
}

// waitGroupGone 在 grace 窗口内轮询进程组清空；到期仍有余进程就按残留下界 1 报
// （没有进程组成员枚举接口时报不了准确个数，下界比假装 0 诚实）。
func waitGroupGone(pg int, grace time.Duration) (bool, int) {
	deadline := time.Now().Add(grace)
	for {
		if gone, _ := groupGone(pg); gone {
			return true, 0
		}
		if time.Now().After(deadline) {
			return false, 1
		}
		time.Sleep(10 * time.Millisecond)
	}
}
