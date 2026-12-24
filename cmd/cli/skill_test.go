package main

// MISON-33 CLI 契约测试（httptest，无需 PostgreSQL）：`superade skill list|get|create|bind`
// 的命令面、文件参数、整组替换载荷与用法错误。

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/superade/superade/internal/httpx"
)

func TestSkillCreateContentFileAndHeaders(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/skills" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tk" {
			t.Errorf("auth header = %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if m["name"] != "对账口径" {
			t.Errorf("name = %v", m["name"])
		}
		if m["content"] != "第一行\n第二行" {
			t.Errorf("content = %q", m["content"])
		}
		if m["visibility"] != "private" {
			t.Errorf("visibility = %v", m["visibility"])
		}
		httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": "sk_1", "revision": 1})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	content := filepath.Join(t.TempDir(), "body.txt")
	if err := os.WriteFile(content, []byte("第一行\n第二行\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := cliRun(t, "skill", "create", "--name", "对账口径",
		"--content-file", content, "--visibility", "private")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	if data := parseOK(t, out); data["id"] != "sk_1" {
		t.Fatalf("data = %v", data)
	}
}

func TestSkillCreateRejectsBothContentFlags(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "", "")
	f := filepath.Join(t.TempDir(), "b.txt")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _ := cliRun(t, "skill", "create", "--name", "n", "--content", "y", "--content-file", f)
	if code != exitUsage {
		t.Fatalf("exit = %d, want 2", code)
	}
	ec, em, _ := parseErr(t, out)
	if ec != "invalid_args" || !strings.Contains(em, "二选一") {
		t.Fatalf("error = %s %s", ec, em)
	}
}

func TestSkillBindPayloadAndUsage(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody map[string]any
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	if code, out, _ := cliRun(t, "skill", "bind", "--agent", "agt_x", "--skills", " s1 , s2 ,"); code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	if gotMethod != http.MethodPut || gotPath != "/api/v1/agents/agt_x/skills" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	ids, _ := gotBody["skill_ids"].([]any)
	if len(ids) != 2 || ids[0] != "s1" || ids[1] != "s2" {
		t.Fatalf("skill_ids = %v（应去空白并保序）", gotBody["skill_ids"])
	}
	// 空串显式全解绑。
	gotBody = nil
	if code, out, _ := cliRun(t, "skill", "bind", "--agent", "agt_x", "--skills", ""); code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	ids, ok := gotBody["skill_ids"].([]any)
	if !ok || len(ids) != 0 {
		t.Fatalf("--skills \"\" 应发送空数组，实得 %#v", gotBody["skill_ids"])
	}
	// 缺 --agent / 缺 --skills 都是用法错误。
	if code, _, _ := cliRun(t, "skill", "bind", "--skills", "s1"); code != exitUsage {
		t.Fatalf("缺 --agent exit = %d", code)
	}
	if code, out, _ := cliRun(t, "skill", "bind", "--agent", "a"); code != exitUsage {
		t.Fatalf("缺 --skills exit = %d out=%s", code, out)
	} else {
		ec, _, _ := parseErr(t, out)
		if ec != "invalid_args" {
			t.Fatalf("缺 --skills code = %s", ec)
		}
	}
}

func TestSkillUnknownSubcommand(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "", "")
	code, out, _ := cliRun(t, "skill", "nuke")
	if code != exitUsage {
		t.Fatalf("exit = %d, want 2", code)
	}
	ec, em, _ := parseErr(t, out)
	if ec != "invalid_args" || !strings.Contains(em, "list|get|create|bind") {
		t.Fatalf("error = %s %s", ec, em)
	}
}
