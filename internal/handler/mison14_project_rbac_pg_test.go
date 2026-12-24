package handler_test

// MISON-14（M5-A）REST 端到端验收：私有项目 RBAC。
// 钉死：合法/非法权限矩阵（成员可读、非成员被拒且与不存在同形 404、
// 成员管理仅 workspace owner/admin、repo 绑定/解绑幂等、跨空间不可见）、
// run 涉及仓库的 project_repo/agent_reach_policy 交汇放行，以及审计留痕。

import (
	"context"
	"net/http"
	"testing"

	"github.com/superade/superade/internal/store/sqlc"
)

func (f *fixture) createProjectViaAPI(access, wsID, name, slug, visibility string) string {
	f.t.Helper()
	body := map[string]any{"name": name, "slug": slug}
	if visibility != "" {
		body["visibility"] = visibility
	}
	r := f.call("POST", "/api/v1/projects", access, wsID, body)
	f.mustStatus(r, http.StatusCreated)
	return r.Data["id"].(string)
}

func (f *fixture) createIssueViaAPI(access, wsID, projectID, title string) string {
	f.t.Helper()
	r := f.call("POST", "/api/v1/issues", access, wsID, map[string]any{
		"project_id": projectID, "title": title, "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	return r.Data["id"].(string)
}

func (f *fixture) seedRepoRow(id string) {
	f.t.Helper()
	_, err := f.pool.Exec(context.Background(),
		`INSERT INTO repo (id, workspace_id, host_kind, external_id, clone_url, default_branch)
		 VALUES ($1, (SELECT id FROM workspace WHERE slug='rbac'), 'gitlab', $2, $3, 'main')`,
		id, "grp/"+id, "https://gitlab.example.com/grp/"+id+".git")
	if err != nil {
		f.t.Fatalf("seed repo: %v", err)
	}
}

// TestMison14PrivateProjectMatrix 覆盖成员/仓库端点的完整权限矩阵。
func TestMison14PrivateProjectMatrix(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("own@m14.cn", "rbac")
	plebTok := f.inviteAndLogin(owner, wsID, "pleb@m14.cn", "member")

	// 拿 pleb 的 user id。
	var plebID string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT u.id FROM users u JOIN membership m ON m.user_id=u.id
		 JOIN workspace w ON w.id=m.workspace_id WHERE w.slug='rbac' AND u.email='pleb@m14.cn'`).Scan(&plebID); err != nil {
		t.Fatal(err)
	}

	priv := f.createProjectViaAPI(owner, wsID, "薪资核算", "payroll", "private")
	pub := f.createProjectViaAPI(owner, wsID, "公开看板", "kanban", "workspace")
	issuePriv := f.createIssueViaAPI(owner, wsID, priv, "月度核算")
	issuePub := f.createIssueViaAPI(owner, wsID, pub, "看板整理")
	_ = issuePub

	// --- 非成员读取全部按不存在处理，且与真不存在同形（同状态同 code）。
	ghost := f.call("GET", "/api/v1/projects/nonexistent-id", plebTok, wsID, nil)
	f.mustStatus(ghost, http.StatusNotFound)
	if r := f.call("PATCH", "/api/v1/projects/"+priv, plebTok, wsID, map[string]any{"name": "改名劫持"}); r.Status != ghost.Status ||
		r.Err == nil || ghost.Err == nil || r.Err.Code != ghost.Err.Code {
		t.Fatalf("PATCH private project = %d %+v, want ghost-shaped 404", r.Status, r.Err)
	}
	for _, probe := range []struct{ method, path string }{
		{"GET", "/api/v1/projects/" + priv},
		{"GET", "/api/v1/projects/" + priv + "/members"},
		{"GET", "/api/v1/projects/" + priv + "/repos"},
		{"GET", "/api/v1/issues/" + issuePriv},
	} {
		r := f.call(probe.method, probe.path, plebTok, wsID, nil)
		if r.Status != ghost.Status || r.Err == nil || ghost.Err == nil || r.Err.Code != ghost.Err.Code {
			t.Fatalf("%s %s = %d %+v, want same shape as ghost %d %+v",
				probe.method, probe.path, r.Status, r.Err, ghost.Status, ghost.Err)
		}
	}
	// DELETE issue 是 owner/admin 专属动词：member 先吃 Gate 403（矩阵如此，与可见性无关）。
	if r := f.call("DELETE", "/api/v1/issues/"+issuePriv, plebTok, wsID, nil); r.Status != http.StatusForbidden {
		t.Fatalf("pleb delete private issue = %d, want 403", r.Status)
	}

	// --- 列表不可见（私有项目与其 issue 从 pleb 的列表里消失）。
	lr := f.call("GET", "/api/v1/projects", plebTok, wsID, nil)
	f.mustStatus(lr, http.StatusOK)
	for _, raw := range lr.Data["items"].([]any) {
		if raw.(map[string]any)["id"] == priv {
			t.Fatal("private project leaked in list")
		}
	}
	lr = f.call("GET", "/api/v1/issues", plebTok, wsID, nil)
	f.mustStatus(lr, http.StatusOK)
	for _, raw := range lr.Data["items"].([]any) {
		if raw.(map[string]any)["id"] == issuePriv {
			t.Fatal("private issue leaked in list")
		}
	}

	// --- 成员管理仅 workspace owner/admin。
	r := f.call("POST", "/api/v1/projects/"+priv+"/members", plebTok, wsID,
		map[string]any{"member_type": "user", "member_id": plebID, "role": "member"})
	f.mustStatus(r, http.StatusForbidden)

	add := f.call("POST", "/api/v1/projects/"+priv+"/members", owner, wsID,
		map[string]any{"member_type": "user", "member_id": plebID, "role": "member"})
	if add.Status != http.StatusCreated {
		t.Fatalf("add member = %d %+v", add.Status, add.Err)
	}
	// 幂等重放：同角色再加 = 200，成员表仍只有一行。
	replay := f.call("POST", "/api/v1/projects/"+priv+"/members", owner, wsID,
		map[string]any{"member_type": "user", "member_id": plebID, "role": "member"})
	f.mustStatus(replay, http.StatusOK)

	// 建项目时 owner 自动入表 + pleb = 2 行。
	lm := f.call("GET", "/api/v1/projects/"+priv+"/members", owner, wsID, nil)
	f.mustStatus(lm, http.StatusOK)
	if len(lm.Data["items"].([]any)) != 2 {
		t.Fatalf("members = %v, want 2", lm.Data["items"])
	}

	// --- 成员化后可读；非法参数 400；空间外成员 400/404。
	r = f.call("GET", "/api/v1/projects/"+priv, plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/issues/"+issuePriv, plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/projects/"+priv+"/members", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)

	r = f.call("POST", "/api/v1/projects/"+priv+"/members", owner, wsID,
		map[string]any{"member_type": "robot", "member_id": "x", "role": "member"})
	f.mustStatus(r, http.StatusBadRequest)
	r = f.call("POST", "/api/v1/projects/"+priv+"/members", owner, wsID,
		map[string]any{"member_type": "user", "member_id": "no-such-user", "role": "member"})
	f.mustStatus(r, http.StatusNotFound)

	// --- 移除成员后再度不可见。
	rm := f.call("DELETE", "/api/v1/projects/"+priv+"/members/user/"+plebID, owner, wsID, nil)
	f.mustStatus(rm, http.StatusOK)
	if rm.Data["removed"] != true {
		t.Fatalf("removed = %v", rm.Data)
	}
	rm2 := f.call("DELETE", "/api/v1/projects/"+priv+"/members/user/"+plebID, owner, wsID, nil)
	f.mustStatus(rm2, http.StatusOK)
	if rm2.Data["removed"] != false {
		t.Fatal("replay remove must be no-op")
	}
	r = f.call("GET", "/api/v1/projects/"+priv, plebTok, wsID, nil)
	f.mustStatus(r, http.StatusNotFound)

	// --- repo 绑定/解绑（幂等）与私有项目非成员不可见。
	f.seedRepoRow("repo-m14-a")
	f.seedRepoRow("repo-m14-b")
	bind := f.call("POST", "/api/v1/projects/"+priv+"/repos", owner, wsID, map[string]any{"repo_id": "repo-m14-a"})
	if bind.Status != http.StatusCreated {
		t.Fatalf("bind = %d %+v", bind.Status, bind.Err)
	}
	rebind := f.call("POST", "/api/v1/projects/"+priv+"/repos", owner, wsID, map[string]any{"repo_id": "repo-m14-a"})
	f.mustStatus(rebind, http.StatusOK)
	lr = f.call("GET", "/api/v1/projects/"+priv+"/repos", owner, wsID, nil)
	f.mustStatus(lr, http.StatusOK)
	if len(lr.Data["items"].([]any)) != 1 {
		t.Fatalf("repos = %v, want 1", lr.Data["items"])
	}
	// 普通成员即使对可见 workspace 项目也不能绑定仓库（owner/admin 专属）。
	r = f.call("POST", "/api/v1/projects/"+pub+"/repos", plebTok, wsID, map[string]any{"repo_id": "repo-m14-b"})
	f.mustStatus(r, http.StatusForbidden)
	// 不存在的仓库 404。
	r = f.call("POST", "/api/v1/projects/"+priv+"/repos", owner, wsID, map[string]any{"repo_id": "repo-ghost"})
	f.mustStatus(r, http.StatusNotFound)
	// 解绑 + 幂等。
	un := f.call("DELETE", "/api/v1/projects/"+priv+"/repos/repo-m14-a", owner, wsID, nil)
	f.mustStatus(un, http.StatusOK)
	if un.Data["unbound"] != true {
		t.Fatal("unbound should be true")
	}
	un2 := f.call("DELETE", "/api/v1/projects/"+priv+"/repos/repo-m14-a", owner, wsID, nil)
	f.mustStatus(un2, http.StatusOK)
	if un2.Data["unbound"] != false {
		t.Fatal("re-unbind should be no-op")
	}
	// 私有项目非成员（pleb）再次读不到仓库绑定。
	r = f.call("GET", "/api/v1/projects/"+priv+"/repos", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusNotFound)

	// --- 跨空间不可见：同 owner 的第二空间里查不到第一空间的私有项目。
	r = f.call("POST", "/api/v1/workspaces", owner, "", map[string]any{"slug": "rbac2", "name": "B"})
	f.mustStatus(r, http.StatusCreated)
	ws2 := r.Data["workspace_id"].(string)
	r = f.call("GET", "/api/v1/projects/"+priv, owner, ws2, nil)
	f.mustStatus(r, http.StatusNotFound)
	r = f.call("GET", "/api/v1/projects/"+priv+"/members", owner, ws2, nil)
	f.mustStatus(r, http.StatusNotFound)

	// --- 审计留痕且链自洽。
	if _, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain verify: %v", err)
	}
	events, err := f.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{
		WorkspaceID: wsID, Seq: 0, Limit: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	verbCount := map[string]int{}
	for _, e := range events {
		verbCount[e.Verb]++
	}
	// 两个项目各自动加 owner（×2）+ 显式加 pleb（重放不再计）。
	for verb, want := range map[string]int{
		"project_member.add":    3,
		"project_member.remove": 1,
		"project_repo.bind":     1,
		"project_repo.unbind":   1,
	} {
		if verbCount[verb] != want {
			t.Fatalf("audit verb %s count = %d, want %d (all=%v)", verb, verbCount[verb], want, verbCount)
		}
	}
	// 私有项目本体对 pleb 的读探测不产生审计（读不收口进链）。
	for _, e := range events {
		if e.Verb == "project_member.add" && e.ObjectType != "project_member" {
			t.Fatalf("member audit object = %s", e.ObjectType)
		}
	}
}

// TestMison14RunRepoReach 走 REST 钉死 run 涉及仓库的交汇校验。
func TestMison14RunRepoReach(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("own2@m14.cn", "rbac")
	priv := f.createProjectViaAPI(owner, wsID, "档案柜", "archive", "private")
	f.seedRepoRow("repo-y1")
	f.seedRepoRow("repo-y2")
	r := f.call("POST", "/api/v1/projects/"+priv+"/repos", owner, wsID, map[string]any{"repo_id": "repo-y1"})
	if r.Status != http.StatusCreated {
		t.Fatalf("bind: %d %+v", r.Status, r.Err)
	}
	issueID := f.createIssueViaAPI(owner, wsID, priv, "整理档案")

	// agent 入项目成员（平台规定：私有项目作业需显式成员身份）。
	agentID := f.seedAgent(wsID, "worker-m14")
	rr := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(rr, http.StatusOK)
	agentTok := rr.Data["access_token"].(string)

	add := f.call("POST", "/api/v1/projects/"+priv+"/members", owner, wsID,
		map[string]any{"member_type": "agent", "member_id": agentID, "role": "member"})
	if add.Status != http.StatusCreated {
		t.Fatalf("add agent member: %d %+v", add.Status, add.Err)
	}
	// runtime 行（注册走 REST 需要 daemon 握手，这里直接落库做夹具）。
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO runtime (id, workspace_id, name, status)
		 VALUES ('rt-m14', (SELECT id FROM workspace WHERE slug='rbac'), 'rt-m14', 'online')`); err != nil {
		t.Fatal(err)
	}

	r = f.call("POST", "/api/v1/runs", owner, wsID, map[string]any{
		"issue_id": issueID, "agent_id": agentID,
	})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)

	// 非成员视角（这里用第二个空间的 owner 等价 outsider 已在上个测试覆盖，
	// 补一条 agent token 读别人 issue 的负向：新 agent 不入成员）。
	otherAgent := f.seedAgent(wsID, "nosuch-work")
	rr = f.call("POST", "/api/v1/agents/"+otherAgent+"/tokens", owner, "", map[string]any{})
	f.mustStatus(rr, http.StatusOK)
	otherTok := rr.Data["access_token"].(string)
	r = f.call("GET", "/api/v1/runs/"+runID, otherTok, wsID, nil)
	f.mustStatus(r, http.StatusNotFound)

	// 登记未绑定仓库 => 403 repo_not_in_project。
	r = f.call("POST", "/api/v1/runs/"+runID+"/pr", agentTok, wsID, map[string]any{
		"url": "https://gitlab.example.com/grp/repo-y2/-/merge_requests/3", "head_sha": "sha-y2",
		"repo_id": "repo-y2",
	})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "repo_not_in_project" {
		t.Fatalf("unbound register = %+v", r.Err)
	}

	// 绑定仓库但 agent 无 reach 授权 => 403 repo_reach_denied。
	r = f.call("POST", "/api/v1/runs/"+runID+"/pr", agentTok, wsID, map[string]any{
		"url": "https://gitlab.example.com/grp/repo-y1/-/merge_requests/3", "head_sha": "sha-y1",
		"repo_id": "repo-y1",
	})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "repo_reach_denied" {
		t.Fatalf("no-grant register = %+v", r.Err)
	}

	// 补 reach 授权后放行（同仓库再登记即成功）。
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO agent_reach_policy (id, workspace_id, agent_id, repo_id, env_scope, allow_commands, deny_commands)
		 VALUES ('rp-m14', (SELECT id FROM workspace WHERE slug='rbac'), $1, 'repo-y1', NULL, '{}', '{}')`,
		agentID); err != nil {
		t.Fatal(err)
	}
	r = f.call("POST", "/api/v1/runs/"+runID+"/pr", agentTok, wsID, map[string]any{
		"url": "https://gitlab.example.com/grp/repo-y1/-/merge_requests/3", "head_sha": "sha-y1",
		"repo_id": "repo-y1",
	})
	if r.Status != http.StatusCreated && r.Status != http.StatusOK {
		t.Fatalf("granted register = %d %+v", r.Status, r.Err)
	}

	// 项目成员/仓库端点对 agent token 的写拒绝（user-only 由服务端强制）。
	r = f.call("POST", "/api/v1/projects/"+priv+"/repos", otherTok, wsID, map[string]any{"repo_id": "repo-y2"})
	f.mustStatus(r, http.StatusForbidden)
	// 审计链自洽 + project_repo.bind 只有一条（agent 的补授权放行不算绑定）。
	if _, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain: %v", err)
	}
	events, _ := f.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 1000})
	n := 0
	for _, e := range events {
		if e.Verb == "project_repo.bind" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("project_repo.bind count = %d, want 1", n)
	}
}
