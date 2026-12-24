package desktop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// ErrInstanceRunning 表示单实例锁已被另一桌面实例持有。
var ErrInstanceRunning = errors.New("已有 SuperADE 桌面实例在运行（单实例锁被占用）")

// InstanceLock 是跨平台单实例锁：POSIX 用 flock、Windows 用 LockFileEx，
// 均由内核随进程消亡自动释放——桌面被强杀后锁不会残留，重开即可恢复。
type InstanceLock struct {
	f *os.File
}

// AcquireInstanceLock 非阻塞获取 path 上的单实例锁；父目录自动创建（0700）。
func AcquireInstanceLock(path string) (*InstanceLock, error) {
	if path == "" {
		return nil, errors.New("desktop: 锁路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开单实例锁文件失败 %s: %w", path, err)
	}
	if err := tryLockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	// 写入当前持有者 pid，方便人与 doctor 排查；失败不影响锁本身。
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	return &InstanceLock{f: f}, nil
}

// Release 释放锁并关闭文件。
func (l *InstanceLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := unlockFile(l.f)
	cerr := l.f.Close()
	l.f = nil
	if err != nil {
		return err
	}
	return cerr
}
