//go:build windows

package desktop

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// tryLockFile 用 LockFileEx 做非阻塞独占文件锁；句柄关闭或进程消亡时
// 内核自动释放，强杀桌面后锁不残留。
func tryLockFile(f *os.File) error {
	var ov windows.Overlapped
	err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 0, 0, &ov)
	if err != nil {
		if err == windows.ERROR_LOCK_VIOLATION || err == windows.ERROR_IO_PENDING {
			return ErrInstanceRunning
		}
		return fmt.Errorf("单实例锁获取失败: %w", err)
	}
	return nil
}

func unlockFile(f *os.File) error {
	var ov windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 0, 0, &ov)
}
