package handler_test

// MISON-8 的 REST 契约验收：整站装配（M4-C 的 JWT/作用域/Gate + MISON-8 的领域服务），
// 需要真实 PostgreSQL 17。夹具复用 e2e_pg_test.go 的 fixture（同一套 handler.New 装配）。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// domainFixture 铺好一个可用空间：bootstrap 出 owner，再补领域侧需要的 runtime/agent 夹具。
func domainFixture(t *testing.T) (*fixture, string, string, string) {
	t.Helper()
	f := newFixture(t)
	access, _, wsID := f.bootstrap("owner@corp.cn", "dom-main")
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO runtime (id, workspace_id, name, status) VALUES ('rt-1',$1,'rt-1','online')`, wsID); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	return f, access, wsID, f.seedAgent(wsID, "Ada")
}

// agentToken 走真实签发路径（不是手工造 JWT）：daemon 用的就是这个端点。
func agentToken(t *testing.T, f *fixture, user, wsID, agentID string) string {
	t.Helper()
	r := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", user, wsID, map[string]any{"ttl_seconds": 600})
	f.mustStatus(r, http.StatusOK)
	tok, _ := r.Data["access_token"].(string)
	if tok == "" {
		t.Fatalf("no agent token: %+v", r.Data)
	}
	return tok
}

// callHeader 在 fixture.call 之上多带一个请求头（测 Idempotency-Key）。
func (f *fixture) callHeader(method, path, bearer, ws, header, value string, body any) envResp {
	f.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequest(method, f.srv.URL+path, bytes.NewReader(raw))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if ws != "" {
		req.Header.Set("X-Workspace-ID", ws)
	}
	if value != "" {
		req.Header.Set(header, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var e struct {
		Error *envError       `json:"error"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(payload, &e); err != nil {
		f.t.Fatalf("bad envelope from %s %s: %q", method, path, payload)
	}
	out := envResp{Status: resp.StatusCode, Err: e.Error}
	if len(e.Data) > 0 {
		if err := json.Unmarshal(e.Data, &out.Data); err != nil {
			out.Data = map[string]any{"raw": string(e.Data)}
		}
	}
	return out
}

