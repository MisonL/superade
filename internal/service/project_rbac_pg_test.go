package service

// MISON-14（M5-A）服务层验收：私有项目 RBAC 完整。
// 覆盖 issue 验收矩阵：成员可读、非成员被拒（404 不泄露存在性）、
// 成员管理仅 workspace owner/admin、repo 绑定/解绑幂等、
// run 涉及仓库与 project_repo/agent_reach_policy 的交汇放行，以及每写审计留痕。

import (
	"context"
	"testing"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

func (h *harness) seedUser(id string) authz.Subject {
	h.t.Helper()
	ctx := context.Background()
	if _, err := h.q.CreateUser(ctx, sqlc.CreateUserParams{ID: id, Email: id + "@rbac.invalid", Name: id}); err != nil {
		if !isUniqueViolation(err) {
			h.t.Fatalf("create user %s: %v", id, err)
		}
	}
	if _, err := h.q.CreateMembership(ctx, sqlc.CreateMembershipParams{
		ID: ids.New(), WorkspaceID: h.ws, UserID: id, Role: "member",
	}); err != nil && !isUniqueViolation(err) {
		h.t.Fatalf("create membership %s: %v", id, err)
	}
	return authz.Subject{ActorType: string(domain.ActorUser), ActorID: id, WorkspaceID: h.ws, ExplicitRole: "member"}
}

func (h *harness) seedRepo(id string) sqlc.Repo {
	h.t.Helper()
	r, err := h.q.CreateRepo(context.Background(), sqlc.CreateRepoParams{
		ID: id, WorkspaceID: h.ws, HostKind: "gitlab", ExternalID: "grp/" + id,
		CloneUrl: "https://gitlab.example.com/grp/" + id + ".git", DefaultBranch: "main",
		EvidenceTrusted: true,
	})
	if err != nil {
		h.t.Fatalf("create repo %s: %v", id, err)
	}
	return r
}

func (h *harness) grantAgentRepo(agentID, repoID string) {
	h.t.Helper()
	_, err := h.pool.Exec(context.Background(),
		`INSERT INTO agent_reach_policy (id, workspace_id, agent_id, repo_id, env_scope, allow_commands, deny_commands)
		 VALUES ($1,$2,$3,$4,NULL,'{}','{}')`, ids.New(), h.ws, agentID, repoID)
	if err != nil {
		h.t.Fatalf("grant reach: %v", err)
	}
}

// ---------------------------------------------------------------- 成员管理

func TestProjectMemberManagement(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pleb := h.seedUser("pleb-1")

	p, err := h.svc.CreateProject(ctx, h.user, "CRM 私有", "crm-priv", "private")
	if err != nil {
		t.Fatalf("create private project: %v", err)
	}
	// 建项目者自动成为 project owner 成员（否则普通成员建 private 会自锁）。
	members, err := h.svc.ListProjectMembers(ctx, h.user, p.ID)
	if err != nil {
		t.Fatalf("list members: %v", err)
	}
	if len(members) != 1 || members[0].MemberID != h.user.ActorID || members[0].Role != "owner" {
		t.Fatalf("auto-owner members = %+v", members)
	}

	// 非成员普通用户：读不到成员列表（私有项目不可见，404）。
	if se := mustSvcErr(t, runErr(h.svc.ListProjectMembers(ctx, pleb, p.ID))); se.Status != 404 {
		t.Fatalf("pleb list members = %d, want 404", se.Status)
	}

	// owner/admin 加成员（user 与 agent 各一）。
	pm, created, err := h.svc.AddProjectMember(ctx, h.user, p.ID, "user", pleb.ActorID, "member")
	if err != nil || !created || pm.Role != "member" {
		t.Fatalf("add user member: %+v created=%v err=%v", pm, created, err)
	}
	if _, _, err := h.svc.AddProjectMember(ctx, h.admin, p.ID, "agent", "agent-1", "readonly"); err != nil {
		t.Fatalf("add agent member by admin: %v", err)
	}

	// 重复加同一成员（同角色）= 幂等重放，不再产生审计。
	before := len(h.events(h.ws))
	if _, created, err := h.svc.AddProjectMember(ctx, h.user, p.ID, "user", pleb.ActorID, "member"); err != nil || created {
		t.Fatalf("replay add: created=%v err=%v", created, err)
	}
	if len(h.events(h.ws)) != before {
		t.Fatal("replay must not append audit")
	}
	// 角色变化按 add 语义再留痕一次。
	if _, _, err := h.svc.AddProjectMember(ctx, h.user, p.ID, "user", pleb.ActorID, "owner"); err != nil {
		t.Fatalf("role update: %v", err)
	}
	if n := countVerb(h.events(h.ws), "project_member.add"); n != 4 {
		t.Fatalf("project_member.add count = %d, want 4 (owner auto + pleb + agent-1 + role change)", n)
	}

	// 普通成员不能管理成员（Gate 仅 workspace owner/admin）。
	if _, _, aerr := h.svc.AddProjectMember(ctx, pleb, p.ID, "user", pleb.ActorID, "member"); true {
		if se := mustSvcErr(t, aerr); se.Status != 403 {
			t.Fatalf("pleb add member = %d, want 403", se.Status)
		}
	}
	if se := mustSvcErr(t, runErr(h.svc.RemoveProjectMember(ctx, pleb, p.ID, "user", "pleb-1"))); se.Status != 403 {
		t.Fatalf("pleb remove member = %d, want 403", se.Status)
	}

	// 参数校验与对象存在性。
	if _, _, aerr := h.svc.AddProjectMember(ctx, h.user, p.ID, "robot", "x", "member"); true {
		if se := mustSvcErr(t, aerr); se.Code != "invalid_member_type" {
			t.Fatalf("bad member_type = %+v", se)
		}
	}
	if _, _, aerr := h.svc.AddProjectMember(ctx, h.user, p.ID, "user", pleb.ActorID, "superuser"); true {
		if se := mustSvcErr(t, aerr); se.Code != "invalid_member_role" {
			t.Fatalf("bad role = %+v", se)
		}
	}
	if _, _, aerr := h.svc.AddProjectMember(ctx, h.user, p.ID, "user", "ghost-user", "member"); true {
		if se := mustSvcErr(t, aerr); se.Status != 404 {
			t.Fatalf("unknown user = %d, want 404", se.Status)
		}
	}
	// 空间内不存在的 user id 不可加为成员（membership 校验兜底）。
	if _, _, aerr := h.svc.AddProjectMember(ctx, h.user, p.ID, "user", "user-outside", "member"); true {
		if se := mustSvcErr(t, aerr); se.Status != 404 {
			t.Fatalf("ghost membership user = %d, want 404", se.Status)
		}
	}

	// 移除成员 + 幂等。
	if removed, err := h.svc.RemoveProjectMember(ctx, h.user, p.ID, "agent", "agent-1"); err != nil || !removed {
		t.Fatalf("remove agent: %v %v", removed, err)
	}
	if removed, err := h.svc.RemoveProjectMember(ctx, h.user, p.ID, "agent", "agent-1"); err != nil || removed {
		t.Fatalf("replay remove: removed=%v err=%v", removed, err)
	}
	if n := countVerb(h.events(h.ws), "project_member.remove"); n != 1 {
		t.Fatalf("project_member.remove count = %d, want 1", n)
	}
	// 移除后 pleb 再度不可见。
	if _, err := h.svc.RemoveProjectMember(ctx, h.user, p.ID, "user", pleb.ActorID); err != nil {
		t.Fatalf("remove pleb: %v", err)
	}
	if _, err := h.svc.ListProjectMembers(ctx, pleb, p.ID); err == nil {
		t.Fatal("removed member must not list members anymore")
	}
}

// ---------------------------------------------------------------- 仓库绑定

func TestProjectRepoBinding(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pleb := h.seedUser("pleb-repo")
	p := h.project()
	r1 := h.seedRepo("repo-r1")
	r2 := h.seedRepo("repo-r2")

	created, err := h.svc.BindProjectRepo(ctx, h.user, p.ID, r1.ID)
	if err != nil || !created {
		t.Fatalf("bind r1: %v %v", created, err)
	}
	// 幂等：重复绑定不报错、不重复审计。
	eventsBefore := len(h.events(h.ws))
	if created, err := h.svc.BindProjectRepo(ctx, h.user, p.ID, r1.ID); err != nil || created {
		t.Fatalf("rebind r1: created=%v err=%v", created, err)
	}
	if len(h.events(h.ws)) != eventsBefore {
		t.Fatal("rebind must not append audit")
	}
	if created, err := h.svc.BindProjectRepo(ctx, h.admin, p.ID, r2.ID); err != nil || !created {
		t.Fatalf("bind r2: %v %v", created, err)
	}
	repos, err := h.svc.ListProjectRepos(ctx, h.user, p.ID)
	if err != nil || len(repos) != 2 {
		t.Fatalf("list repos = %+v err=%v", repos, err)
	}

	// 普通成员不可绑定/解绑（owner/admin 专属）。
	if se := mustSvcErr(t, runErr(h.svc.BindProjectRepo(ctx, pleb, p.ID, r1.ID))); se.Status != 403 {
		t.Fatalf("pleb bind = %d, want 403", se.Status)
	}
	// 不存在的仓库 404。
	if se := mustSvcErr(t, runErr(h.svc.BindProjectRepo(ctx, h.user, p.ID, "repo-ghost"))); se.Status != 404 {
		t.Fatalf("bind ghost repo = %d, want 404", se.Status)
	}
	// 解绑 + 幂等解绑。
	if removed, err := h.svc.UnbindProjectRepo(ctx, h.user, p.ID, r1.ID); err != nil || !removed {
		t.Fatalf("unbind r1: %v %v", removed, err)
	}
	if removed, err := h.svc.UnbindProjectRepo(ctx, h.user, p.ID, r1.ID); err != nil || removed {
		t.Fatalf("re-unbind r1: removed=%v err=%v", removed, err)
	}
	if n := countVerb(h.events(h.ws), "project_repo.bind"); n != 2 {
		t.Fatalf("bind audit count = %d, want 2", n)
	}
	if n := countVerb(h.events(h.ws), "project_repo.unbind"); n != 1 {
		t.Fatalf("unbind audit count = %d, want 1", n)
	}

	// 私有项目：非成员连绑定关系都读不到（404，不泄露存在性）。
	priv, err := h.svc.CreateProject(ctx, h.user, "私有档案", "priv-repo", "private")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.BindProjectRepo(ctx, h.user, priv.ID, r2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.ListProjectRepos(ctx, pleb, priv.ID); err == nil {
		t.Fatal("pleb must not see repos of private project")
	}
	if _, err := h.svc.BindProjectRepo(ctx, pleb, priv.ID, r2.ID); err == nil {
		t.Fatal("pleb must not bind repos on private project")
	}
}

// ------------------------------------------------- 私有项目读取收紧（正负向）

func TestPrivateProjectReadHardening(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pleb := h.seedUser("pleb-read")

	priv, err := h.svc.CreateProject(ctx, h.user, "薪资核算", "payroll", "private")
	if err != nil {
		t.Fatal(err)
	}
	pub := h.project()
	issPriv := h.issue(h.user, priv.ID)
	issPub := h.issue(h.user, pub.ID)
	_ = issPub

	// issue→run 链（run 由 agent-1 执行；agent-1 还不是项目成员）。
	run, _ := h.enqueue(h.user, issPriv.ID, "agent-1")

	// --- 非成员：全部按不存在处理，且与"真不存在"同状态同 code（不泄露存在性）。
	ghost := mustSvcErr(t, runErr(h.svc.GetIssue(ctx, pleb, "iss_ghost")))
	assertDenied := func(what string, err error) {
		t.Helper()
		se := mustSvcErr(t, err)
		if se.Status != ghost.Status || se.Code != ghost.Code {
			t.Fatalf("%s denied as %+v, want same shape as not-found %v", what, se, ghost)
		}
	}
	assertDenied("GetProject", func() error { _, e := h.svc.GetProject(ctx, pleb, priv.ID); return e }())
	assertDenied("GetIssue", func() error { _, e := h.svc.GetIssue(ctx, pleb, issPriv.ID); return e }())
	assertDenied("GetRun", func() error { _, e := h.svc.GetRun(ctx, pleb, run.ID); return e }())
	assertDenied("UpdateIssue", func() error {
		_, e := h.svc.UpdateIssue(ctx, pleb, issPriv.ID, CreateIssueInput{Title: "劫持"})
		return e
	}())
	// DeleteIssue 是 owner/admin 专属动词：普通成员先被 Gate 拒（403），
	// 与可见性无关（矩阵里写死，见 authz/gate.go）。
	if se := mustSvcErr(t, runErr(h.svc.DeleteIssue(ctx, pleb, issPriv.ID))); se.Status != 403 {
		t.Fatalf("pleb delete issue = %d, want 403 (role matrix)", se.Status)
	}
	assertDenied("SetIssueStatus", func() error {
		_, e := h.svc.SetIssueStatus(ctx, pleb, issPriv.ID, "in_progress", "x")
		return e
	}())
	assertDenied("AssignIssue", func() error {
		_, e := h.svc.AssignIssue(ctx, pleb, issPriv.ID, AssigneeInput{Type: "agent", ID: "agent-2"}, "")
		return e
	}())
	assertDenied("EnqueueRun", func() error {
		_, e := h.svc.EnqueueRun(ctx, pleb, EnqueueInput{IssueID: issPriv.ID, AgentID: "agent-1", IdempotencyKey: ids.New()})
		return e
	}())
	assertDenied("CreateComment", func() error {
		_, e := h.svc.CreateComment(ctx, pleb, CreateCommentInput{IssueID: issPriv.ID, Content: "窥探"})
		return e
	}())

	// 列表侧：非成员看不到私有项目、其 issue 与其 run。
	projects, err := h.svc.ListProjects(ctx, pleb, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		if p.ID == priv.ID {
			t.Fatal("private project leaked into pleb list")
		}
	}
	issues, err := h.svc.ListIssues(ctx, pleb, "", "", "", "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range issues {
		if i.ID == issPriv.ID {
			t.Fatal("private-project issue leaked into pleb list")
		}
	}
	runs, err := h.svc.ListRuns(ctx, pleb, ListRunsInput{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.ID == run.ID {
			t.Fatal("private-project run leaked into pleb list")
		}
	}

	// 评论链：owner 发评论；非成员读不到该评论与其 trigger 结果。
	cm, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{IssueID: issPriv.ID, Content: "内部结论"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.GetComment(ctx, pleb, cm.Comment.ID); err == nil {
		t.Fatal("pleb must not read comment of private issue")
	}
	if _, err := h.svc.ListComments(ctx, pleb, issPriv.ID, "", 50, 0); err == nil {
		t.Fatal("pleb must not list comments of private issue")
	}
	if _, err := h.svc.ListTriggerOutcomesByComment(ctx, pleb, cm.Comment.ID); err == nil {
		t.Fatal("pleb must not read trigger outcomes of private comment")
	}
	if _, err := h.svc.PreviewCommentTriggers(ctx, pleb, issPriv.ID, PreviewInput{Intent: "notify"}); err == nil {
		t.Fatal("pleb must not preview triggers on private issue")
	}

	// --- workspace owner/admin 例外：可读写全量；system 同理（内部作业）。
	if _, err := h.svc.GetProject(ctx, h.admin, priv.ID); err != nil {
		t.Fatalf("admin exception read: %v", err)
	}
	if _, err := h.svc.GetIssue(ctx, h.admin, issPriv.ID); err != nil {
		t.Fatalf("admin exception issue: %v", err)
	}
	if _, err := h.svc.GetRun(ctx, h.admin, run.ID); err != nil {
		t.Fatalf("admin exception run: %v", err)
	}
	sys := authz.Subject{ActorType: string(domain.ActorSys), ActorID: "cron", WorkspaceID: h.ws}
	if _, err := h.svc.GetProject(ctx, sys, priv.ID); err != nil {
		t.Fatalf("system read: %v", err)
	}

	// --- 成员化后可读（含评论/列表），移除后再度不可见。
	if _, _, err := h.svc.AddProjectMember(ctx, h.user, priv.ID, "user", pleb.ActorID, "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.GetProject(ctx, pleb, priv.ID); err != nil {
		t.Fatalf("member read project: %v", err)
	}
	if _, err := h.svc.GetIssue(ctx, pleb, issPriv.ID); err != nil {
		t.Fatalf("member read issue: %v", err)
	}
	if _, err := h.svc.GetComment(ctx, pleb, cm.Comment.ID); err != nil {
		t.Fatalf("member read comment: %v", err)
	}
	projects, err = h.svc.ListProjects(ctx, pleb, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range projects {
		if p.ID == priv.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("member list must include private project")
	}
	if _, err := h.svc.RemoveProjectMember(ctx, h.user, priv.ID, "user", pleb.ActorID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.GetIssue(ctx, pleb, issPriv.ID); err == nil {
		t.Fatal("removed member must lose access again")
	}

	// --- agent 可见性：自己的 run 豁免；私有项目的 issue 需要项目成员身份。
	if _, err := h.svc.GetRun(ctx, h.agent1, run.ID); err != nil {
		t.Fatalf("agent own run read: %v", err)
	}
	if _, err := h.svc.GetIssue(ctx, h.agent1, issPriv.ID); err == nil {
		t.Fatal("agent without membership must not read private issue")
	}
	if _, _, err := h.svc.AddProjectMember(ctx, h.user, priv.ID, "agent", "agent-1", "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.GetIssue(ctx, h.agent1, issPriv.ID); err != nil {
		t.Fatalf("agent member read issue: %v", err)
	}
	if _, err := h.svc.GetRun(ctx, h.agent2, run.ID); err == nil {
		t.Fatal("foreign agent must not see private-project run")
	}
	rs, err := h.svc.ListRuns(ctx, h.agent1, ListRunsInput{})
	if err != nil {
		t.Fatal(err)
	}
	foundSelf := false
	for _, r := range rs {
		if r.ID == run.ID {
			foundSelf = true
		}
	}
	if !foundSelf {
		t.Fatal("agent1 list must include own run")
	}

	// --- 软删的私有项目保持 private 约束：删项目不会把历史 issue 反向暴露给非成员。
	if _, err := h.svc.DeleteProject(ctx, h.user, priv.ID); err != nil {
		t.Fatalf("delete private project: %v", err)
	}
	if _, err := h.svc.GetIssue(ctx, pleb, issPriv.ID); err == nil {
		t.Fatal("issue of deleted private project must stay invisible to non-member")
	}
	if _, err := h.svc.GetIssue(ctx, h.admin, issPriv.ID); err != nil {
		t.Fatalf("admin must still read deleted-project history: %v", err)
	}
}

// ---------------------------------------------------------------- 交汇校验

func TestRunRepoProjectReachIntersection(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// 项目只绑了 r1；r2 存在但未绑定。
	p := h.project()
	r1 := h.seedRepo("repo-x1")
	r2 := h.seedRepo("repo-x2")
	if _, err := h.svc.BindProjectRepo(ctx, h.user, p.ID, r1.ID); err != nil {
		t.Fatal(err)
	}
	iss := h.issue(h.user, p.ID)

	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	claimed, err := h.svc.ClaimRun(ctx, h.agent1, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	epoch := claimed.Lease.Epoch

	// agent-1 无 reach 授权：认领后工作副本挂上了绑定的 r1，
	// run.prepare 的提示词组装与状态迁移都必须拒绝放行。
	if se := mustSvcErr(t, runErr(h.svc.RunPrompt(ctx, h.agent1, run.ID))); se.Code != "repo_reach_denied" {
		t.Fatalf("RunPrompt = %+v, want repo_reach_denied", se)
	}
	if se := mustSvcErr(t, runErr(h.svc.DaemonPrepared(ctx, h.agent1, run.ID, epoch))); se.Code != "repo_reach_denied" {
		t.Fatalf("DaemonPrepared = %+v, want repo_reach_denied", se)
	}

	// 授权 r1 后 prepare 放行。
	h.grantAgentRepo("agent-1", r1.ID)
	if _, err := h.svc.DaemonPrepared(ctx, h.agent1, run.ID, epoch); err != nil {
		t.Fatalf("prepare after grant: %v", err)
	}

	// 登记未绑定仓库：project_repo 白名单拒绝。
	if _, _, rerr := h.svc.RegisterPR(ctx, h.agent1, run.ID, PRInput{
		URL: "https://gitlab.example.com/grp/repo-x2/-/merge_requests/9", HeadSHA: "sha-x2",
		RepoID: r2.ID, Title: "t",
	}); true {
		if se := mustSvcErr(t, rerr); se.Code != "repo_not_in_project" {
			t.Fatalf("register unbound repo = %+v, want repo_not_in_project", se)
		}
	}

	// 绑定仓库 + 有授权：放行。
	if _, _, err := h.svc.RegisterPR(ctx, h.agent1, run.ID, PRInput{
		URL: "https://gitlab.example.com/grp/repo-x1/-/merge_requests/7", HeadSHA: "sha-x1",
		RepoID: r1.ID, Title: "t",
	}); err != nil {
		t.Fatalf("register bound repo with grant: %v", err)
	}
	if n := countVerb(h.events(h.ws), "project_repo.bind"); n != 1 {
		t.Fatalf("bind audit count = %d, want 1", n)
	}
}

// TestLegacyProjectWithoutBindings 钉死兼容边界：项目未声明 project_repo 绑定时
// 行为与 MISON-11 一致（PR 可登记任意仓库、prepare 不受交汇限制）。
func TestLegacyProjectWithoutBindings(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p := h.project() // workspace 可见、无仓库绑定
	iss := h.issue(h.user, p.ID)
	r1 := h.seedRepo("repo-legacy")

	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	claimed, err := h.svc.ClaimRun(ctx, h.agent1, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.DaemonPrepared(ctx, h.agent1, run.ID, claimed.Lease.Epoch); err != nil {
		t.Fatalf("legacy DaemonPrepared: %v", err)
	}
	if _, err := h.svc.RunPrompt(ctx, h.agent1, run.ID); err != nil {
		t.Fatalf("legacy RunPrompt: %v", err)
	}
	if _, _, err := h.svc.RegisterPR(ctx, h.agent1, run.ID, PRInput{
		URL: "https://gitlab.example.com/grp/repo-legacy/-/merge_requests/1", HeadSHA: "sha-l",
		RepoID: r1.ID, Title: "t",
	}); err != nil {
		t.Fatalf("legacy RegisterPR: %v", err)
	}
}
