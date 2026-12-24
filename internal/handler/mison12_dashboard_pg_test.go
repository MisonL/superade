package handler_test

// MISON-12：看板三视图、成本归因与 PR diff 端点的集成验收。

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestDashboardAndUsage(t *testing.T) {
	f := newFixture12(t, "")
	owner, _, wsID := f.bootstrap("ops@corp.cn", "dashws")

	// 一个 project 两个 issue；两个 agent 各挂不同状态 run + usage。
	pr := f.call("POST", "/api/v1/projects", owner, wsID, map[string]any{"name": "成本中心", "slug": "cost"})
	f.mustStatus(pr, http.StatusCreated)
	projectID := pr.Data["id"].(string)
	mkIssue := func(title string) string {
		r := f.call("POST", "/api/v1/issues", owner, wsID, map[string]any{
			"project_id": projectID, "title": title, "acceptance": "- [ ] 完成"})
		f.mustStatus(r, http.StatusCreated)
		return r.Data["id"].(string)
	}
	i1, i2 := mkIssue("报表导出"), mkIssue("成本看板")
	a1 := f.seedAgent(wsID, "d1-coder")
	a2 := f.seedAgent(wsID, "d2-reviewer")
	seed := func(id, issue, agent, state string) {
		if _, err := f.pool.Exec(context.Background(),
			`INSERT INTO run (id, workspace_id, issue_id, agent_id, state, idempotency_key)
			 VALUES ($1,$2,$3,$4,$5,$6)`, id, wsID, issue, agent, state, "idem-"+id); err != nil {
			t.Fatal(err)
		}
	}
	seed("run_q", i1, a1, "queued")
	seed("run_w", i1, a2, "working")
	seed("run_r", i2, a1, "review")
	seed("run_b", i2, a2, "blocked")
	usage := func(run string, in, out, cost int64) {
		if _, err := f.pool.Exec(context.Background(),
			`INSERT INTO run_usage (run_id, model, in_tok, out_tok, cost_microusd, unknown_cost)
			 VALUES ($1,'claude-x',$2,$3,$4,false)`, run, in, out, cost); err != nil {
			t.Fatal(err)
		}
	}
	usage("run_w", 1000, 500, 3000)
	usage("run_r", 2000, 800, 7000)

	r := f.call("GET", "/api/v1/dashboard/progress", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	var act, rev, blk []map[string]any
	mustDecode(r.Data["active"], &act)
	mustDecode(r.Data["awaiting_review"], &rev)
	mustDecode(r.Data["blocked"], &blk)
	if len(act) != 2 || len(rev) != 1 || len(blk) != 1 {
		t.Fatalf("buckets act=%d rev=%d blk=%d", len(act), len(rev), len(blk))
	}
	if rev[0]["run_id"] != "run_r" || rev[0]["agent_name"] != "d1-coder" {
		t.Fatalf("review bucket = %v", rev[0])
	}
	for _, x := range act {
		if x["run_id"] == "run_w" && (x["issue_title"] != "报表导出" || x["cost_microusd"] == nil) {
			t.Fatalf("active working row = %v", x)
		}
	}

	r = f.call("GET", "/api/v1/usage?group=agent", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	var items []map[string]any
	mustDecode(r.Data["items"], &items)
	if len(items) != 2 {
		t.Fatalf("usage agent rows = %v", items)
	}
	if items[0]["name"] != "d1-coder" || jsonNum(items[0]["cost_microusd"]) != 7000 {
		t.Fatalf("top cost agent = %v", items[0])
	}
	r = f.call("GET", "/api/v1/usage?group=project&window=7d", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	mustDecode(r.Data["items"], &items)
	if len(items) != 1 || jsonNum(items[0]["cost_microusd"]) != 10000 {
		t.Fatalf("usage project = %v", items)
	}
	// issue 归因含"零用量"行（LEFT JOIN 全 NULL 组）：不得报 NULL scan 错。
	r = f.call("GET", "/api/v1/usage?group=issue", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	mustDecode(r.Data["items"], &items)
	if len(items) != 2 {
		t.Fatalf("usage issue rows = %v", items)
	}
	r = f.call("GET", "/api/v1/usage?group=bogus", owner, wsID, nil)
	if r.Status != http.StatusBadRequest {
		t.Fatalf("bad group status = %d", r.Status)
	}
}

func TestPRDiffEndpoint(t *testing.T) {
	f := newFixture12(t, "http://srv")
	owner, _, wsID := f.bootstrap("rev@corp.cn", "diffws")
	f.seedRepo(wsID, "repoD")
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO issue (id, workspace_id, number, title, status) VALUES ('iss_d',$1,7,'带 PR 的需求','review')`, wsID); err != nil {
		t.Fatal(err)
	}
	agD := f.seedAgent(wsID, "d-bot")
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO run (id, workspace_id, issue_id, agent_id, state, idempotency_key)
		 VALUES ('run_d',$1,'iss_d',$2,'review','idem-run_d')`, wsID, agD); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO pr_ref (id, workspace_id, repo_id, run_id, number, head_sha, url, review_state)
		 VALUES ('pr_d',$1,'repoD','run_d',12,'sha123','http://gitlab.local/mr/12','open')`, wsID); err != nil {
		t.Fatal(err)
	}
	r := f.call("GET", "/api/v1/prs/pr_d/diff", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	var files []map[string]any
	mustDecode(r.Data["files"], &files)
	if len(files) != 1 || files[0]["path"] != "a.go" {
		t.Fatalf("diff files = %v", files)
	}
	// 未知 pr id => 404（GetPRRef 按 workspace 过滤，跨空间天然同形）。
	r = f.call("GET", "/api/v1/prs/nope/diff", owner, wsID, nil)
	if r.Status != http.StatusNotFound {
		t.Fatalf("unknown pr = %d", r.Status)
	}
}

func mustDecode(v any, out any) {
	raw, _ := json.Marshal(v)
	if err := json.Unmarshal(raw, out); err != nil {
		panic(err)
	}
}

func jsonNum(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	default:
		return -1
	}
}
