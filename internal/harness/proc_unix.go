//go:build unix

package harness

import (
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
