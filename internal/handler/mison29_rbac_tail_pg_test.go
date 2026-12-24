package handler_test

// MISON-29（M5-A2 收尾件）REST 端到端验收：
//   - dashboard/usage 按调用者成员关系收窄：私有项目的 run 计数、issue 标题与
//     项目名对非成员不可见（含存在性泄露），成员化与 owner/admin 例外放行；
//     未挂项目的 issue/run 不受影响；
//   - PR 直读口径钉死：GET /prs/{id}、GET /prs/{id}/diff、GET /runs/{id}/prs
//     沿 run→issue→project 链，非成员统一 404 且与不存在同形；执行 agent
//     本人豁免；无 run 归属的 PR 维持空间级可读；
//   - PATCH /projects/{id}/members/{type}/{mid} 角色变更别名（仅改已有成员）；
//   - owner 转让后旧 owner 立即失去空间级可见性（membership 每请求回源）。

import (
	"context"
	"net/http"
	"testing"

	"github.com/superade/superade/internal/store/sqlc"
)

// countAuditVerb 数事件脊柱里某 verb 的条数（审计不重复/确实留痕的断言用）。
func countAuditVerb(f *fixture, wsID, verb string) int {
	f.t.Helper()
	events, err := f.q.ListAuditEvents(context.Background(),
		sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 1000})
	if err != nil {
		f.t.Fatal(err)
	}
	n := 0
	for _, e := range events {
		if e.Verb == verb {
			n++
		}
	}
	return n
}

// userIDByEmail 查空间内某邮箱的 user id（与 mison14 矩阵夹具同法）。
func (f *fixture) userIDByEmail(slug, email string) string {
	f.t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT u.id FROM users u JOIN membership m ON m.user_id=u.id
		 JOIN workspace w ON w.id=m.workspace_id WHERE w.slug=$1 AND u.email=$2`, slug, email).Scan(&id); err != nil {
		f.t.Fatalf("user id for %s: %v", email, err)
	}
	return id
}

func (f *fixture) seedRunM29(id, wsID, issueID, agentID, state string) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO run (id, workspace_id, issue_id, agent_id, state, idempotency_key)
		 VALUES ($1,$2,$3,$4,$5,$6)`, id, wsID, issueID, agentID, state, "idem-"+id); err != nil {
		f.t.Fatalf("seed run %s: %v", id, err)
	}
}

func (f *fixture) seedRunUsageM29(runID string, cost int64) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO run_usage (run_id, model, in_tok, out_tok, cost_microusd, unknown_cost)
		 VALUES ($1,'claude-x',100,50,$2,false)`, runID, cost); err != nil {
		f.t.Fatalf("seed usage %s: %v", runID, err)
	}
}

// seedRepoM29 与 mison14 的 seedRepoRow 同构，但按 wsID 而非固定 slug。
func (f *fixture) seedRepoM29(id, wsID string) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO repo (id, workspace_id, host_kind, external_id, clone_url, default_branch)
		 VALUES ($1, $2, 'gitlab', $3, $4, 'main')`,
		id, wsID, "grp/"+id, "https://gitlab.example.com/grp/"+id+".git"); err != nil {
		f.t.Fatalf("seed repo %s: %v", id, err)
	}
}

// dashboardRunIDs 收集三桶里的全部 run id 与 issue 标题（泄露扫描用）。
func dashboardRunIDs(data map[string]any) (ids map[string]string, total float64) {
	ids = map[string]string{}
	for _, bucket := range []string{"active", "awaiting_review", "blocked"} {
		var rows []map[string]any
		mustDecode(data[bucket], &rows)
		for _, x := range rows {
			ids[x["run_id"].(string)] = bucket
			if t, ok := x["issue_title"].(string); ok {
				ids[x["run_id"].(string)+"#title"] = t
			}
		}
	}
	total, _ = data["total_runs"].(float64)
	return ids, total
}

func usageMap(data map[string]any) map[string]int64 {
	var rows []map[string]any
	mustDecode(data["items"], &rows)
	out := map[string]int64{}
	for _, x := range rows {
		out[x["name"].(string)] = jsonNum(x["cost_microusd"])
	}
	return out
}