func mustRunState(t *testing.T, f *fixture, runID string) string {
	t.Helper()
	var st string
	if err := f.pool.QueryRow(context.Background(), `SELECT state FROM run WHERE id=$1`, runID).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// TestDomainRESTRequiresIdentity 覆盖 fail-closed：没有可用身份就没有领域 API。
func TestDomainRESTRequiresIdentity(t *testing.T) {
	f, _, _, _ := domainFixture(t)
	r := f.call("GET", "/api/v1/issues", "", "", nil)
	f.mustStatus(r, http.StatusUnauthorized)
	if r.Err == nil || r.Err.Code != "unauthenticated" {
		t.Fatalf("err = %+v", r.Err)
	}
	// 伪造的 token 也不能退化成匿名读
	f.mustStatus(f.call("GET", "/api/v1/issues", "not-a-jwt", "", nil), http.StatusUnauthorized)
}

// TestDomainRESTIssueRunFlow 端到端：建项目→建需求→评论触发→认领→推进→带证据进评审→人合并。
func TestDomainRESTIssueRunFlow(t *testing.T) {
	f, user, wsID, agentID := domainFixture(t)
	agent := agentToken(t, f, user, wsID, agentID)

	r := f.call("POST", "/api/v1/projects", user, wsID, map[string]any{"name": "对账服务"})
	f.mustStatus(r, http.StatusCreated)
	projID, _ := r.Data["id"].(string)
	if projID == "" || r.Data["slug"] == "" {
		t.Fatalf("project = %+v", r.Data)
	}

	r = f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"project_id": projID, "title": "导出对账单", "acceptance": "CSV 金额对平", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID, _ := r.Data["id"].(string)
	if r.Data["number"].(float64) != 1 || r.Data["ci_mode"] != "none" || r.Data["status"] != "todo" {
		t.Fatalf("issue = %+v", r.Data)
	}

	// 状态目录惰性铺好（空间由 identity 创建，没这条兜底第一个建需求就 unknown_status）
	r = f.call("GET", "/api/v1/issue-statuses", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if items, _ := r.Data["items"].([]any); len(items) != 7 {
		t.Fatalf("issue statuses = %v, want 7 defaults", r.Data["items"])
	}

	// 评论带 assign 意图 → 服务端起 run 并落 trigger_outcome
	r = f.call("POST", "/api/v1/issues/"+issID+"/comments", user, wsID, map[string]any{
		"content": "交给 Ada", "intent": "assign",
		"mentions": []any{map[string]any{"kind": "agent", "id": agentID}},
	})
	f.mustStatus(r, http.StatusCreated)
	runs, _ := r.Data["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", r.Data["runs"])
	}
	run0 := runs[0].(map[string]any)
	runID, _ := run0["id"].(string)
	if run0["state"] != "queued" {
		t.Fatalf("run state = %v", run0["state"])
	}
	outcomes, _ := r.Data["trigger_outcomes"].([]any)
	if len(outcomes) != 1 || outcomes[0].(map[string]any)["outcome"] != "queued" {
		t.Fatalf("outcomes = %+v", r.Data["trigger_outcomes"])
	}
	commentID := r.Data["comment"].(map[string]any)["id"].(string)
	f.mustStatus(f.call("GET", "/api/v1/comments/"+commentID+"/trigger-outcomes", user, wsID, nil), http.StatusOK)

	// agent 认领 → 拿 lease_epoch
	r = f.call("POST", "/api/v1/runs/"+runID+"/claim", agent, wsID, map[string]any{"runtime_id": "rt-1"})
	f.mustStatus(r, http.StatusOK)
	epoch := int64(r.Data["lease_epoch"].(float64))
	if r.Data["state"] != "claimed" || epoch != 1 {
		t.Fatalf("claim = %+v", r.Data)
	}

	step := func(to string, extra map[string]any) envResp {
		body := map[string]any{"to": to, "lease_epoch": epoch}
		for k, v := range extra {
			body[k] = v
		}
		return f.call("POST", "/api/v1/runs/"+runID+"/transitions", agent, wsID, body)
	}
	for _, to := range []string{"preparing", "working"} {
		f.mustStatus(step(to, nil), http.StatusOK)
	}

	// 跳步（working -> merged）与旧代次都必须 409，且错误码可区分
	resp := step("merged", nil)
	f.mustStatus(resp, http.StatusConflict)
	if resp.Err.Code != "illegal_transition" {
		t.Fatalf("skip-step code = %s", resp.Err.Code)
	}
	resp = f.call("POST", "/api/v1/runs/"+runID+"/transitions", agent, wsID,
		map[string]any{"to": "interrupted", "lease_epoch": epoch + 99})
	f.mustStatus(resp, http.StatusConflict)
	if resp.Err.Code != "fenced" {
		t.Fatalf("stale epoch code = %s", resp.Err.Code)
	}

	// 缺证据进评审：409 missing_evidence，同时 run 落到 blocked（拒绝要留下现场）
	resp = f.call("POST", "/api/v1/runs/"+runID+"/transitions", agent, wsID,
		map[string]any{"to": "review", "lease_epoch": epoch})
	f.mustStatus(resp, http.StatusConflict)
	if resp.Err.Code != "missing_evidence" || resp.Err.Details["state"] != "blocked" {
		t.Fatalf("missing evidence = %+v", resp.Err)
	}
	if got := mustRunState(t, f, runID); got != "blocked" {
		t.Fatalf("state after rejected done = %s, want blocked", got)
	}
	// 人答复后续跑：blocked -> queued -> claimed，epoch 必须单调递增
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/transitions", user, wsID,
		map[string]any{"to": "queued", "reason": "已答复"}), http.StatusOK)
	resp = f.call("POST", "/api/v1/runs/"+runID+"/claim", agent, wsID, map[string]any{"runtime_id": "rt-1"})
	f.mustStatus(resp, http.StatusOK)
	epoch = int64(resp.Data["lease_epoch"].(float64))
	if epoch != 2 {
		t.Fatalf("epoch after re-claim = %v, want 2", resp.Data["lease_epoch"])
	}
	for _, to := range []string{"preparing", "working"} {
		f.mustStatus(step(to, nil), http.StatusOK)
	}

	// 带证据进评审（ci_mode=none：隔离执行通过即降级为 daemon 核验）
	resp = step("review", map[string]any{"evidence": map[string]any{
		"head_sha": "sha-1", "test_cmd": "go test ./...", "test_exit": 0,
		"has_test": true, "log_hash": "sha256:1", "summary": "ok",
	}})
	if resp.Status != http.StatusOK {
		t.Fatalf("review = %+v", resp.Err)
	}
	if resp.Data["state"] != "review" || resp.Data["evidence_verified_by"] != "daemon" {
		t.Fatalf("in review = %+v", resp.Data)
	}
	// 合法后继由服务端给出（UI 不必自己复刻状态机）
	if next, _ := resp.Data["allowed_next_states"].([]any); len(next) != 2 {
		t.Fatalf("allowed_next_states = %v", resp.Data["allowed_next_states"])
	}

	// agent 批准合并 → Gate 先拦（review 仅 user）
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/review", agent, wsID,
		map[string]any{"decision": "approve"}), http.StatusForbidden)

	// 人批准 → merged + ended_at；终态后任何迁移都 409
	resp = f.call("POST", "/api/v1/runs/"+runID+"/review", user, wsID,
		map[string]any{"decision": "approve", "expected_head_sha": "sha-1"})
	f.mustStatus(resp, http.StatusOK)
	if resp.Data["state"] != "merged" || resp.Data["ended_at"] == nil {
		t.Fatalf("merged = %+v", resp.Data)
	}
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/transitions", user, wsID,
		map[string]any{"to": "queued"}), http.StatusConflict)

	f.mustStatus(f.call("GET", "/api/v1/runs/"+runID+"/transcript", user, wsID, nil), http.StatusOK)
	f.mustStatus(f.call("GET", "/api/v1/runs/"+runID+"/review-decisions", user, wsID, nil), http.StatusOK)

	// 审计链自洽，且每次迁移都留了痕
	if _, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain verify: %v", err)
	}
	countVerb := func(verb string) int {
		var n int
		if err := f.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM event WHERE workspace_id=$1 AND verb=$2`, wsID, verb).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countVerb("run.transition"); n < 7 {
		t.Fatalf("run.transition events = %d, want >= 7", n)
	}
	// 被证据门挡下的那次也必须留痕（拒绝是结果，不是空转）
	if n := countVerb("run.block"); n == 0 {
		t.Fatal("rejected run.done left no audit trace")
	}
}

// TestDomainRESTErrorContract 覆盖错误形状与拒绝语义。
func TestDomainRESTErrorContract(t *testing.T) {
	f, user, wsID, _ := domainFixture(t)

	resp := f.call("GET", "/api/v1/issues/does-not-exist", user, wsID, nil)
	f.mustStatus(resp, http.StatusNotFound)
	if resp.Err == nil || resp.Err.Code != "not_found" || resp.Err.Message == "" {
		t.Fatalf("404 body = %+v", resp.Err)
	}
	resp = f.call("POST", "/api/v1/issues", user, wsID, map[string]any{"title": "x", "sudo": true})
	f.mustStatus(resp, http.StatusBadRequest)
	if resp.Err.Code != "invalid_json" {
		t.Fatalf("unknown field code = %s", resp.Err.Code)
	}
	resp = f.call("POST", "/api/v1/issues", user, wsID, map[string]any{"title": "  "})
	f.mustStatus(resp, http.StatusBadRequest)
	if resp.Err.Code != "title_required" {
		t.Fatalf("empty title = %s", resp.Err.Code)
	}
	resp = f.call("POST", "/api/v1/issues", user, wsID, map[string]any{"title": "ok", "status": "nope"})
	f.mustStatus(resp, http.StatusBadRequest)
	if resp.Err.Code != "unknown_status" {
		t.Fatalf("unknown status = %s", resp.Err.Code)
	}
	// 作用域头不能指向自己没成员关系的空间（跨租户写的入口拒绝）
	resp = f.call("POST", "/api/v1/issues", user, "ws_not_exist", map[string]any{"title": "ok"})
	if resp.Status == http.StatusCreated {
		t.Fatal("issue created in a workspace the caller is not a member of")
	}
	f.mustStatus(resp, http.StatusForbidden)
}

// TestDomainRESTIdempotency 覆盖入队幂等（Idempotency-Key 头）与取消幂等。
func TestDomainRESTIdempotency(t *testing.T) {
	f, user, wsID, agentID := domainFixture(t)
	resp := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{"title": "幂等用例"})
	f.mustStatus(resp, http.StatusCreated)
	issID := resp.Data["id"].(string)

	body := map[string]any{"issue_id": issID, "agent_id": agentID}
	first := f.callHeader("POST", "/api/v1/runs", user, wsID, "Idempotency-Key", "ik-1", body)
	f.mustStatus(first, http.StatusCreated)
	runID := first.Data["id"].(string)
	second := f.callHeader("POST", "/api/v1/runs", user, wsID, "Idempotency-Key", "ik-1", body)
	f.mustStatus(second, http.StatusOK)
	if second.Data["id"] != runID {
		t.Fatalf("replay created a new run: %v vs %v", second.Data["id"], runID)
	}

	// 同 agent×issue 已有活跃 run：换键再入队必须被串行约束挡住
	resp = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{
		"issue_id": issID, "agent_id": agentID, "idempotency_key": "ik-2",
	})
	f.mustStatus(resp, http.StatusConflict)
	if resp.Err.Code != "agent_issue_busy" {
		t.Fatalf("serial invariant = %s", resp.Err.Code)
	}

	for i := 0; i < 3; i++ {
		f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/cancel", user, wsID,
			map[string]any{"reason": "不做了"}), http.StatusOK)
	}
	if got := mustRunState(t, f, runID); got != "cancelled" {
		t.Fatalf("state = %s, want cancelled", got)
	}
}

// TestDomainRESTRecover 覆盖租约过期回收端点与它的授权边界。
func TestDomainRESTRecover(t *testing.T) {
	f, user, wsID, agentID := domainFixture(t)
	agent := agentToken(t, f, user, wsID, agentID)
	resp := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{"title": "回收用例"})
	f.mustStatus(resp, http.StatusCreated)
	issID := resp.Data["id"].(string)
	resp = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{
		"issue_id": issID, "agent_id": agentID, "idempotency_key": "k1",
	})
	f.mustStatus(resp, http.StatusCreated)
	runID := resp.Data["id"].(string)
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/claim", agent, wsID,
		map[string]any{"runtime_id": "rt-1"}), http.StatusOK)

	// 真实 TTL 是 45s，这里直接把租约推到过期
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE lease SET expires_at = now() - interval '1 minute' WHERE run_id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	f.mustStatus(f.call("POST", "/api/v1/runs/recover-expired", user, wsID, map[string]any{}), http.StatusOK)
	if got := mustRunState(t, f, runID); got != "queued" {
		t.Fatalf("state after recover = %s, want queued", got)
	}
	// agent 不能触发回收（那是人/系统的动作）
	if f.call("POST", "/api/v1/runs/recover-expired", agent, wsID, map[string]any{}).Status == http.StatusOK {
		t.Fatal("agent recovered leases")
	}
}
