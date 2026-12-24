package handler_test

// MISON-27 端点验收（需真实 PostgreSQL）：
//  - GET /runs/{id}/replay 返回结构化时间线（跨租户 404，读授权同 transcript）；
//  - transcript 端点兼容（新增 src 字段、原 items 语义不变）；
//  - issues/comments 列表接 q= 搜索（中文子串命中、私有项目对非成员不泄露、结果分页稳定）。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestReplayEndpoint(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("owner@corp.cn", "replay-api")
	agentID := f.seedAgent(wsID, "Ada")
	ctx := context.Background()

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{"title": "回放端点", "ci_mode": "none"})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": agentID})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)

	// 造两条转录（daemon src）+ 一条用量。
	if _, err := f.pool.Exec(ctx, `INSERT INTO run_event (run_id, seq, kind, payload, src) VALUES
		($1,1,'assistant','{"message":{"content":[{"type":"text","text":"开始"}]}}','daemon'),
		($1,2,'usage','{"input_tokens":9,"output_tokens":3,"cost_microusd":1200}','daemon')`,
		runID); err != nil {
		t.Fatal(err)
	}

	r = f.call("GET", "/api/v1/runs/"+runID+"/replay", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	tl, _ := r.Data["timeline"].([]any)
	if len(tl) < 2 {
		t.Fatalf("timeline 太短: %v", tl)
	}
	// 累计成本与 usage 结构。
	var sawUsage bool
	for _, raw := range tl {
		it := raw.(map[string]any)
		if it["src"] != "daemon" {
			continue
		}
		if u, ok := it["usage"].(map[string]any); ok && u != nil {
			sawUsage = true
			if u["cost_microusd"].(float64) != 1200 {
				t.Fatalf("usage 成本错: %v", u)
			}
			if it["cumulative_cost_microusd"].(float64) != 1200 {
				t.Fatalf("累计成本错: %v", it["cumulative_cost_microusd"])
			}
		}
	}
	if !sawUsage {
		t.Fatal("未见到 usage 节点")
	}
	if atts, ok := r.Data["attempts"].([]any); !ok || len(atts) != 1 {
		t.Fatalf("attempts = %v", r.Data["attempts"])
	}

	// transcript 端点兼容：items 仍带 seq/kind，且现在多带 src。
	r = f.call("GET", "/api/v1/runs/"+runID+"/transcript", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("transcript items = %d", len(items))
	}
	first := items[0].(map[string]any)
	if first["src"] != "daemon" || first["kind"] == nil {
		t.Fatalf("transcript 项缺字段: %v", first)
	}

	// 跨租户：同用户在第二个 workspace 作用域下读不到本 ws 的 run（与 transcript 同口径）。
	r = f.call("POST", "/api/v1/workspaces", user, "", map[string]any{"slug": "ws-b", "name": "B"})
	f.mustStatus(r, http.StatusCreated)
	wsB := r.Data["workspace_id"].(string)
	r = f.call("GET", "/api/v1/runs/"+runID+"/replay", user, wsB, nil)
	if r.Status != http.StatusNotFound && r.Status != http.StatusForbidden {
		t.Fatalf("跨租户 replay = %d, want 403/404", r.Status)
	}
}

func TestSearchEndpoints(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("owner@corp.cn", "search-api")
	ctx := context.Background()

	mkIssue := func(title, desc string) string {
		r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
			"title": title, "description": desc, "ci_mode": "none",
		})
		f.mustStatus(r, http.StatusCreated)
		return r.Data["id"].(string)
	}
	hit := mkIssue("中文子串搜索验收", "需求里含关键词 回放时间线 稀有词needle")
	mkIssue("无关需求", "正文没有目标词")

	// issues?q= 命中。
	r := f.call("GET", "/api/v1/issues?q=时间线", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != hit {
		t.Fatalf("issue 搜索命中 = %v", items)
	}
	// 空命中。
	r = f.call("GET", "/api/v1/issues?q=zzz无解", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if n := len(r.Data["items"].([]any)); n != 0 {
		t.Fatalf("空命中应为 0, 得 %d", n)
	}

	// comments?q= 命中（同一 issue 内）。
	r = f.call("POST", "/api/v1/issues/"+hit+"/comments", user, wsID, map[string]any{
		"content": "这条评论提到 支付回调对账",
	})
	f.mustStatus(r, http.StatusCreated)
	f.call("POST", "/api/v1/issues/"+hit+"/comments", user, wsID, map[string]any{"content": "无关评论"})
	r = f.call("GET", "/api/v1/issues/"+hit+"/comments?q=支付回调", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	citems, _ := r.Data["items"].([]any)
	if len(citems) != 1 {
		t.Fatalf("comment 搜索命中 = %d, want 1", len(citems))
	}
	if citems[0].(map[string]any)["content"] != "这条评论提到 支付回调对账" {
		t.Fatalf("命中内容错: %v", citems[0])
	}
	_ = ctx
}

func TestSearchPrivateNotLeaked(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("owner@corp.cn", "priv-search")
	// 私有项目 + issue。
	r := f.call("POST", "/api/v1/projects", owner, wsID, map[string]any{"name": "机密", "visibility": "private"})
	f.mustStatus(r, http.StatusCreated)
	projID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/issues", owner, wsID, map[string]any{
		"project_id": projID, "title": "机密关键词稀有词needle", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	// 建第二成员（member 角色，非该项目成员）。
	second := f.inviteAndLogin(owner, wsID, "dev@corp.cn", "member")
	// member 搜索不得命中私有项目 issue（owner 命中）。
	r = f.call("GET", "/api/v1/issues?q=稀有词needle", second, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if n := len(r.Data["items"].([]any)); n != 0 {
		t.Fatalf("非成员搜索命中私有 issue = %d", n)
	}
	r = f.call("GET", "/api/v1/issues?q=稀有词needle", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if n := len(r.Data["items"].([]any)); n != 1 {
		t.Fatalf("owner 搜索应命中 1，得 %d", n)
	}
}

// TestIssueViewNoSearchLeak 钉死：搜索辅助列不进对外 issue 视图。
func TestIssueViewNoSearchLeak(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("owner@corp.cn", "leak-check")
	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{"title": "泄漏检查", "ci_mode": "none"})
	f.mustStatus(r, http.StatusCreated)
	raw, _ := json.Marshal(r.Data)
	if strings.Contains(string(raw), "search_text") {
		t.Fatalf("issue 视图不应含 search_text: %s", raw)
	}
	// 确认迁移确已建列（否则上一条断言无意义）。
	var one int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.columns WHERE table_name='issue' AND column_name='search_text' AND table_schema=current_schema()`).Scan(&one); err != nil || one != 1 {
		t.Fatalf("迁移未建 search_text 列: %d err=%v", one, err)
	}
}
