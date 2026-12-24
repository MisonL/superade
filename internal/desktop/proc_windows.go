//go:build windows

package desktop

import (
	"os"
	"syscall"
)

// childSysProcAttr Windows 无 POSIX 进程组语义；子进程随桌面记录 pid 回收。
func childSysProcAttr() *syscall.SysProcAttr { return nil }

// terminateProcess Windows 无法跨进程投递 SIGTERM，直接终止子进程
// （无优雅收尾窗口；server 的 shutdown 语义留待平台专用退出协议，PR 已注明）。
func terminateProcess(p *os.Process) error { return p.Kill() }

// terminateProcessGroup 等价于终止记录进程本身。
func terminateProcessGroup(pgid int) error {
	if pgid <= 0 {
		return nil
	}
	p, err := os.FindProcess(pgid)
	if err != nil {
		return nil
	}
	return p.Kill()
}

// processAlive Windows 下 FindProcess 打开进程句柄，句柄打不开即已退出。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	p.Release()
	return true
}

func processGroupOf(pid int) int { return pid }
