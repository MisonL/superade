//go:build unix

package desktop

import (
	"os"
	"syscall"
)

// childSysProcAttr 让 server/daemon 子进程自成进程组：崩溃重开后的残留回收
// 按组发送信号，不误伤其他进程，也让「强杀桌面 → 孤儿子进程」有确定的收尸路径。
func childSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// terminateProcess 优雅停止：SIGTERM（server 收到后走 shutdown 流程）。
func terminateProcess(p *os.Process) error { return p.Signal(syscall.SIGTERM) }

// terminateProcessGroup 向整个子进程组发 SIGTERM。
func terminateProcessGroup(pgid int) error { return syscall.Kill(-pgid, syscall.SIGTERM) }

// processAlive 用 signal 0 探测（同 uid 存在即成功；EPERM 也视为存在）。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || err == syscall.EPERM
}

// processGroupOf 返回子进程所在进程组 id（childSysProcAttr 下等于其 pid）。
func processGroupOf(pid int) int {
	if pid <= 0 {
		return 0
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return 0
	}
	return pgid
}
