package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/superade/superade/internal/httpx"
)

// MISON-32 claim 命令契约（httptest 桩，无需 PG）：路径、请求体、查询参数
// 与错误透传。权限分支（管理员/本人）由服务端判定，这里只钉 CLI 如实映射退出码。

func TestClaimBindSendsTargetAndReason(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/pending-claims/pc1/claim" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if m["user_id"] != "u9" || m["reason"] != "飞书里确认过是他" {
			t.Errorf("body = %v", m)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "claim": map[string]any{"id": "pc1", "status": "bound"}})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	code, out, _ := cliRun(t, "claim", "bind", "pc1", "--user", "u9", "--reason", "飞书里确认过是他")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	data := parseOK(t, out)
	if data["ok"] != true {
		t.Fatalf("data = %v", data)
	}
}

func TestClaimBindRequiresTarget(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "tk", "ws1")
	code, out, _ := cliRun(t, "claim", "bind", "pc1")
	if code != exitUsage {
		t.Fatalf("exit = %d, want 2", code)
	}
	ec, em, _ := parseErr(t, out)
	if ec != "invalid_args" || !strings.Contains(em, "--user") {
		t.Fatalf("error = %s %s", ec, em)
	}
}

func TestClaimListPassesQuery(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/pending-claims" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("provider") != "feishu" || q.Get("status") != "pending" || q.Get("limit") != "10" {
			t.Errorf("query = %v", q)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": []any{}})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	code, out, _ := cliRun(t, "claim", "list", "--provider", "feishu", "--status", "pending", "--limit", "10")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	parseOK(t, out)
}

func TestClaimDismissEmptyBodyAndErrorPassthrough(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/pending-claims/pc2/dismiss" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if len(m) != 0 {
			t.Errorf("expected empty-object body, got %v", m)
		}
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"code": "claim_bound", "message": "已绑定的认领不能忽略"},
		})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	code, out, _ := cliRun(t, "claim", "dismiss", "pc2")
	if code != exitFailure {
		t.Fatalf("exit = %d, want 1; out=%s", code, out)
	}
	ec, _, _ := parseErr(t, out)
	if ec != "claim_bound" {
		t.Fatalf("error code = %s, want claim_bound", ec)
	}
}

func TestClaimUnknownSubcommand(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "tk", "ws1")
	code, out, _ := cliRun(t, "claim", "unbind")
	if code != exitUsage {
		t.Fatalf("exit = %d, want 2", code)
	}
	ec, em, _ := parseErr(t, out)
	if ec != "invalid_args" || !strings.Contains(em, "list|bind|dismiss") {
		t.Fatalf("error = %s %s", ec, em)
	}
}