// TestMison29DashboardUsageProjectScope 钉死看板与成本聚合的成员关系收窄。
func TestMison29DashboardUsageProjectScope(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("o29ds@m29.cn", "m29ds")
	plebTok := f.inviteAndLogin(owner, wsID, "p29ds@m29.cn", "member")
	plebID := f.userIDByEmail("m29ds", "p29ds@m29.cn")

	priv := f.createProjectViaAPI(owner, wsID, "薪资核算", "payroll", "private")
	pub := f.createProjectViaAPI(owner, wsID, "公开看板", "kanban", "workspace")
	issuePriv := f.createIssueViaAPI(owner, wsID, priv, "月度核算")
	issuePub := f.createIssueViaAPI(owner, wsID, pub, "看板整理")
	// 未挂项目的 issue：收窄后仍必须对全员可见（不误伤）。
	r := f.call("POST", "/api/v1/issues", owner, wsID, map[string]any{"title": "无项目杂务", "ci_mode": "none"})
	f.mustStatus(r, http.StatusCreated)
	issueNone := r.Data["id"].(string)
	_ = issueNone

	a1 := f.seedAgent(wsID, "m29-coder")
	a2 := f.seedAgent(wsID, "m29-priv-only")
	f.seedRunM29("run_p1", wsID, issuePub, a1, "working")
	f.seedRunM29("run_n1", wsID, issueNone, a1, "queued")
	f.seedRunM29("run_x1", wsID, issuePriv, a1, "review")
	f.seedRunM29("run_x2", wsID, issuePriv, a2, "blocked")
	f.seedRunUsageM29("run_p1", 1000)
	f.seedRunUsageM29("run_x1", 400)

	// --- owner（治理例外）全量可见。
	r = f.call("GET", "/api/v1/dashboard/progress", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	ids, total := dashboardRunIDs(r.Data)
	if total != 4 || len(ids) < 4 {
		t.Fatalf("owner dashboard total=%v ids=%v, want 4 runs", total, ids)
	}

	// --- 非成员：私有项目的 run（含标题与计数）不得出现在看板。
	r = f.call("GET", "/api/v1/dashboard/progress", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	ids, total = dashboardRunIDs(r.Data)
	if total != 2 {
		t.Fatalf("pleb dashboard total_runs = %v, want 2 (private runs leaked: %v)", total, ids)
	}
	for _, leak := range []string{"run_x1", "run_x2"} {
		if _, ok := ids[leak]; ok {
			t.Fatalf("pleb dashboard leaked private run %s: %v", leak, ids)
		}
	}
	for k, v := range ids {
		if v == "月度核算" {
			t.Fatalf("pleb dashboard leaked private issue title under %s", k)
		}
	}
	if _, ok := ids["run_p1"]; !ok {
		t.Fatalf("pleb dashboard missing public run: %v", ids)
	}
	if _, ok := ids["run_n1"]; !ok {
		t.Fatalf("pleb dashboard must keep project-less run: %v", ids)
	}

	// --- usage 三个分组都不许出现私有项目数据（名称/行/贡献成本）。
	r = f.call("GET", "/api/v1/usage?group=issue", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	got := usageMap(r.Data)
	if _, ok := got["月度核算"]; ok {
		t.Fatalf("usage issue leaked private row: %v", got)
	}
	if got["看板整理"] != 1000 {
		t.Fatalf("usage issue public = %v", got)
	}
	r = f.call("GET", "/api/v1/usage?group=project", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	got = usageMap(r.Data)
	if _, ok := got["薪资核算"]; ok {
		t.Fatalf("usage project leaked private name: %v", got)
	}
	if len(got) != 1 || got["公开看板"] != 1000 {
		t.Fatalf("usage project pleb = %v, want 公开看板=1000", got)
	}
	r = f.call("GET", "/api/v1/usage?group=agent", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	got = usageMap(r.Data)
	if _, ok := got["m29-priv-only"]; ok {
		t.Fatalf("usage agent exposed private-only agent: %v", got)
	}
	if got["m29-coder"] != 1000 {
		t.Fatalf("usage agent must exclude private contribution: %v", got)
	}

	// --- owner 全量：a1 含私有贡献 1400，a2 出现，项目两行。
	r = f.call("GET", "/api/v1/usage?group=agent", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	got = usageMap(r.Data)
	if got["m29-coder"] != 1400 || got["m29-priv-only"] != 0 {
		t.Fatalf("usage agent owner view = %v", got)
	}
	r = f.call("GET", "/api/v1/usage?group=project", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	got = usageMap(r.Data)
	if got["薪资核算"] != 400 || got["公开看板"] != 1000 {
		t.Fatalf("usage project owner view = %v", got)
	}

	// --- 加成员后即时放行（同一 token，不重签）。
	add := f.call("POST", "/api/v1/projects/"+priv+"/members", owner, wsID,
		map[string]any{"member_type": "user", "member_id": plebID, "role": "member"})
	if add.Status != http.StatusCreated {
		t.Fatalf("add member = %d %+v", add.Status, add.Err)
	}
	r = f.call("GET", "/api/v1/dashboard/progress", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if _, total = dashboardRunIDs(r.Data); total != 4 {
		t.Fatalf("member dashboard total_runs = %v, want 4", total)
	}
	r = f.call("GET", "/api/v1/usage?group=agent", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	got = usageMap(r.Data)
	if got["m29-coder"] != 1400 || got["m29-priv-only"] != 0 {
		t.Fatalf("member usage agent = %v", got)
	}

	// --- 移除成员后再次收窄（防止成员表残留放行）。
	rm := f.call("DELETE", "/api/v1/projects/"+priv+"/members/user/"+plebID, owner, wsID, nil)
	f.mustStatus(rm, http.StatusOK)
	r = f.call("GET", "/api/v1/dashboard/progress", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if _, total = dashboardRunIDs(r.Data); total != 2 {
		t.Fatalf("removed-member dashboard total_runs = %v, want 2", total)
	}
}

// TestMison29PRDirectRead 钉死 PR 三条直读端点在私有项目下的口径。
func TestMison29PRDirectRead(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("o29pr@m29.cn", "m29pr")
	plebTok := f.inviteAndLogin(owner, wsID, "p29pr@m29.cn", "member")
	plebID := f.userIDByEmail("m29pr", "p29pr@m29.cn")

	priv := f.createProjectViaAPI(owner, wsID, "合同审阅", "legal", "private")
	issuePriv := f.createIssueViaAPI(owner, wsID, priv, "条款核对")
	agentID := f.seedAgent(wsID, "m29-pr-worker")
	f.seedRunM29("run_m29pr", wsID, issuePriv, agentID, "review")
	f.seedRepoM29("repo-m29", wsID)
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO pr_ref (id, workspace_id, repo_id, run_id, number, url, head_sha, base_sha, review_state, merged)
		 VALUES ('pr_m29', $1, 'repo-m29', 'run_m29pr', 7,
		         'https://gitlab.example.com/grp/repo-m29/-/merge_requests/7', 'sha-head', 'sha-base', 'open', false)`,
		wsID); err != nil {
		t.Fatal(err)
	}
	// 无 run 归属的 PR（悬挂/游离证据）：没有项目可关联，维持空间级可读——
	// 钉住这个口径本身，避免未来误按"全部 404"收紧掉存量数据。
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO pr_ref (id, workspace_id, repo_id, run_id, number, url, head_sha, base_sha, review_state, merged)
		 VALUES ('pr_m29_free', $1, 'repo-m29', NULL, 8,
		         'https://gitlab.example.com/grp/repo-m29/-/merge_requests/8', 'sha-h8', 'sha-b8', 'open', false)`,
		wsID); err != nil {
		t.Fatal(err)
	}

	ghost := f.call("GET", "/api/v1/prs/nonexistent-pr", plebTok, wsID, nil)
	f.mustStatus(ghost, http.StatusNotFound)

	// --- 非成员：单条直读、diff、按 run 列表全部 404，且与不存在同形。
	for _, probe := range []struct{ method, path string }{
		{"GET", "/api/v1/prs/pr_m29"},
		{"GET", "/api/v1/prs/pr_m29/diff"},
		{"GET", "/api/v1/runs/run_m29pr/prs"},
	} {
		r := f.call(probe.method, probe.path, plebTok, wsID, nil)
		if r.Status != ghost.Status || r.Err == nil || ghost.Err == nil || r.Err.Code != ghost.Err.Code {
			t.Fatalf("%s %s = %d %+v, want ghost-shaped %d %+v",
				probe.method, probe.path, r.Status, r.Err, ghost.Status, ghost.Err)
		}
	}

	// --- 执行 agent 本人豁免（即使不是 project_member）：可见自己的 run 名下
	// PR；diff 通过可见性链后撞 capability 门（夹具无 vcs 客户端 = 501），
	// 说明拒绝发生在可见性之后而不是把 agent 当外人。
	rr := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(rr, http.StatusOK)
	agentTok := rr.Data["access_token"].(string)
	r := f.call("GET", "/api/v1/prs/pr_m29", agentTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/prs/pr_m29/diff", agentTok, wsID, nil)
	if r.Status != http.StatusNotImplemented || r.Err == nil || r.Err.Code != "capability_missing" {
		t.Fatalf("agent diff = %d %+v, want 501 capability_missing", r.Status, r.Err)
	}
	r = f.call("GET", "/api/v1/runs/run_m29pr/prs", agentTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 1 {
		t.Fatalf("agent pr list = %v", r.Data)
	}

	// --- 无 run 归属 PR：非成员可读（钉住现状口径）。
	r = f.call("GET", "/api/v1/prs/pr_m29_free", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)

	// --- 成员化后三条直读全部放行。
	add := f.call("POST", "/api/v1/projects/"+priv+"/members", owner, wsID,
		map[string]any{"member_type": "user", "member_id": plebID, "role": "member"})
	if add.Status != http.StatusCreated {
		t.Fatalf("add member = %d %+v", add.Status, add.Err)
	}
	r = f.call("GET", "/api/v1/prs/pr_m29", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["id"] != "pr_m29" {
		t.Fatalf("member pr read = %v", r.Data)
	}
	r = f.call("GET", "/api/v1/runs/run_m29pr/prs", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 1 {
		t.Fatalf("member run pr list = %v", r.Data)
	}
	r = f.call("GET", "/api/v1/prs/pr_m29/diff", plebTok, wsID, nil)
	if r.Status != http.StatusNotImplemented {
		t.Fatalf("member diff = %d %+v, want pass visibility then 501", r.Status, r.Err)
	}
}

// TestMison29MemberRoleAlias 钉死 PATCH 角色变更别名。
func TestMison29MemberRoleAlias(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("o29al@m29.cn", "m29al")
	plebTok := f.inviteAndLogin(owner, wsID, "p29al@m29.cn", "member")
	plebID := f.userIDByEmail("m29al", "p29al@m29.cn")
	priv := f.createProjectViaAPI(owner, wsID, "预算底稿", "budget", "private")

	add := f.call("POST", "/api/v1/projects/"+priv+"/members", owner, wsID,
		map[string]any{"member_type": "user", "member_id": plebID, "role": "member"})
	f.mustStatus(add, http.StatusCreated)

	// 普通成员无权改角色（Gate owner/admin 单点，与 POST/DELETE 同矩阵）。
	r := f.call("PATCH", "/api/v1/projects/"+priv+"/members/user/"+plebID, plebTok, wsID,
		map[string]any{"role": "owner"})
	f.mustStatus(r, http.StatusForbidden)

	// 角色变更：200，列表即时反映新角色。
	r = f.call("PATCH", "/api/v1/projects/"+priv+"/members/user/"+plebID, owner, wsID,
		map[string]any{"role": "readonly"})
	f.mustStatus(r, http.StatusOK)
	if r.Data["role"] != "readonly" {
		t.Fatalf("patch role = %v", r.Data)
	}
	lm := f.call("GET", "/api/v1/projects/"+priv+"/members", owner, wsID, nil)
	f.mustStatus(lm, http.StatusOK)
	for _, raw := range lm.Data["items"].([]any) {
		m := raw.(map[string]any)
		if m["member_id"] == plebID && m["role"] != "readonly" {
			t.Fatalf("member list after patch = %v", lm.Data["items"])
		}
	}

	// 同角色重放：200 且不产生新审计。
	before := countAuditVerb(f, wsID, "project_member.add")
	r = f.call("PATCH", "/api/v1/projects/"+priv+"/members/user/"+plebID, owner, wsID,
		map[string]any{"role": "readonly"})
	f.mustStatus(r, http.StatusOK)
	if after := countAuditVerb(f, wsID, "project_member.add"); after != before {
		t.Fatalf("replay patch wrote audit: %d -> %d", before, after)
	}

	// PATCH 不隐式建员：不存在的成员 404；非法 role/member_type 400。
	r = f.call("PATCH", "/api/v1/projects/"+priv+"/members/user/no-such-user", owner, wsID,
		map[string]any{"role": "member"})
	f.mustStatus(r, http.StatusNotFound)
	r = f.call("PATCH", "/api/v1/projects/"+priv+"/members/user/"+plebID, owner, wsID,
		map[string]any{"role": "superuser"})
	f.mustStatus(r, http.StatusBadRequest)
	r = f.call("PATCH", "/api/v1/projects/"+priv+"/members/robot/"+plebID, owner, wsID,
		map[string]any{"role": "member"})
	f.mustStatus(r, http.StatusBadRequest)

	// 实际角色变化留痕（previous_role 记旧值）。
	before = countAuditVerb(f, wsID, "project_member.add")
	r = f.call("PATCH", "/api/v1/projects/"+priv+"/members/user/"+plebID, owner, wsID,
		map[string]any{"role": "member"})
	f.mustStatus(r, http.StatusOK)
	if after := countAuditVerb(f, wsID, "project_member.add"); after != before+1 {
		t.Fatalf("role change audit: %d -> %d, want +1", before, after)
	}
}

// TestMison29OwnerTransferBypass 钉死 owner 转让的即时性：旧 owner 降级后
// 立即失去空间级例外（对其他人的私有项目 404），但对本人参与的私有项目仍
// 按 project_member 可读；新 owner 全量可见。
func TestMison29OwnerTransferBypass(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("o29tr@m29.cn", "m29tr")
	memberTok := f.inviteAndLogin(owner, wsID, "m29tr@m29.cn", "member")
	memberID := f.userIDByEmail("m29tr", "m29tr@m29.cn")
	ownerID := f.userIDByEmail("m29tr", "o29tr@m29.cn")

	// member 建私有项目（建项目者自动入表 owner 成员）。
	privM := f.createProjectViaAPI(memberTok, wsID, "个人薪酬", "comp", "private")
	// 旧 owner 自己的私有项目（transfer 后本人仍按成员可读）。
	privO := f.createProjectViaAPI(owner, wsID, "只有我看见", "mine", "private")

	// 转让前：workspace owner 对任何私有项目有治理例外。
	r := f.call("GET", "/api/v1/projects/"+privM, owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)

	// owner 提升 member 为 owner，再把自己降为 member（两个 owner 并存时允许）。
	r = f.call("PATCH", "/api/v1/workspaces/"+wsID+"/members/"+memberID, owner, wsID,
		map[string]any{"role": "owner"})
	f.mustStatus(r, http.StatusOK)
	r = f.call("PATCH", "/api/v1/workspaces/"+wsID+"/members/"+ownerID, owner, wsID,
		map[string]any{"role": "member"})
	f.mustStatus(r, http.StatusOK)

	// --- 负向：旧 owner 立即失去对其他成员私有项目的读权限（同 token 即失效，
	// 无需等 token 过期；membership 每请求回源）。
	ghost := f.call("GET", "/api/v1/projects/nonexistent-id", owner, wsID, nil)
	r = f.call("GET", "/api/v1/projects/"+privM, owner, wsID, nil)
	if r.Status != ghost.Status || r.Err == nil || ghost.Err == nil || r.Err.Code != ghost.Err.Code {
		t.Fatalf("ex-owner read others' private = %d %+v, want ghost-shaped 404", r.Status, r.Err)
	}
	// 私有项目的 issue 同样即时收窄。
	issueM := f.createIssueViaAPI(memberTok, wsID, privM, "定薪调整")
	r = f.call("GET", "/api/v1/issues/"+issueM, owner, wsID, nil)
	f.mustStatus(r, http.StatusNotFound)
	// 列表与看板也即时收窄。
	lr := f.call("GET", "/api/v1/projects", owner, wsID, nil)
	f.mustStatus(lr, http.StatusOK)
	for _, raw := range lr.Data["items"].([]any) {
		if raw.(map[string]any)["id"] == privM {
			t.Fatal("privM leaked to ex-owner after transfer")
		}
	}

	// --- 正向：新 owner 治理例外完整（含旧 owner 的私有项目）。
	r = f.call("GET", "/api/v1/projects/"+privO, memberTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/projects/"+privM, memberTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)

	// --- 正向：旧 owner 对自己入表的私有项目仍按成员可读。
	r = f.call("GET", "/api/v1/projects/"+privO, owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
}
