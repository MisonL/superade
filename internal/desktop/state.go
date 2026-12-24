package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// RuntimeState 是运行期落在数据目录的状态快照：doctor 与「强杀后重开」
// 的残留回收都读它。事实判定仍以健康探测为准，这里只是线索。
type RuntimeState struct {
	DesktopPID int       `json:"desktop_pid"`
	ServerPID  int       `json:"server_pid,omitempty"`
	ServerPGID int       `json:"server_pgid,omitempty"`
	DaemonPID  int       `json:"daemon_pid,omitempty"`
	DaemonPGID int       `json:"daemon_pgid,omitempty"`
	BaseURL    string    `json:"base_url"`
	UIURL      string    `json:"ui_url"`
	Frontend   string    `json:"frontend,omitempty"`
	StartedAt  time.Time `json:"started_at"`
}

// WriteRuntimeState 原子写 0600 状态文件。
func WriteRuntimeState(path string, st RuntimeState) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("写运行状态失败 %s: %w", path, err)
	}
	return nil
}

// ReadRuntimeState 读状态文件；不存在返回 (zero, fs.ErrNotExist)。
func ReadRuntimeState(path string) (RuntimeState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return RuntimeState{}, err
	}
	var st RuntimeState
	if err := json.Unmarshal(raw, &st); err != nil {
		return RuntimeState{}, fmt.Errorf("运行状态文件损坏 %s: %w", path, err)
	}
	return st, nil
}

// ClearRuntimeState 删除状态文件（幂等）。
func ClearRuntimeState(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
