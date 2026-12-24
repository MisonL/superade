package handler_test

// MISON-19（M5-F）M2 exit 联合验收：一个多成员小团队"一天流程"的端到端串门
// （SPEC-P1-01 §7 M2 exit / §6 度量；CI postgres:17 真库）。
//
// 覆盖（逐项对应 issue 验收口径）：
//   - DoR 模板端点 ≥3 套、结构化清单文本（服务端化，替换 MISON-12 前端硬编码的内容源）；
//   - 示例项目一键创建：项目 + 3 条带验收与意图示例的需求（重复调用可再建，slug 退避）；
//   - owner + 2 成员真实链：BYO 价目就位 → 评论 assign 触发 run → agent 认领/推进/带证据进评审
//     → 完成态成本核验（MISON-23）→ 人 reject（带原因，attempt+1 返工再队列，原因进
//     issue_context）→ 重认领再进评审 → approve 交付；
//   - 看板三视图分组、成本（/usage?group=project 上报口径 vs 指标权威口径）、
//     软性预算超限不拦截、通知投递与已读；
//   - 私有项目 RBAC 在新读面生效：非成员经 GET /metrics/summary 看不到私有项目的
//     样本、时长与金额（指标不是 RBAC 后门）；
//   - GET /metrics/summary 五项 §6 指标与手写 SQL/逐行独立重算对账（同库、不同算式）。

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/superade/superade/internal/store/sqlc"
)

// m19ClaimToWorking 认领并推到 working，返回本轮 lease epoch。
// 与 m19EnterReview 拆开：联合链要在 working 时落用量，让完成态核验看到它。
func (f *fixture) m19ClaimToWorking(agentTok, wsID, runID string) int64 {
	f.t.Helper()
	r := f.call("POST", "/api/v1/runs/"+runID+"/claim", agentTok, wsID, map[string]any{"runtime_id": "rt-1"})
	f.mustStatus(r, http.StatusOK)
	epoch := int64(r.Data["lease_epoch"].(float64))
	for _, to := range []string{"preparing", "working"} {
		f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/transitions", agentTok, wsID,
			map[string]any{"to": to, "lease_epoch": epoch}), http.StatusOK)
	}
	return epoch
}

// m19EnterReview 带证据进评审（ci_mode=none 降级核验，SPEC-P1-03 §4）。
func (f *fixture) m19EnterReview(agentTok, wsID, runID string, epoch int64, headSHA string) {
	f.t.Helper()
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/transitions", agentTok, wsID,
		map[string]any{"to": "review", "lease_epoch": epoch, "evidence": map[string]any{
			"head_sha": headSHA, "test_cmd": "go test ./...", "test_exit": 0,
			"has_test": true, "log_hash": "sha256:" + headSHA, "summary": "ok",
		}}), http.StatusOK)
}

// m19TriggerRun 用真实触发链（评论 assign + mention agent）起 run，返回 run id。
func (f *fixture) m19TriggerRun(tok, wsID, issueID, agentID string) string {
	f.t.Helper()
	r := f.call("POST", "/api/v1/issues/"+issueID+"/comments", tok, wsID, map[string]any{
		"content": "交给 Ada 处理", "intent": "assign",
		"mentions": []any{map[string]any{"kind": "agent", "id": agentID}},
	})
	f.mustStatus(r, http.StatusCreated)
	runs, _ := r.Data["runs"].([]any)
	if len(runs) != 1 {
		f.t.Fatalf("trigger runs = %v", r.Data)
	}
	return runs[0].(map[string]any)["id"].(string)
}

