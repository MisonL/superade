package service

import (
	"context"
	"testing"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
)

// TestWorkspaceProjectIssueCommentCRUD 覆盖四类对象的 REST 领域写，
// 并逐项确认"每次写都进事件脊柱"。
func TestWorkspaceProjectIssueCommentCRUD(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// workspace：新建时铺了默认状态集
	statuses, err := h.svc.ListIssueStatuses(ctx, h.user)
	if err != nil || len(statuses) != len(defaultIssueStatuses) {
		t.Fatalf("statuses = %d err=%v", len(statuses), err)
	}
	ws, err := h.svc.GetWorkspace(ctx, h.user, h.ws)
	if err != nil || ws.Slug != "dom-main" {
		t.Fatalf("get workspace: %+v err=%v", ws, err)
	}
	newName := "主空间改名"
	if _, err := h.svc.UpdateWorkspace(ctx, h.user, UpdateWorkspaceInput{DisplayName: &newName}); err != nil {
		t.Fatalf("update workspace: %v", err)
	}
	// slug 重复必须 409，而不是静默覆盖
	if _, err := h.svc.CreateWorkspace(ctx, h.user, CreateWorkspaceInput{Slug: "dom-main", DisplayName: "x"}); err == nil {
		t.Fatal("duplicate slug should conflict")
	}
	if se := mustSvcErr(t, runErr(h.svc.CreateWorkspace(ctx, h.user, CreateWorkspaceInput{Slug: "A B", DisplayName: "x"}))); se.Status != 400 {
		t.Fatalf("bad slug status = %d", se.Status)
	}

	// project
	p := h.project()
	if p.Slug != "" {
		got, err := h.svc.GetProject(ctx, h.user, p.ID)
		if err != nil || got.Name != "结算服务" {
			t.Fatalf("get project: %+v err=%v", got, err)
		}
	}
	renamed := "结算中台"
	if _, err := h.svc.UpdateProject(ctx, h.user, p.ID, &renamed, nil); err != nil {
		t.Fatalf("update project: %v", err)
	}
	list, err := h.svc.ListProjects(ctx, h.user, 10, 0)
	if err != nil || len(list) != 1 {
		t.Fatalf("list projects = %d err=%v", len(list), err)
	}
	// 同名/同 slug 冲突
	if _, err := h.svc.CreateProject(ctx, h.user, "另一个", p.Slug, "workspace"); err == nil {
		t.Fatal("duplicate project slug should conflict")
	}

	// issue：number 在 workspace 内递增
	i1 := h.issue(h.user, p.ID)
	i2 := h.issue(h.user, p.ID)
	if i2.Number != i1.Number+1 {
		t.Fatalf("numbers %d,%d", i1.Number, i2.Number)
	}
	if i1.CiMode != "ci" {
		t.Fatalf("default ci_mode = %s", i1.CiMode)
	}
	items, err := h.svc.ListIssues(ctx, h.user, p.ID, "", "", 10, 0)
	if err != nil || len(items) != 2 {
		t.Fatalf("list issues = %d err=%v", len(items), err)
	}
	if _, err := h.svc.UpdateIssue(ctx, h.user, i1.ID, CreateIssueInput{Priority: "high"}); err != nil {
		t.Fatalf("update issue: %v", err)
	}
	if _, err := h.svc.AssignIssue(ctx, h.user, i1.ID, AssigneeInput{Type: "agent", ID: "agent-1"}, "派给 Ada"); err != nil {
		t.Fatalf("assign: %v", err)
	}
	// 指派不存在的 agent → 404
	if se := mustSvcErr(t, runErr(h.svc.AssignIssue(ctx, h.user, i1.ID, AssigneeInput{Type: "agent", ID: "ghost"}, ""))); se.Status != 404 {
		t.Fatalf("assign ghost status = %d", se.Status)
	}
	// 取消指派
	if got, err := h.svc.AssignIssue(ctx, h.user, i1.ID, AssigneeInput{Type: "none"}, ""); err != nil || got.AssigneeID != nil {
		t.Fatalf("unassign: %+v err=%v", got, err)
	}
	// 软删后读不到
	if _, err := h.svc.DeleteIssue(ctx, h.user, i2.ID); err != nil {
		t.Fatalf("delete issue: %v", err)
	}
	if se := mustSvcErr(t, runErr(h.svc.GetIssue(ctx, h.user, i2.ID))); se.Status != 404 {
		t.Fatalf("deleted issue status = %d", se.Status)
	}

	// comment
	cm, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{IssueID: i1.ID, Content: "先看导出字段"})
	if err != nil {
		t.Fatalf("create comment: %v", err)
	}
	if cm.Comment.AuthorType != string(domain.ActorUser) || cm.Comment.AuthorID != "user-1" {
		t.Fatalf("author = %+v", cm.Comment)
	}
	thread, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{IssueID: i1.ID, Content: "已确认", ParentID: cm.Comment.ID})
	if err != nil {
		t.Fatalf("thread reply: %v", err)
	}
	if thread.Comment.ParentID == nil || *thread.Comment.ParentID != cm.Comment.ID {
		t.Fatalf("parent not linked: %+v", thread.Comment)
	}
	// 父评论不属于该 issue → 400
	other := h.issue(h.user, p.ID)
	if _, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{IssueID: other.ID, Content: "x", ParentID: cm.Comment.ID}); err == nil {
		t.Fatal("cross-issue parent should be rejected")
	}
	list2, err := h.svc.ListComments(ctx, h.user, i1.ID, 10, 0)
	if err != nil || len(list2) != 2 {
		t.Fatalf("list comments = %d err=%v", len(list2), err)
	}
	if _, err := h.svc.UpdateComment(ctx, h.user, cm.Comment.ID, "先看导出字段与口径"); err != nil {
		t.Fatalf("update comment: %v", err)
	}
	// agent 不能改别人的评论
	if se := mustSvcErr(t, runErr(h.svc.UpdateComment(ctx, h.agent1, cm.Comment.ID, "劫持"))); se.Status != 403 {
		t.Fatalf("agent edit other's comment: %d", se.Status)
	}
	if _, err := h.svc.DeleteComment(ctx, h.user, thread.Comment.ID); err != nil {
		t.Fatalf("delete comment: %v", err)
	}
	if se := mustSvcErr(t, runErr(h.svc.GetComment(ctx, h.user, thread.Comment.ID))); se.Status != 404 {
		t.Fatalf("deleted comment status = %d", se.Status)
	}

	// 审计链：以上每一次写都留痕，且链自洽
	evs := h.events(h.ws)
	seen := map[string]int{}
	for _, e := range evs {
		seen[e.Verb]++
	}
	for _, verb := range []string{
		"workspace.create", "workspace.update", "project.create", "project.update",
		"issue.create", "issue.update", "issue.assign", "issue.delete",
		"comment.create", "comment.update", "comment.delete",
	} {
		if seen[verb] == 0 {
			t.Errorf("missing audit verb %q (have %v)", verb, seen)
		}
	}
	if seen["run.enqueue"] != 0 {
		t.Error("本用例不应产生 run 事件")
	}
}

