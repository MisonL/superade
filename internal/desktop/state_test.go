package desktop

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRuntimeStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.json")
	st := RuntimeState{
		DesktopPID: 100, ServerPID: 101, ServerPGID: 101,
		DaemonPID: 102, BaseURL: "http://127.0.0.1:8080",
		UIURL: "http://127.0.0.1:3000", Frontend: "webview",
		StartedAt: time.Now().UTC().Truncate(time.Second),
	}
	if err := WriteRuntimeState(path, st); err != nil {
		t.Fatalf("Write: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("状态文件不应组/其他可读: %o", perm)
	}
	got, err := ReadRuntimeState(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.ServerPGID != 101 || got.BaseURL != st.BaseURL || !got.StartedAt.Equal(st.StartedAt) {
		t.Errorf("round-trip 不一致: %+v", got)
	}
	if err := ClearRuntimeState(path); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if err := ClearRuntimeState(path); err != nil {
		t.Errorf("Clear 应幂等: %v", err)
	}
	if _, err := ReadRuntimeState(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("删除后应报 ErrNotExist: %v", err)
	}
}

func TestRuntimeStateCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.json")
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadRuntimeState(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("损坏文件应报错而非当作不存在: %v", err)
	}
	var probe map[string]any
	if json.Unmarshal([]byte(`{"desktop_pid":1}`), &probe) != nil {
		t.Fatal("bad fixture")
	}
}