// m19TemplatesViaAPI 断言 /templates/dor 返回 200 并给出条目。
func (f *fixture) m19TemplatesViaAPI(tok, wsID string) []map[string]any {
	f.t.Helper()
	r := f.call("GET", "/api/v1/templates/dor", tok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	raw, _ := r.Data["items"].([]any)
	items := make([]map[string]any, 0, len(raw))
	for _, x := range raw {
		items = append(items, x.(map[string]any))
	}
	return items
}

func TestMison19DORTemplatesAPI(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("boss@m19t.cn", "m19tpl")

	// 未认证 401（全站统一 Bearer 门槛）。
	f.mustStatus(f.call("GET", "/api/v1/templates/dor", "", wsID, nil), http.StatusUnauthorized)

	items := f.m19TemplatesViaAPI(owner, wsID)
	if len(items) < 3 {
		t.Fatalf("模板套数 = %d, want >= 3", len(items))
	}
	names := map[string]bool{}
	ids := map[string]bool{}
	for _, it := range items {
		id, _ := it["id"].(string)
		name, _ := it["name"].(string)
		acc, _ := it["acceptance"].(string)
		if id == "" || name == "" || ids[id] {
			t.Fatalf("模板 id 缺失/重复: %v", it)
		}
		ids[id] = true
		names[name] = true
		// 结构化验收清单：≥3 行、每行 "- [ ]" 开头（与 issue.acceptance 语义一致）。
		lines := strings.Split(strings.TrimSpace(acc), "\n")
		if len(lines) < 3 {
			t.Fatalf("模板 %s 验收行数 = %d, want >= 3", id, len(lines))
		}
		for _, ln := range lines {
			if !strings.HasPrefix(strings.TrimSpace(ln), "- [ ]") {
				t.Fatalf("模板 %s 非清单项: %q", id, ln)
			}
		}
	}
	for _, want := range []string{"功能开发", "缺陷修复", "数据任务"} {
		if !names[want] {
			t.Fatalf("缺少模板「%s」，现有 = %v", want, names)
		}
	}

	// agent-first：agent token 可读模板（产品预置文案只读面，不含私有数据）。
	agentID := f.seedAgent(wsID, "Ada")
	agentTok := agentToken(t, f, owner, wsID, agentID)
	if got := len(f.m19TemplatesViaAPI(agentTok, wsID)); got != len(items) {
		t.Fatalf("agent 读模板数 = %d, want %d", got, len(items))
	}
}

func TestMison19SampleProjectAPI(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("boss@m19s.cn", "m19sample")

	r := f.call("POST", "/api/v1/projects/sample", owner, wsID, map[string]any{})
	f.mustStatus(r, http.StatusCreated)
	proj, _ := r.Data["project"].(map[string]any)
	issues, _ := r.Data["issues"].([]any)
	projID, _ := proj["id"].(string)
	if projID == "" || proj["slug"] != "sample-project" {
		t.Fatalf("sample project = %+v", proj)
	}
	if len(issues) != 3 {
		t.Fatalf("样例需求数 = %d, want 3", len(issues))
	}
	tpls := map[string]bool{}
	for _, raw := range issues {
		it := raw.(map[string]any)
		tid, _ := it["template_id"].(string)
		iss, _ := it["issue"].(map[string]any)
		acc, _ := iss["acceptance"].(string)
		if tid == "" || !strings.HasPrefix(strings.TrimSpace(acc), "- [ ]") {
			t.Fatalf("样例需求缺模板或验收清单: %v", it)
		}
		if iss["ci_mode"] != "none" || iss["project_id"] != projID {
			t.Fatalf("样例需求字段 = %v（期望 ci_mode=none 且挂在样例项目）", iss)
		}
		desc, _ := iss["description"].(string)
		if !strings.Contains(desc, "意图") {
			t.Fatalf("样例需求描述应含意图示例: %q", desc)
		}
		tpls[tid] = true
	}
	// 三套 DoR 模板各用一次（feature/bugfix/data-task）。
	if len(tpls) != 3 {
		t.Fatalf("模板覆盖 = %v, want 3 套", tpls)
	}

	// 列表读回（与常规项目同一读面）。
	lr := f.call("GET", "/api/v1/issues?project_id="+projID, owner, wsID, nil)
	f.mustStatus(lr, http.StatusOK)
	if len(lr.Data["items"].([]any)) != 3 {
		t.Fatalf("样例项目需求列表 = %v", lr.Data["items"])
	}

	// 重复一键：可再建一份全新样例（slug 冲突退避，不报 409、不覆盖旧样例）。
	r2 := f.call("POST", "/api/v1/projects/sample", owner, wsID, map[string]any{})
	f.mustStatus(r2, http.StatusCreated)
	proj2 := r2.Data["project"].(map[string]any)
	if proj2["id"] == projID || proj2["slug"] == "sample-project" {
		t.Fatalf("第二份样例应另建项目且 slug 退避: %+v", proj2)
	}
	if !strings.HasPrefix(proj2["slug"].(string), "sample-") {
		t.Fatalf("退避 slug = %v, want sample- 前缀", proj2["slug"])
	}
	// 成员可建自己的样例（VerbCreate 与建项目同权限面）。
	memberTok := f.inviteAndLogin(owner, wsID, "dev@m19s.cn", "member")
	f.mustStatus(f.call("POST", "/api/v1/projects/sample", memberTok, wsID, map[string]any{}), http.StatusCreated)
}

// TestMison19M2ExitJointE2E 是 M2 exit 主串门：一天流程 + 指标对账 + RBAC 收窄。
func TestMison19M2ExitJointE2E(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	owner, _, wsID := f.bootstrap("boss@m19j.cn", "m19joint")
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO runtime (id, workspace_id, name, status) VALUES ('rt-1',$1,'rt-1','online')`, wsID); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	reviewer := f.inviteAndLogin(owner, wsID, "rev@m19j.cn", "member")
	dev := f.inviteAndLogin(owner, wsID, "dev@m19j.cn", "member")
	revID := f.userIDByEmail("m19joint", "rev@m19j.cn")
	devID := f.userIDByEmail("m19joint", "dev@m19j.cn")
	agentID := f.seedAgent(wsID, "Ada")
	agentTok := agentToken(t, f, owner, wsID, agentID)

	// --- BYO 价目（MISON-23 面）：seedRunUsageM29 的模型 claude-x，in=100/out=50 tok。
	// $1/MTok in + $2/MTok out → 重算权威成本每 run = 100 + 100 = 200 微美元。
	f.mustStatus(f.call("POST", "/api/v1/model-prices", owner, wsID, map[string]any{
		"model": "claude-x", "price_in": 1_000_000, "price_out": 2_000_000, "currency": "USD",
	}), http.StatusCreated)

	// --- 开场：DoR 模板 + 示例项目一键（新人视角）。
	if len(f.m19TemplatesViaAPI(dev, wsID)) < 3 {
		t.Fatal("成员读不到 DoR 模板")
	}
	sr := f.call("POST", "/api/v1/projects/sample", dev, wsID, map[string]any{})
	f.mustStatus(sr, http.StatusCreated)

	// --- 正式项目：main（workspace 可见，三人参与）+ priv（仅 owner）。
	mainProj := f.createProjectViaAPI(owner, wsID, "M2 对账", "m19main", "workspace")
	for _, uid := range []string{revID, devID} {
		f.mustStatus(f.call("POST", "/api/v1/projects/"+mainProj+"/members", owner, wsID,
			map[string]any{"member_type": "user", "member_id": uid, "role": "member"}), http.StatusCreated)
	}

	// 需求 A：成员 dev 建单（验收文本直接取服务端模板）→ 触发 → 一次通过。
	tpls := f.m19TemplatesViaAPI(owner, wsID)
	accA, _ := tpls[0]["acceptance"].(string)
	ia := f.call("POST", "/api/v1/issues", dev, wsID, map[string]any{
		"project_id": mainProj, "title": "导出月结对账单", "acceptance": accA, "ci_mode": "none",
	})
	f.mustStatus(ia, http.StatusCreated)
	issA := ia.Data["id"].(string)
	runA := f.m19TriggerRun(dev, wsID, issA, agentID)
	epochA := f.m19ClaimToWorking(agentTok, wsID, runA)
	f.seedRunUsageM29(runA, 1500) // 上报 1500 ≠ 重算 200 → mismatch，权威值 200
	f.m19EnterReview(agentTok, wsID, runA, epochA, "sha-a1")

	// 需求 B：走返工链（reject 带原因 → attempt+1 再队列 → 重认领 → 再评审）。
	issB := f.createIssueViaAPI(owner, wsID, mainProj, "修复对账口径差")
	runB := f.m19TriggerRun(owner, wsID, issB, agentID)
	epochB := f.m19ClaimToWorking(agentTok, wsID, runB)
	f.seedRunUsageM29(runB, 5000) // mismatch → 权威 200
	f.m19EnterReview(agentTok, wsID, runB, epochB, "sha-b1")

	// --- 看板三视图：两条待评审，按 agent 分组计数一致（MISON-26 分组读面在链上生效）。
	db := f.call("GET", "/api/v1/dashboard/progress", owner, wsID, nil)
	f.mustStatus(db, http.StatusOK)
	await, _ := db.Data["awaiting_review"].([]any)
	if len(await) != 2 {
		t.Fatalf("awaiting_review = %v, want 2", await)
	}
	buckets, _ := db.Data["buckets"].(map[string]any)
	ar, _ := buckets["awaiting_review"].(map[string]any)
	if jsonNum(ar["total"]) != 2 {
		t.Fatalf("buckets.awaiting_review.total = %v", ar["total"])
	}
	byAgent, _ := ar["by_agent"].([]any)
	if len(byAgent) != 1 || jsonNum(byAgent[0].(map[string]any)["runs"]) != 2 {
		t.Fatalf("by_agent = %v, want [{Ada:2}]", byAgent)
	}

	// --- 评审门：agent 无资格；人打回必须带原因；打回后 attempt+1 再队列。
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runB+"/review", agentTok, wsID,
		map[string]any{"decision": "reject", "reason": "x"}), http.StatusForbidden)
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runB+"/review", reviewer, wsID,
		map[string]any{"decision": "reject"}), http.StatusBadRequest)
	rj := f.call("POST", "/api/v1/runs/"+runB+"/review", reviewer, wsID,
		map[string]any{"decision": "reject", "reason": "缺回归测试，补上再提审"})
	f.mustStatus(rj, http.StatusOK)
	if rj.Data["state"] != "queued" || jsonNum(rj.Data["attempt"]) != 1 {
		t.Fatalf("reject 后 run = %v（期望 queued 且 attempt=1）", rj.Data)
	}
	// MISON-22 联动：打回原因进 issue_context（返工要求可继承）。
	ic := f.call("GET", "/api/v1/issues/"+issB+"/context", owner, wsID, nil)
	f.mustStatus(ic, http.StatusOK)
	icRaw, _ := json.Marshal(ic.Data)
	if !strings.Contains(string(icRaw), "缺回归测试") {
		t.Fatalf("打回原因未进 issue_context: %s", icRaw)
	}
	// 返工重评审（第二次进 review 重写 review_requested_at——指标等待只取末段）。
	epochB2 := f.m19ClaimToWorking(agentTok, wsID, runB)
	if epochB2 <= epochB {
		t.Fatalf("重认领 epoch 未递增: %d -> %d", epochB, epochB2)
	}
	f.m19EnterReview(agentTok, wsID, runB, epochB2, "sha-b2")

	// --- 批准交付（仅 user；head 不符 409）。
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runA+"/review", reviewer, wsID,
		map[string]any{"decision": "approve", "expected_head_sha": "sha-a2"}), http.StatusConflict)
	ap := f.call("POST", "/api/v1/runs/"+runA+"/review", reviewer, wsID,
		map[string]any{"decision": "approve", "expected_head_sha": "sha-a1"})
	f.mustStatus(ap, http.StatusOK)
	if ap.Data["state"] != "merged" {
		t.Fatalf("approve A = %v", ap.Data)
	}
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runB+"/review", reviewer, wsID,
		map[string]any{"decision": "approve"}), http.StatusOK)

	// 一条未知价 run（无核验行、cost NULL）：金额不得按 0 入账，只进计数。
	f.seedRunM29("run-m19-unknown", wsID, issA, agentID, "merged")
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO run_usage (run_id, model, in_tok, out_tok, cost_microusd, unknown_cost)
		 VALUES ('run-m19-unknown','no-price-model',10,5,NULL,true)`); err != nil {
		t.Fatal(err)
	}

	// --- 私有项目链（RBAC 在指标/通知/成本读面的收紧）。
	priv := f.createProjectViaAPI(owner, wsID, "M2 隐藏项目", "m19priv", "private")
	issP := f.createIssueViaAPI(owner, wsID, priv, "私有：薪酬对账")
	runP := f.m19TriggerRun(owner, wsID, issP, agentID)
	epochP := f.m19ClaimToWorking(agentTok, wsID, runP)
	f.seedRunUsageM29(runP, 800) // mismatch → 权威 200
	f.m19EnterReview(agentTok, wsID, runP, epochP, "sha-p1")
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runP+"/review", owner, wsID,
		map[string]any{"decision": "approve"}), http.StatusOK)
	// dev 不是私有项目成员：项目本体不可见（MISON-14 口径，这里只作前置核对）。
	f.mustStatus(f.call("GET", "/api/v1/projects/"+priv, dev, wsID, nil), http.StatusNotFound)

	// --- /usage?group=project（上报值口径）：main 6500（未知价不折算）、priv 800。
	ur := f.call("GET", "/api/v1/usage?group=project", owner, wsID, nil)
	f.mustStatus(ur, http.StatusOK)
	usageRow := func(pid string) map[string]any {
		for _, raw := range ur.Data["items"].([]any) {
			if row := raw.(map[string]any); row["id"] == pid {
				return row
			}
		}
		return nil
	}
	if row := usageRow(mainProj); row == nil || jsonNum(row["cost_microusd"]) != 6500 || row["has_unknown_cost"] != true {
		t.Fatalf("usage main 行 = %v, want cost 6500 + unknown 标记", row)
	}
	if row := usageRow(priv); row == nil || jsonNum(row["cost_microusd"]) != 800 {
		t.Fatalf("usage priv 行 = %v", row)
	}

	// --- 软性预算（消耗=上报口径 1500+5000+800=7300 > 4000 → over；超限不拦触发）。
	f.mustStatus(f.putBudget(owner, wsID, map[string]any{
		"scope": "workspace", "limit_microusd": 4000, "warn_pct": 60,
	}), http.StatusOK)
	bRow := budgetRow(f.listBudgets(owner, wsID), "workspace", "")
	if bRow == nil || jsonNum(bRow["spent_microusd"]) != 7300 || bRow["state"] != "over" || bRow["has_unknown_cost"] != true {
		t.Fatalf("预算行 = %v, want spent 7300 / over / unknown 标记", bRow)
	}
	issQ := f.createIssueViaAPI(owner, wsID, mainProj, "超限后照常干")
	if runQ := f.m19TriggerRun(owner, wsID, issQ, agentID); runQ == "" {
		t.Fatal("预算超限后触发 run 失败（软性口径被破坏）")
	}

	// --- 通知投递与已读（评审/打回/合并关键事件走 MISON-17 收件箱）。
	// dev 是 issA 创建人：应收到 review；私有链的通知不得出现在 dev 收件箱。
	devInbox := f.call("GET", "/api/v1/notifications", dev, wsID, nil)
	f.mustStatus(devInbox, http.StatusOK)
	var devReview, devPriv bool
	for _, raw := range devInbox.Data["items"].([]any) {
		it := raw.(map[string]any)
		ref, _ := it["ref"].(map[string]any)
		if it["kind"] == "review" && ref["issue_id"] == issA {
			devReview = true
		}
		if ref["issue_id"] == issP {
			devPriv = true
		}
	}
	if !devReview || devPriv {
		t.Fatalf("dev 收件箱 = review(issA):%v 私有泄露:%v", devReview, devPriv)
	}
	// owner 是 issB 创建人：reject 与 merged 都要可见。
	ownInbox := f.call("GET", "/api/v1/notifications?unread=true", owner, wsID, nil)
	f.mustStatus(ownInbox, http.StatusOK)
	kinds := map[string]int{}
	var rejectedID string
	for _, raw := range ownInbox.Data["items"].([]any) {
		it := raw.(map[string]any)
		kinds[it["kind"].(string)]++
		if it["kind"] == "rejected" && rejectedID == "" {
			rejectedID = it["id"].(string)
		}
	}
	if kinds["rejected"] < 1 || kinds["merged"] < 1 {
		t.Fatalf("owner 收件箱 kinds = %v", kinds)
	}
	sum0 := f.call("GET", "/api/v1/notifications/summary", owner, wsID, nil)
	f.mustStatus(sum0, http.StatusOK)
	unread0 := jsonNum(sum0.Data["unread_count"])
	f.mustStatus(f.call("POST", "/api/v1/notifications/"+rejectedID+"/read", owner, wsID, nil), http.StatusOK)
	sum1 := f.call("GET", "/api/v1/notifications/summary", owner, wsID, nil)
	if got := jsonNum(sum1.Data["unread_count"]); got != unread0-1 {
		t.Fatalf("单条已读后未读数 = %d, want %d", got, unread0-1)
	}
	f.mustStatus(f.call("POST", "/api/v1/notifications/read-all", owner, wsID, nil), http.StatusOK)
	sum2 := f.call("GET", "/api/v1/notifications/summary", owner, wsID, nil)
	if jsonNum(sum2.Data["unread_count"]) != 0 {
		t.Fatalf("read-all 后未读数 = %v", sum2.Data["unread_count"])
	}

	// --- §6 指标汇总（owner 全量视角）。
	mr := f.call("GET", "/api/v1/metrics/summary", owner, wsID, nil)
	f.mustStatus(mr, http.StatusOK)
	metrics := mr.Data
	leadN, leadAvg, leadP50 := statIn(metrics, "lead_time")
	waitN, waitAvg, _ := statIn(metrics, "review_wait")
	if leadN != 3 || waitN != 3 {
		t.Fatalf("lead/wait samples = %d/%d, want 3/3", leadN, waitN)
	}
	fp := metrics["first_pass_rate"].(map[string]any)
	if jsonNum(fp["numerator"]) != 2 || jsonNum(fp["denominator"]) != 3 ||
		math.Abs(fp["rate"].(float64)-0.666667) > 1e-6 {
		t.Fatalf("first_pass = %v, want 2/3", fp)
	}
	rw := metrics["rework_rate"].(map[string]any)
	if jsonNum(rw["numerator"]) != 1 || jsonNum(rw["denominator"]) != 3 ||
		math.Abs(rw["rate"].(float64)-0.333333) > 1e-6 || jsonNum(rw["rejections"]) != 1 {
		t.Fatalf("rework = %v, want 1/3 + rejections 1", rw)
	}
	costRows := metrics["per_project_cost"].([]any)
	costOf := func(pid string) (int64, int64, int64) {
		for _, raw := range costRows {
			if r0 := raw.(map[string]any); r0["project_id"] == pid {
				return jsonNum(r0["cost_microusd"]), jsonNum(r0["runs"]), jsonNum(r0["unknown_runs"])
			}
		}
		return -1, -1, -1
	}
	// 权威口径（核验重算）：main = A 200 + B 200；run 行 = A、B、unknown、Q 四条。
	if c, n, u := costOf(mainProj); c != 400 || n != 4 || u != 1 {
		t.Fatalf("main 成本行 = (%d,%d,%d), want (400,4,1)", c, n, u)
	}
	if c, n, u := costOf(priv); c != 200 || n != 1 || u != 0 {
		t.Fatalf("priv 成本行 = (%d,%d,%d), want (200,1,0)", c, n, u)
	}
	if jsonNum(metrics["total_cost_microusd"]) != 600 {
		t.Fatalf("总成本 = %v, want 600（重算口径 200×3）", metrics["total_cost_microusd"])
	}

	// 对账①：lead time = approve.decided_at − issue.created_at（独立 SQL，percentile_cont 同定义）。
	var sqlN int64
	var sqlAvg, sqlP50 float64
	if err := f.pool.QueryRow(ctx, `
		SELECT count(*),
		       AVG(EXTRACT(EPOCH FROM (rd.decided_at - i.created_at))::float8),
		       percentile_cont(0.5) WITHIN GROUP (
		         ORDER BY EXTRACT(EPOCH FROM (rd.decided_at - i.created_at))::float8)
		FROM review_decision rd
		JOIN run r ON r.workspace_id = rd.workspace_id AND r.id = rd.run_id
		JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
		WHERE rd.workspace_id = $1 AND rd.decision = 'approve'`, wsID).
		Scan(&sqlN, &sqlAvg, &sqlP50); err != nil {
		t.Fatal(err)
	}
	if sqlN != leadN || math.Abs(sqlAvg-leadAvg) > 1e-6 || math.Abs(sqlP50-leadP50) > 1e-6 {
		t.Fatalf("lead time 对账不一致: api(%d,%.6f,%.6f) sql(%d,%.6f,%.6f)",
			leadN, leadAvg, leadP50, sqlN, sqlAvg, sqlP50)
	}

	// 对账②：评审等待 = max(approve) − 当前 review_requested_at（末段口径，独立 SQL）。
	var wN int64
	var wAvg float64
	if err := f.pool.QueryRow(ctx, `
		WITH last_ap AS (
		  SELECT r.id, r.review_requested_at, max(rd.decided_at) AS ap
		  FROM review_decision rd
		  JOIN run r ON r.workspace_id = rd.workspace_id AND r.id = rd.run_id
		  JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
		  WHERE rd.workspace_id = $1 AND rd.decision = 'approve' AND r.review_requested_at IS NOT NULL
		  GROUP BY r.id, r.review_requested_at
		)
		SELECT count(*), COALESCE(AVG(EXTRACT(EPOCH FROM (ap - review_requested_at))::float8), 0)
		FROM last_ap WHERE ap >= review_requested_at`, wsID).Scan(&wN, &wAvg); err != nil {
		t.Fatal(err)
	}
	if wN != waitN || math.Abs(wAvg-waitAvg) > 1e-6 {
		t.Fatalf("review_wait 对账不一致: api(%d,%.6f) sql(%d,%.6f)", waitN, waitAvg, wN, wAvg)
	}

	// 对账③：每项目成本——逐行取原始事实（run/usage/check），在 Go 里按 0009 规则
	// 独立重算权威值再聚合（与查询的 SQL CASE 不同算式、同口径）。
	type costFact struct {
		cost    *int64
		unknown bool
		recost  *int64
		status  string
		final   bool
	}
	rows, err := f.pool.Query(ctx, `
		SELECT COALESCE(i.project_id,''), ru.cost_microusd, COALESCE(ru.unknown_cost,false),
		       rcc.recost_microusd, COALESCE(rcc.status,''), COALESCE(rcc.final,false)
		FROM run r
		JOIN issue i ON i.workspace_id = r.workspace_id AND i.id = r.issue_id AND i.deleted_at IS NULL
		LEFT JOIN run_usage ru ON ru.run_id = r.id
		LEFT JOIN run_cost_check rcc ON rcc.run_id = r.id
		WHERE r.workspace_id = $1`, wsID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	goCost := map[string]int64{}
	goRuns := map[string]int64{}
	for rows.Next() {
		var pid string
		var cf costFact
		if err := rows.Scan(&pid, &cf.cost, &cf.unknown, &cf.recost, &cf.status, &cf.final); err != nil {
			t.Fatal(err)
		}
		goRuns[pid]++
		var authoritative *int64
		switch {
		case !cf.final:
			if !cf.unknown {
				authoritative = cf.cost
			}
		case cf.status == "unknown_cost":
			authoritative = nil
		default:
			if cf.recost != nil {
				authoritative = cf.recost
			} else {
				authoritative = cf.cost
			}
		}
		if authoritative != nil {
			goCost[pid] += *authoritative
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(goRuns) != len(costRows) {
		t.Fatalf("成本行数 api=%d recon=%d", len(costRows), len(goRuns))
	}
	for pid, want := range goCost {
		if got, _, _ := costOf(pid); got != want {
			t.Fatalf("项目 %s 成本 api=%d recon=%d", pid, got, want)
		}
	}
	var reconTotal int64
	for _, v := range goCost {
		reconTotal += v
	}
	if reconTotal != jsonNum(metrics["total_cost_microusd"]) {
		t.Fatalf("总成本 api=%v recon=%d", metrics["total_cost_microusd"], reconTotal)
	}

	// --- RBAC 收窄：dev（非私有成员）经指标看不到私有链的任何样本与金额。
	mr2 := f.call("GET", "/api/v1/metrics/summary", dev, wsID, nil)
	f.mustStatus(mr2, http.StatusOK)
	if n, _, _ := statIn(mr2.Data, "lead_time"); n != 2 {
		t.Fatalf("dev 视角 lead samples = %d, want 2（私有链不可见）", n)
	}
	if jsonNum(mr2.Data["total_cost_microusd"]) != 400 {
		t.Fatalf("dev 视角总成本 = %v, want 400", mr2.Data["total_cost_microusd"])
	}
	for _, raw := range mr2.Data["per_project_cost"].([]any) {
		if raw.(map[string]any)["project_id"] == priv {
			t.Fatal("dev 指标行泄露私有项目成本")
		}
	}
	// 直接按私有项目过滤：空结果（不 404、不泄露存在性差异）。
	mr3 := f.call("GET", "/api/v1/metrics/summary?project_id="+priv, dev, wsID, nil)
	f.mustStatus(mr3, http.StatusOK)
	if len(mr3.Data["per_project_cost"].([]any)) != 0 {
		t.Fatalf("dev 过滤私有项目应有空行集: %v", mr3.Data)
	}

	// --- 参数校验与窗口：非法 window 显式 400；90d 覆盖本链全部数据。
	f.mustStatus(f.call("GET", "/api/v1/metrics/summary?window=5w", owner, wsID, nil), http.StatusBadRequest)
	mr4 := f.call("GET", "/api/v1/metrics/summary?window=90d", owner, wsID, nil)
	f.mustStatus(mr4, http.StatusOK)
	if n, _, _ := statIn(mr4.Data, "lead_time"); n != 3 {
		t.Fatalf("90d 窗口 samples = %d, want 3", n)
	}

	// --- 治理链自洽（全部写经同一条审计脊柱）。
	if _, err := f.chain.VerifyWorkspace(ctx, f.q, wsID, 0, 0); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
	events, err := f.q.ListAuditEvents(ctx, sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 2000})
	if err != nil {
		t.Fatal(err)
	}
	nSample := 0
	for _, e := range events {
		if e.Verb == "project.create" {
			nSample++
		}
	}
	if nSample < 3 { // dev 一键的 sample、main、priv
		t.Fatalf("project.create 审计 = %d", nSample)
	}
}

// statIn 读取 metrics map 里的时长统计（跨断言段复用）。
func statIn(data map[string]any, key string) (int64, float64, float64) {
	s := data[key].(map[string]any)
	avg, _ := s["avg_seconds"].(float64)
	p50, _ := s["p50_seconds"].(float64)
	return jsonNum(s["samples"]), avg, p50
}