// TestAuditChainDetectsTamper 是链的核心价值：改一条历史事件必须被检出。
func TestAuditChainDetectsTamper(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p := h.project()
	if _, err := h.svc.CreateIssue(ctx, h.user, CreateIssueInput{ProjectID: p.ID, Title: "A"}); err != nil {
		t.Fatal(err)
	}
	h.events(h.ws) // 篡改前应当通过

	// 绕过应用直接改 actor_id（模拟 DBA 或备份恢复被替换）
	if _, err := h.pool.Exec(ctx,
		`UPDATE event SET actor_id = 'attacker' WHERE workspace_id = $1 AND seq = 2`, h.ws); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	events := h.readEvents(h.ws)
	spine := mustSpine(t)
	if err := spine.VerifyStored(make([]byte, 32), 0, events); err == nil {
		t.Fatal("tampered chain must fail verification")
	}
}

// TestAuditChainPerWorkspace 确认链是按 workspace 分区的：A 空间的事件不会串到 B。
func TestAuditChainPerWorkspace(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	// 另一个空间（同一个测试库、不同 workspace_id）
	ws2, err := h.svc.CreateWorkspace(ctx, authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-1"},
		CreateWorkspaceInput{Slug: "dom-other", DisplayName: "另一空间"})
	if err != nil {
		t.Fatalf("second workspace: %v", err)
	}
	sub2 := h.user
	sub2.WorkspaceID = ws2.ID
	sub2.ActorID = "user-1"
	if _, err := h.svc.CreateProject(ctx, sub2, "另一空间的项目", "other-proj", "workspace"); err != nil {
		t.Fatalf("project in ws2: %v", err)
	}
	e1 := h.readEvents(h.ws)
	e2 := h.readEvents(ws2.ID)
	if len(e1) == 0 || len(e2) == 0 {
		t.Fatalf("empty chains: %d %d", len(e1), len(e2))
	}
	for _, e := range e2 {
		if e.WorkspaceID != ws2.ID {
			t.Fatalf("cross-workspace event leaked: %+v", e)
		}
		if e.Seq == 1 && e.Verb != "workspace.create" {
			t.Fatalf("ws2 chain should start with its own creation: %+v", e)
		}
	}
	spine := mustSpine(t)
	if err := spine.VerifyStored(make([]byte, 32), 0, e1); err != nil {
		t.Fatalf("chain 1: %v", err)
	}
	if err := spine.VerifyStored(make([]byte, 32), 0, e2); err != nil {
		t.Fatalf("chain 2: %v", err)
	}
}

// TestCrossWorkspaceIsolation 覆盖"无法跨 workspace 读取"。
func TestCrossWorkspaceIsolation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p := h.project()
	iss := h.issue(h.user, p.ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")

	// 用另一个 workspace 作用域的同名用户读：一律 404，不泄露存在性
	if se := mustSvcErr(t, runErr(h.svc.GetIssue(ctx, h.unknown, iss.ID))); se.Status != 404 {
		t.Fatalf("issue leak: %d", se.Status)
	}
	if se := mustSvcErr(t, runErr(h.svc.GetProject(ctx, h.unknown, p.ID))); se.Status != 404 {
		t.Fatalf("project leak: %d", se.Status)
	}
	if se := mustSvcErr(t, runErr(h.svc.GetRun(ctx, h.unknown, run.ID))); se.Status != 404 {
		t.Fatalf("run leak: %d", se.Status)
	}
	// 也不能跨空间写
	if _, err := h.svc.TransitionRun(ctx, h.unknown, run.ID, TransitionInput{To: domain.RunClaimed}); err == nil {
		t.Fatal("cross-workspace transition must fail")
	}
	// 空作用域直接拒
	if se := mustSvcErr(t, runErr(h.svc.ListIssues(ctx, authz.Subject{ActorType: "user", ActorID: "user-1"}, "", "", "", 10, 0))); se.Status != 400 {
		t.Fatalf("no-scope list status = %d", se.Status)
	}
}

// mustSpine 用同一把测试密钥重建校验器（校验只读，不需要链头锁）。
func mustSpine(t *testing.T) *audit.Spine {
	t.Helper()
	s, err := audit.NewSpine([]byte(testChainKey))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
