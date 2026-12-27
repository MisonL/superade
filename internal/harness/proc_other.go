//go:build !unix

package harness

import (
	"os/exec"
	"time"
)

// 非 Unix 平台的最小实现：没有进程组语义，直接终止子进程。
// 已知边界（ADR-020）：Windows 只确认直接子进程退出，孙进程残留需要 Job Object，
// 登记为后续项；escalation 用 kill 标签明示"不是按组收的"。

func setProcessGroup(*exec.Cmd) {}

func interruptGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func terminateGroup(cmd *exec.Cmd, _ time.Duration) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// reapGroup 在非 Unix 上只能终止直接子进程并等它被 Wait 回收。
func reapGroup(cmd *exec.Cmd, done <-chan struct{}, grace time.Duration) ReapResult {
	if cmd.Process == nil {
		return ReapResult{Escalation: EscalationNoProcess, TreeGone: true}
	}
	if grace <= 0 {
		grace = 2 * time.Second
	}
	select {
	case <-done:
		return ReapResult{Escalation: EscalationAlreadyGone, TreeGone: true}
	default:
	}
	_ = cmd.Process.Kill()
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-done:
		return ReapResult{Escalation: EscalationKillNoGroup, TreeGone: true}
	case <-t.C:
		return ReapResult{Escalation: EscalationKillNoGroup, TreeGone: false, ResidualPIDs: 1}
	}
}
