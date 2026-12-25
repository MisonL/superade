package main

// MISON-39（ADR-019）gate 命令契约（httptest 桩，无需 PG）：路径与请求体形状、
// 客户端参数预检（verdict 枚举、--verifier 必填）与服务端错误码如实透传。
// 身份与验收门判定在服务层，这里只钉 CLI 不开特权通道。

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/superade/superade/internal/httpx"
)

func TestGateRequestSendsVerifierAndReason(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/prs/pr9/gate/requests" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if m["verifier_agent_id"] != "agent-v" || m["reason"] != "改了迁移请二审" {
			t.Errorf("body = %v", m)
		}
		httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": "gr1", "state": "pending"})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	code, out, _ := cliRun(t, "gate", "request", "pr9", "--verifier", "agent-v", "--reason", "改了迁移请二审")
	if code != 0 {
		t.Fatalf("exit=%d out=%s", code, out)
	}
	data := parseOK(t, out)
	if data["state"] != "pending" {
		t.Fatalf("data = %v", data)
	}
}

func TestGateRequestRequiresVerifier(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "tk", "ws1")
	code, out, _ := cliRun(t, "gate", "request", "pr9")
	if code != exitUsage {
		t.Fatalf("exit = %d, want 2", code)
	}
	ec, em, _ := parseErr(t, out)
	if ec != "invalid_args" || !strings.Contains(em, "--verifier") {
		t.Fatalf("error = %s %s", ec, em)
	}
}

func TestGateVerdictPrechecksEnumAndReason(t *testing.T) {
	cliEnv(t, "http://127.0.0.1:9", "tk", "ws1")
	if code, _, _ := cliRun(t, "gate", "verdict", "gr1", "approved", "--reason", "x"); code != exitUsage {
		t.Fatalf("非法 verdict 应 2, got %d", code)
	}
	if code, out, _ := cliRun(t, "gate", "verdict", "gr1", "mergeable"); code != exitUsage {
		t.Fatalf("无 reason 应 2, got %d out=%s", code, out)
	}
}

func TestGateVerdictAndMergePassthrough(t *testing.T) {
	var lastPath string
	var lastBody map[string]any
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &lastBody)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"state": "mergeable"})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	if code, out, _ := cliRun(t, "gate", "verdict", "gr1", "merge_after_fixes", "--finding", "P1", "--reason", "回填没分批"); code != 0 {
		t.Fatalf("verdict exit=%d out=%s", code, out)
	}
	if lastPath != "/api/v1/gate/requests/gr1/verdict" ||
		lastBody["verdict"] != "merge_after_fixes" || lastBody["finding"] != "P1" {
		t.Fatalf("verdict req = %s %v", lastPath, lastBody)
	}
	if code, _, _ := cliRun(t, "gate", "merge", "pr9", "--expected-head-sha", "abc123"); code != 0 {
		t.Fatalf("merge exit=%d", code)
	}
	if lastPath != "/api/v1/prs/pr9/merge" || lastBody["expected_head_sha"] != "abc123" {
		t.Fatalf("merge req = %s %v", lastPath, lastBody)
	}
}

func TestGateShowPassesThroughServerError(t *testing.T) {
	srv := newStub(t, func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusForbidden, map[string]any{
			"error": map[string]any{"code": "permission_denied", "message": "denied"},
		})
	})
	cliEnv(t, srv.URL, "tk", "ws1")
	code, out, _ := cliRun(t, "gate", "show", "pr9")
	if code != exitFailure {
		t.Fatalf("exit = %d, want 1 (out=%s)", code, out)
	}
	ec, _, _ := parseErr(t, out)
	if ec != "forbidden" {
		t.Fatalf("server code must pass through, got %s", ec)
	}
}
