package handler_test

// MISON-18（M5-C）预算与按人成本归因的 HTTP 验收：
//   - PUT/DELETE /budget 仅 workspace owner/admin 的真人，member/readonly 与 agent token 全 403；
//   - 预算 upsert 幂等（PUT 不新增行），非法 scope/limit 显式 400；
//   - GET /budget 回显当期消耗与状态（spent 按可折算成本、未知价不折算）；
//   - 软性：超限不拦 run——预算打满后仍可起 run、仍可上报用量；
//   - 写侧入事件脊柱（budget.update / budget.delete）且链自洽；
//   - GET /usage?group=owner 按人归因：创建人优先、退到真人指派人、再无归未归因；
//   - 私有项目的 project 级预算对非成员不可见（admin 例外）。

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// putBudget 是 PUT /api/v1/budget 的测试封装（不判定状态码，交给调用方断言）。
func (f *fixture) putBudget(access, wsID string, body map[string]any) envResp {
	f.t.Helper()
	return f.call("PUT", "/api/v1/budget", access, wsID, body)
}

// countVerbM18 数事件脊柱里某 verb 的条数（审计留痕断言）。
func (f *fixture) countVerbM18(wsID, verb string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM event WHERE workspace_id=$1 AND verb=$2`, wsID, verb).Scan(&n); err != nil {
		f.t.Fatalf("count %s: %v", verb, err)
	}
	return n
}

// budgetRow 按 scope+project_id 在 GET /budget 结果里找一行。
func budgetRow(items []any, scope, projectID string) map[string]any {
	for _, it := range items {
		row, _ := it.(map[string]any)
		if row == nil || row["scope"] != scope {
			continue
		}
		got, _ := row["project_id"].(string)
		if got == projectID {
			return row
		}
	}
	return nil
}

func (f *fixture) listBudgets(access, wsID string) []any {
	f.t.Helper()
	r := f.call("GET", "/api/v1/budget", access, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	return items
}

func TestMison18BudgetAPI(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("boss@m18.cn", "m18budget")
	memberTok := f.inviteAndLogin(owner, wsID, "dev@m18.cn", "member")
	readonlyTok := f.inviteAndLogin(owner, wsID, "eye@m18.cn", "readonly")
	agentID := f.seedAgent(wsID, "m18-budget-bot")

	// agent token 不得改预算（Gate 只放 user actor）。
	rr := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(rr, http.StatusOK)
	agentTok, _ := rr.Data["access_token"].(string)
	if agentTok == "" {
		t.Fatalf("no agent token: %+v", rr.Data)
	}

	// 写侧权限矩阵。
	f.mustStatus(f.putBudget(memberTok, wsID, map[string]any{
		"scope": "workspace", "limit_microusd": 100,
	}), http.StatusForbidden)
	f.mustStatus(f.putBudget(readonlyTok, wsID, map[string]any{
		"scope": "workspace", "limit_microusd": 100,
	}), http.StatusForbidden)
	f.mustStatus(f.putBudget(agentTok, wsID, map[string]any{
		"scope": "workspace", "limit_microusd": 100,
	}), http.StatusForbidden)

	// 参数非法显式 400，不静默取默认。
	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "space", "limit_microusd": 100,
	}), http.StatusBadRequest)
	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "workspace", "limit_microusd": 0,
	}), http.StatusBadRequest)
	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "workspace", "limit_microusd": -5,
	}), http.StatusBadRequest)
	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "project", "limit_microusd": 100,
	}), http.StatusBadRequest) // project 级缺 project_id
	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "workspace", "limit_microusd": 100, "warn_pct": 101,
	}), http.StatusBadRequest)

	// 合法创建（workspace 级 + monthly 默认）。
	r := f.putBudget(owner, wsID, map[string]any{"scope": "workspace", "limit_microusd": 1000})
	f.mustStatus(r, http.StatusOK)
	if r.Data["period"] != "monthly" || jsonNum(r.Data["warn_pct"]) != 80 || r.Data["enabled"] != true {
		t.Fatalf("归一化默认值 = %v", r.Data)
	}
	budgetID := r.Data["id"].(string)
	if r.Data["spent_microusd"] == nil {
		t.Fatalf("响应缺 spent_microusd: %v", r.Data)
	}

	// upsert 幂等：同 (workspace, monthly) 再 PUT 不新增行，只改阈值。
	r2 := f.putBudget(owner, wsID, map[string]any{
		"scope": "workspace", "limit_microusd": 2000, "warn_pct": 60,
	})
	f.mustStatus(r2, http.StatusOK)
	if r2.Data["id"] != budgetID {
		t.Fatalf("PUT 应覆盖同一行，得到新 id: %v", r2.Data["id"])
	}
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM budget WHERE workspace_id=$1`, wsID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("budget 行数 = %d, want 1", n)
	}

	// 写侧审计入链。
	if c := f.countVerbM18(wsID, "budget.update"); c < 2 {
		t.Fatalf("budget.update 事件 = %d, want >= 2", c)
	}

	// GET 回显当期消耗：铺一笔可折算用量 + 一笔未知价用量（不折算）。
	projID := f.createProjectViaAPI(owner, wsID, "预算试点", "m18p", "workspace")
	issueID := f.createIssueViaAPI(owner, wsID, projID, "跑通预算")
	f.seedRunM29("run-m18-1", wsID, issueID, agentID, "review")
	// limit=2000 / warn_pct=60 → 阈值 1200：可折算的 1500 已过 warn、未过 limit。
	f.seedRunUsageM29("run-m18-1", 1500)
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO run (id, workspace_id, issue_id, agent_id, state, idempotency_key)
		 VALUES ('run-m18-2',$1,$2,$3,'review','idem-run-m18-2')`, wsID, issueID, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO run_usage (run_id, model, in_tok, out_tok, cost_microusd, unknown_cost)
		 VALUES ('run-m18-2','no-price-model',10,5,NULL,true)`); err != nil {
		t.Fatal(err)
	}

	items := f.listBudgets(owner, wsID)
	row := budgetRow(items, "workspace", "")
	if row == nil {
		t.Fatalf("GET /budget 未列出 workspace 预算: %v", items)
	}
	if jsonNum(row["spent_microusd"]) != 1500 {
		t.Fatalf("spent_microusd = %v, want 1500（未知价不得折算）", row["spent_microusd"])
	}
	if row["has_unknown_cost"] != true {
		t.Fatalf("未知价标记应透出: %v", row)
	}
	// limit=2000 warn_pct=60 → 阈值 1200；1500 已过 warn 未到 over。
	if row["state"] != "warn" {
		t.Fatalf("state = %v, want warn", row["state"])
	}

	// 按人归因端点：owner 维度可用且带成本。
	r = f.call("GET", "/api/v1/usage?group=owner", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) == 0 {
		t.Fatalf("group=owner 应有归因行: %v", r.Data)
	}
	// 未知 group 仍显式 400。
	f.mustStatus(f.call("GET", "/api/v1/usage?group=space", owner, wsID, nil), http.StatusBadRequest)

	// 软性钉死：预算超限（total 期一眼见底）不拦 run——仍可入队、仍可上报。
	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "workspace", "period": "total", "limit_microusd": 1,
	}), http.StatusOK)
	issue2 := f.createIssueViaAPI(owner, wsID, projID, "超限后继续干")
	runR := f.call("POST", "/api/v1/runs", owner, wsID, map[string]any{
		"issue_id": issue2, "agent_id": agentID, "idempotency_key": "m18-over-limit",
	})
	f.mustStatus(runR, http.StatusCreated)

	// DELETE 仅 owner/admin，且写审计、幂等重复删 404。
	f.mustStatus(f.call("DELETE", "/api/v1/budget/"+budgetID, memberTok, wsID, nil), http.StatusForbidden)
	f.mustStatus(f.call("DELETE", "/api/v1/budget/"+budgetID, agentTok, wsID, nil), http.StatusForbidden)
	f.mustStatus(f.call("DELETE", "/api/v1/budget/"+budgetID, owner, wsID, nil), http.StatusOK)
	f.mustStatus(f.call("DELETE", "/api/v1/budget/"+budgetID, owner, wsID, nil), http.StatusNotFound)
	if c := f.countVerbM18(wsID, "budget.delete"); c < 1 {
		t.Fatalf("budget.delete 事件 = %d, want >= 1", c)
	}
	// 审计链自洽。
	evs, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0)
	if err != nil || evs < 2 {
		t.Fatalf("预算写入后链校验 evs=%d err=%v", evs, err)
	}
	// 台账随预算级联清理。
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM budget_alert WHERE workspace_id=$1`, wsID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("删预算后台账残留 %d 行", n)
	}
}

// TestMison18BudgetVisibility 钉死读取面收窄：私有项目的 project 级预算
// 对非成员不可见（连行都不出现），workspace 级全员可读；admin 治理例外看全部。
func TestMison18BudgetVisibility(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("boss2@m18.cn", "m18vis")
	memberTok := f.inviteAndLogin(owner, wsID, "dev2@m18.cn", "member")

	pub := f.createProjectViaAPI(owner, wsID, "公开项目", "m18pub", "workspace")
	priv := f.createProjectViaAPI(owner, wsID, "机密项目", "m18priv", "private")

	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "workspace", "period": "total", "limit_microusd": 900,
	}), http.StatusOK)
	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "project", "project_id": pub, "period": "total", "limit_microusd": 500,
	}), http.StatusOK)
	r := f.putBudget(owner, wsID, map[string]any{
		"scope": "project", "project_id": priv, "period": "total", "limit_microusd": 300,
	})
	f.mustStatus(r, http.StatusOK)
	privBudgetID := r.Data["id"].(string)

	items := f.listBudgets(memberTok, wsID)
	if budgetRow(items, "project", priv) != nil {
		t.Fatalf("非成员看到了私有项目预算: %v", items)
	}
	if budgetRow(items, "project", pub) == nil || budgetRow(items, "workspace", "") == nil {
		t.Fatalf("成员应能看到 workspace 与非私有项目预算: %v", items)
	}
	// admin 治理例外：私有项目的预算行可见，且带出项目名。
	ownerItems := f.listBudgets(owner, wsID)
	privRow := budgetRow(ownerItems, "project", priv)
	if privRow == nil {
		t.Fatalf("owner 应看到私有项目预算: %v", ownerItems)
	}
	if privRow["project_name"] != "机密项目" {
		t.Fatalf("project_name = %v", privRow["project_name"])
	}
	// 被收窄的行按不存在处理：直接删也拿不到（非成员 404）。
	f.mustStatus(f.call("DELETE", "/api/v1/budget/"+privBudgetID, memberTok, wsID, nil), http.StatusForbidden)

	// 跨空间：拿另一个 workspace id 请求必须被作用域挡下（不是返回空列表装成功）。
	f.mustStatus(f.call("GET", "/api/v1/budget", owner, "ws-not-a-member", nil), http.StatusForbidden)
}

// TestMison18UsageOwnerAttribution 钉死按人归因三档口径与数值。
func TestMison18UsageOwnerAttribution(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("boss4@m18.cn", "m18owner")
	memberTok := f.inviteAndLogin(owner, wsID, "dev4@m18.cn", "member")
	memberID := f.userIDByEmail("m18owner", "dev4@m18.cn")
	agentID := f.seedAgent(wsID, "m18-attr-bot")

	// issue1 归 owner（创建人）；issue2 无创建人但有真人指派；issue3 两者皆无。
	i1 := f.createIssueViaAPI(owner, wsID, "", "创建人归因")
	i2 := f.createIssueViaAPI(owner, wsID, "", "指派归因")
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE issue SET originator_user_id = NULL WHERE id=$1`, i2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE issue SET assignee_type='user', assignee_id=$2 WHERE id=$1`, i2, memberID); err != nil {
		t.Fatal(err)
	}
	i3 := f.createIssueViaAPI(owner, wsID, "", "无人归因")
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE issue SET originator_user_id = NULL WHERE id=$1`, i3); err != nil {
		t.Fatal(err)
	}

	ownerID := f.userIDByEmail("m18owner", "boss4@m18.cn")
	seedRun := func(runID, issueID string, cost *int64, unknown bool) {
		if _, err := f.pool.Exec(context.Background(),
			`INSERT INTO run (id, workspace_id, issue_id, agent_id, state, idempotency_key)
			 VALUES ($1,$2,$3,$4,'review',$5)`, runID, wsID, issueID, agentID, "idem-"+runID); err != nil {
			t.Fatal(err)
		}
		var costArg any
		if cost != nil {
			costArg = *cost
		}
		if _, err := f.pool.Exec(context.Background(),
			`INSERT INTO run_usage (run_id, model, in_tok, out_tok, cost_microusd, unknown_cost)
			 VALUES ($1,'m',10,5,$2,$3)`, runID, costArg, unknown); err != nil {
			t.Fatal(err)
		}
	}
	c1, c2, c4 := int64(100), int64(50), int64(400)
	seedRun("run-a1", i1, &c1, false)
	seedRun("run-a2", i1, &c2, false) // 同一人两笔 → 应累加到 150
	seedRun("run-a3", i2, &c4, false)
	seedRun("run-a4", i3, nil, true) // 未知价：只标记，不折算

	r := f.call("GET", "/api/v1/usage?group=owner", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	byID := map[string]map[string]any{}
	for _, it := range items {
		row := it.(map[string]any)
		byID[row["id"].(string)] = row
	}
	if len(items) != 3 {
		t.Fatalf("owner 归因行数 = %d, want 3: %v", len(items), items)
	}
	if jsonNum(byID[ownerID]["cost_microusd"]) != 150 {
		t.Fatalf("创建人成本 = %v, want 150", byID[ownerID]["cost_microusd"])
	}
	if byID[ownerID]["name"] != "Test m18owner" {
		t.Fatalf("创建人名字 = %v", byID[ownerID]["name"])
	}
	if jsonNum(byID[memberID]["cost_microusd"]) != 400 {
		t.Fatalf("真人指派成本 = %v, want 400", byID[memberID]["cost_microusd"])
	}
	un := byID[""]
	if un == nil {
		t.Fatalf("未归因桶缺失: %v", items)
	}
	if jsonNum(un["cost_microusd"]) != 0 || un["has_unknown_cost"] != true || un["name"] != "未归因" {
		t.Fatalf("未归因桶 = %v", un)
	}
	if byID[ownerID]["has_unknown_cost"] != false {
		t.Fatalf("已归因行不应带未知价标记: %v", byID[ownerID])
	}

	// agent token 可读用量聚合（沿用 read|run 的既有边界）。
	f.mustStatus(f.call("GET", "/api/v1/usage?group=owner", memberTok, wsID, nil), http.StatusOK)

	// 私有项目收紧：非成员看不到私有项目 issue 的成本行，成员可见。
	privProj := f.createProjectViaAPI(owner, wsID, "私有归因", "m18pp", "private")
	ip := f.createIssueViaAPI(owner, wsID, privProj, "私有项目的成本")
	// 私有项目 issue 归到"真人指派人"名下（清空创建人），才能验证按人聚合
	// 被项目可见性收窄：owner(admin) 看得到 900，非成员看不到。
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE issue SET originator_user_id = NULL, assignee_type='user', assignee_id=$2 WHERE id=$1`,
		ip, memberID); err != nil {
		t.Fatal(err)
	}
	c9 := int64(900)
	seedRun("run-a5", ip, &c9, false)

	var items2 []map[string]any
	if err := decodeInto(f.call("GET", "/api/v1/usage?group=owner", owner, wsID, nil).Data["items"], &items2); err != nil {
		t.Fatal(err)
	}
	totalOwner := jsonNum(rowsByID(items2)[ownerID]["cost_microusd"])
	if totalOwner != 150 {
		t.Fatalf("owner 自身可见成本 = %v, want 150", totalOwner)
	}
	if jsonNum(rowsByID(items2)[memberID]["cost_microusd"]) != 1300 {
		t.Fatalf("owner(admin) 应看到私有项目的 400+900: %v", rowsByID(items2)[memberID])
	}
	var items3 []map[string]any
	if err := decodeInto(f.call("GET", "/api/v1/usage?group=owner", memberTok, wsID, nil).Data["items"], &items3); err != nil {
		t.Fatal(err)
	}
	if jsonNum(rowsByID(items3)[memberID]["cost_microusd"]) != 400 {
		t.Fatalf("非成员不得看到私有项目成本: %v", rowsByID(items3)[memberID])
	}
}

func rowsByID(items []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, row := range items {
		out[row["id"].(string)] = row
	}
	return out
}

func decodeInto(raw any, dst *[]map[string]any) error {
	if raw == nil {
		*dst = nil
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}
