//go:build !unix

package harness

import (
	"os/exec"
	"time"
)

// 非 Unix 平台的最小实现：没有进程组语义，直接终止子进程。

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
