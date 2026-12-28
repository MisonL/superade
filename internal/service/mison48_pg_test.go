package service

// MISON-48：治理写面的 agent 可达残留收口（服务层负向用例）。
//   - 项目可见性切换走 project.visibility_manage（user-only + owner/admin），改名不受影响；
//   - workspace 名称/settings 写侧走 workspace.config_manage（user-only）；
//   - issue 跨项目移动走 gate.trust_config（防"挪单临场换 Verifier"）；
//   - POST /runs 派 run 走 run.dispatch（user-only，协作入队留在评论触发路径）；
//   - inquire 阻塞他人 run 403（与 MISON-46 live_note 同词汇），agent 的 pass_on
//     不再取消非自家名下 run；
//   - 待确认项记录提问者（asked_by），旧行按"来源未知"渲染。
// verify 口的 agent 可达收口由 mison45_trust_pg_test.go 的改写用例钉住。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// mison48Member 是非 owner/admin 的真人主体（角色矩阵的第二档探针）。
func mison48Member(wsID string) authz.Subject {
	return authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-member-48",
		ExplicitRole: "member", WorkspaceID: wsID}
}

// mison48Project 建指定名字的项目：harness.project() 写死「结算服务」，而 project 表
// 有 UNIQUE (workspace_id, name)（迁移 0001），同一 harness 里第二次调用会撞约束——
// 需要第二个项目作靶子时用这个（MISON-48 评审 P1-2）。
func mison48Project(t *testing.T, h *harness, name string) sqlc.Project {
	t.Helper()
	p, err := h.svc.CreateProject(context.Background(), h.user, name, "", "workspace")
	if err != nil {
		t.Fatalf("create project %s: %v", name, err)
	}
	return p
}

// mison48WorkingFor 把某 agent 的 run 沿正路推到 working（harness.toWorking 固定用 agent-1）。
func mison48WorkingFor(t *testing.T, h *harness, sub authz.Subject, runID string) {
	t.Helper()
	ctx := context.Background()
	res, err := h.svc.ClaimRun(ctx, sub, runID, "rt-1", 0)
	if err != nil {
		t.Fatalf("claim %s: %v", runID, err)
	}
	epoch := res.Lease.Epoch
	for _, to := range []string{domain.RunPreparing, domain.RunWorking} {
		if _, err := h.svc.TransitionRun(ctx, sub, runID,
			TransitionInput{To: to, LeaseEpoch: &epoch}); err != nil {
			t.Fatalf("%s -> %s: %v", runID, to, err)
		}
	}
}

// TestMison48ProjectVisibilityActorGate 钉条目 1：可见性切换单列
// project.visibility_manage——agent token 与 member 真人一律 403；owner/admin 真人
// 与改名（普通 update 面）不受影响。
func TestMison48ProjectVisibilityActorGate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p := h.project()

	hidden := "private"
	if _, err := h.svc.UpdateProject(ctx, h.agent1, p.ID, nil, &hidden, nil); err == nil {
		t.Fatal("agent 改项目可见性必须 403")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "permission_denied" {
		t.Fatalf("agent 改可见性 = %d/%s, want 403/permission_denied", se.Status, se.Code)
	}
	if _, err := h.svc.UpdateProject(ctx, mison48Member(h.ws), p.ID, nil, &hidden, nil); err == nil {
		t.Fatal("member 真人改项目可见性必须 403（收紧到 owner/admin）")
	} else if se := mustSvcErr(t, err); se.Status != 403 {
		t.Fatalf("member 改可见性 = %d/%s, want 403", se.Status, se.Code)
	}
	// 回读确认无痕。
	got, err := h.svc.GetProject(ctx, h.user, p.ID)
	if err != nil || got.Visibility != "workspace" {
		t.Fatalf("被拒的写改了可见性: %+v err=%v", got, err)
	}
	// 改名照旧走 update：agent 可改（mison39 边界），member 也可改。
	shown := "结算服务-改名"
	if _, err := h.svc.UpdateProject(ctx, h.agent1, p.ID, &shown, nil, nil); err != nil {
		t.Fatalf("agent 改名应照常: %v", err)
	}
	// 管理员真人正路不变。
	if _, err := h.svc.UpdateProject(ctx, h.admin, p.ID, nil, &hidden, nil); err != nil {
		t.Fatalf("admin 改可见性: %v", err)
	}
	h.verifyChain(h.ws)
}

// TestMison48WorkspaceWriteUserOnly 钉条目 5：workspace 名称/settings 写侧 user-only。
func TestMison48WorkspaceWriteUserOnly(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	name := "伪装空间"
	if _, err := h.svc.UpdateWorkspace(ctx, h.agent1, UpdateWorkspaceInput{DisplayName: &name}); err == nil {
		t.Fatal("agent 改 workspace 名称必须 403")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "permission_denied" {
		t.Fatalf("agent 改 workspace = %d/%s, want 403/permission_denied", se.Status, se.Code)
	}
	if _, err := h.svc.UpdateWorkspace(ctx, h.agent1,
		UpdateWorkspaceInput{Settings: map[string]any{"x": 1}}); err == nil {
		t.Fatal("agent 改 workspace settings 必须 403")
	}
	ws, err := h.svc.GetWorkspace(ctx, h.user, h.ws)
	if err != nil || ws.DisplayName != "主空间" {
		t.Fatalf("被拒的写改了 workspace: %+v err=%v", ws, err)
	}
	// member 真人保留原口径（收的是 actor 不是 role），admin 照常。
	if _, err := h.svc.UpdateWorkspace(ctx, mison48Member(h.ws), UpdateWorkspaceInput{DisplayName: &name}); err != nil {
		t.Fatalf("member 真人改名应照常: %v", err)
	}
	h.verifyChain(h.ws)
}

// TestMison48CrossProjectMoveRequiresTrust 钉条目 3：跨项目移动 = 临场换 Verifier，
// 按 gate.trust_config 收口；同项目内改正文与"传了但没挪"不受影响。
func TestMison48CrossProjectMoveRequiresTrust(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	p1 := h.project()
	p2 := mison48Project(t, h, "巡店服务")
	iss := h.issue(h.user, p1.ID)

	moved := CreateIssueInput{ProjectID: p2.ID}
	if _, err := h.svc.UpdateIssue(ctx, h.agent1, iss.ID, moved); err == nil {
		t.Fatal("agent 跨项目移动 issue 必须 403")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "permission_denied" {
		t.Fatalf("agent 挪单 = %d/%s, want 403/permission_denied", se.Status, se.Code)
	}
	if _, err := h.svc.UpdateIssue(ctx, mison48Member(h.ws), iss.ID, moved); err == nil {
		t.Fatal("member 真人挪单同样收紧到 owner/admin")
	}
	got, err := h.svc.GetIssue(ctx, h.user, iss.ID)
	if err != nil || derefStr(got.ProjectID) != p1.ID {
		t.Fatalf("被拒的挪单改了归属: %+v err=%v", got, err)
	}
	// 同项目改正文照常（agent 正路），带旧 project_id 的"没挪"也照常。
	if _, err := h.svc.UpdateIssue(ctx, h.agent1, iss.ID,
		CreateIssueInput{Description: "补验收口径"}); err != nil {
		t.Fatalf("agent 改正文: %v", err)
	}
	if _, err := h.svc.UpdateIssue(ctx, h.agent1, iss.ID,
		CreateIssueInput{ProjectID: p1.ID, Title: "同项目改名"}); err != nil {
		t.Fatalf("agent 带原 project_id 更新应视为未挪: %v", err)
	}
	// 管理员真人挪单不受影响。
	if _, err := h.svc.UpdateIssue(ctx, h.admin, iss.ID, moved); err != nil {
		t.Fatalf("admin 挪单: %v", err)
	}
	h.verifyChain(h.ws)
}

// TestMison48EnqueueRunUserOnly 钉 MISON-47 评审 F5：agent 不经评论把 run 入队到
// 别的 agent（甚至自己）名下都走 run.dispatch——请求口仅 user 真人；
// 协作入队（wake/pass_on）与 steer 降级仍在事务内直连 enqueueRunTx，不受影响。
func TestMison48EnqueueRunUserOnly(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)

	for _, sub := range []authz.Subject{h.agent1, h.agent2} {
		_, err := h.svc.EnqueueRun(ctx, sub, EnqueueInput{
			IssueID: iss.ID, AgentID: "agent-2", IdempotencyKey: ids.New(),
		})
		if err == nil {
			t.Fatalf("agent 走请求口入队必须 403（actor=%s）", sub.ActorID)
		}
		se := mustSvcErr(t, err)
		if se.Status != 403 || se.Code != "permission_denied" {
			t.Fatalf("agent EnqueueRun = %d/%s, want 403/permission_denied", se.Status, se.Code)
		}
	}
	// 拒绝无痕：没有任何 run 落库。
	if n, err := h.q.CountActiveRunsByAgentIssue(ctx, sqlc.CountActiveRunsByAgentIssueParams{
		WorkspaceID: h.ws, AgentID: "agent-2", IssueID: iss.ID,
	}); err != nil || n != 0 {
		t.Fatalf("被拒的入队不该有 run: n=%d err=%v", n, err)
	}
	// 真人派单正路不变。
	run, _ := h.enqueue(h.user, iss.ID, "agent-2")
	if run.State != domain.RunQueued {
		t.Fatalf("user 派 run state = %s", run.State)
	}
	h.verifyChain(h.ws)
}

// TestMison48InquireForeignRunForbidden 钉条目 6 前半：实现 agent 对他人（模拟
// Verifier）的在跑 run 发 inquire → 403、整条评论回滚、run 原样；自家 run 与人不受限。
func TestMison48InquireForeignRunForbidden(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-2")
	mison48WorkingFor(t, h, h.agent2, run.ID)

	_, err := h.svc.CreateComment(ctx, h.agent1, CreateCommentInput{
		IssueID: iss.ID, Content: "这个问题现在必须回答", Intent: string(domain.IntentInquire),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	})
	if err == nil {
		t.Fatal("agent  inquire 他人 run 必须 403")
	}
	if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "block_actor_not_allowed" {
		t.Fatalf("跨 agent inquire = %d/%s, want 403/block_actor_not_allowed", se.Status, se.Code)
	}
	// 整条评论回滚（不留"发出去了但没生效"的两边账），run 也不在 blocked。
	cms, err := h.svc.ListComments(ctx, h.user, iss.ID, "", 50, 0)
	if err != nil || len(cms) != 0 {
		t.Fatalf("被拒评论必须整体回滚: n=%d err=%v", len(cms), err)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunWorking {
		t.Fatalf("被拒的 inquire 动了 run: %s", got.State)
	}
	// 自家 run 正路不变。
	if _, err := h.svc.CreateComment(ctx, h.agent2, CreateCommentInput{
		IssueID: iss.ID, Content: "自然月还是账期月？", Intent: string(domain.IntentInquire),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	}); err != nil {
		t.Fatalf("自家 inquire: %v", err)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunBlocked {
		t.Fatalf("自家 inquire 后 run = %s, want blocked", got.State)
	}
	// 人不受限：答复续跑后由 user 再阻塞一次。
	if _, err := h.svc.TransitionRun(ctx, h.user, run.ID, TransitionInput{To: domain.RunQueued}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	mison48WorkingFor(t, h, h.agent2, run.ID)
	if _, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "先按账期月", Intent: string(domain.IntentInquire),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	}); err != nil {
		t.Fatalf("人的 inquire 不受限: %v", err)
	}
	h.verifyChain(h.ws)
}

// TestMison48PassOnKeepsForeignRuns 钉条目 6 后半（正向断言）：agent 的 pass_on
// 只改指派、停自家旧 run，不取消第三方（含 Verifier）的在跑 run；人的 pass_on
// 语义不变——其它非自家未终态 run 照旧收掉。两段各用一个新 issue：working 的 run
// 被 pass_on 收进 cancelling 后没有回 queued 的状态机边，不能在同一条上复位再验。
func TestMison48PassOnKeepsForeignRuns(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	// 铺第三个 agent（模拟 Verifier 之外的第三方执行位）。
	if _, err := h.q.CreateAgent(ctx, sqlc.CreateAgentParams{
		ID: "agent-3", WorkspaceID: h.ws, Name: "Cy", RuntimeID: strPtr("rt-1"),
		Instructions: "", Visibility: "workspace",
	}); err != nil {
		t.Fatalf("seed agent-3: %v", err)
	}
	agent3 := authz.Subject{ActorType: string(domain.ActorAgent), ActorID: "agent-3", WorkspaceID: h.ws}

	// 第一段：agent 的 pass_on。
	iss := h.issue(h.user, h.project().ID)
	own, _ := h.enqueue(h.user, iss.ID, "agent-1")
	foreign, _ := h.enqueue(h.user, iss.ID, "agent-3")
	mison48WorkingFor(t, h, h.agent1, own.ID)
	mison48WorkingFor(t, h, agent3, foreign.ID)

	if _, err := h.svc.CreateComment(ctx, h.agent1, CreateCommentInput{
		IssueID: iss.ID, Content: "这块转给 Bo", Intent: string(domain.IntentPassOn),
		Mentions: []MentionInput{{Kind: "agent", ID: "agent-2"}},
	}); err != nil {
		t.Fatalf("agent pass_on: %v", err)
	}
	if got, _ := h.svc.GetIssue(ctx, h.user, iss.ID); got.AssigneeID == nil || *got.AssigneeID != "agent-2" {
		t.Fatalf("pass_on 必须仍完成改派: %v", got.AssigneeID)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, own.ID); got.State == domain.RunWorking {
		t.Fatalf("自家旧 run 应被收口: %s", got.State)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, foreign.ID); got.State != domain.RunWorking {
		t.Fatalf("agent 的 pass_on 不得取消第三方 run: %s", got.State)
	}

	// 第二段：人的 pass_on 原语义保持——第三方 run 也一并收口。
	iss2 := h.issue(h.user, mison48Project(t, h, "门店巡检").ID)
	own2, _ := h.enqueue(h.user, iss2.ID, "agent-1")
	foreign2, _ := h.enqueue(h.user, iss2.ID, "agent-3")
	mison48WorkingFor(t, h, h.agent1, own2.ID)
	mison48WorkingFor(t, h, agent3, foreign2.ID)
	if _, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss2.ID, Content: "统一转给 Bo 收尾", Intent: string(domain.IntentPassOn),
		Mentions: []MentionInput{{Kind: "agent", ID: "agent-2"}},
	}); err != nil {
		t.Fatalf("user pass_on: %v", err)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, own2.ID); got.State == domain.RunWorking {
		t.Fatalf("人的 pass_on 必须照旧收口移交方 run: %s", got.State)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, foreign2.ID); got.State == domain.RunWorking {
		t.Fatalf("人的 pass_on 必须照旧收口第三方 run: %s", got.State)
	}
	h.verifyChain(h.ws)
}

// TestMison48ContextQuestionAttribution 钉条目 7：待确认项带提问者归属——
// agent 提的问与人工提的问在上下文摘要里可区分；写入侧从 sub 取值。
func TestMison48ContextQuestionAttribution(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	mison48WorkingFor(t, h, h.agent1, run.ID)

	if _, err := h.svc.CreateComment(ctx, h.agent1, CreateCommentInput{
		IssueID: iss.ID, Content: "金额按元还是按分位？", Intent: string(domain.IntentInquire),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	}); err != nil {
		t.Fatalf("agent inquire: %v", err)
	}
	view := h.ctxView(h.user, iss.ID)
	if len(view.State.OpenQuestions) != 1 {
		t.Fatalf("questions = %+v", view.State.OpenQuestions)
	}
	q := view.State.OpenQuestions[0]
	if q.AskedByType != "agent" || q.AskedByID != "agent-1" {
		t.Fatalf("agent 抛的问题没记提问者: %+v", q)
	}

	// 人抛的问题（答复续跑后再来一次）标成 user。
	if _, err := h.svc.TransitionRun(ctx, h.user, run.ID, TransitionInput{To: domain.RunQueued}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	mison48WorkingFor(t, h, h.agent1, run.ID)
	if _, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "先确认导出频率", Intent: string(domain.IntentInquire),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	}); err != nil {
		t.Fatalf("user inquire: %v", err)
	}
	lines := ctxQuestionLines(h.ctxView(h.user, iss.ID).State.OpenQuestions)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "[open] agent:agent-1 ·") ||
		!strings.Contains(joined, "[open] user:user-1 ·") {
		t.Fatalf("摘要必须能区分 agent 与人工抛的问:\n%s", joined)
	}
	h.verifyChain(h.ws)
}

// TestMison48CtxQuestionLegacyAsker 钉兼容：旧 state 行（无 asker）渲染"来源未知"
// 不报错、不回填。
func TestMison48CtxQuestionLegacyAsker(t *testing.T) {
	lines := ctxQuestionLines([]ContextQuestion{
		{ID: "q_old", Status: "open", Question: "历史遗留问题"},
		{ID: "q_new", Status: "answered", Question: "新问题", Answer: "按分位",
			AnswerSource: "manual", AskedByType: "user", AskedByID: "user-9"},
	})
	if len(lines) != 2 {
		t.Fatalf("lines = %v", lines)
	}
	// 倒序渲染（最新在前）。
	if !strings.Contains(lines[0], "[answered] user:user-9 · 新问题") {
		t.Fatalf("带 asker 的行渲染错: %q", lines[0])
	}
	if !strings.Contains(lines[1], "[open] 来源未知 · 历史遗留问题") {
		t.Fatalf("旧行必须按来源未知呈现: %q", lines[1])
	}
}

// TestMison48QuestionAskerValidation 钉 PATCH 侧 asked_by_* 的收口：坏 actor 类型 400，
// 长 id 400——来源标签不许借用户 PATCH 变成无界自由文本。
func TestMison48QuestionAskerValidation(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	rev := int32(0)

	bad := json.RawMessage(`{"open_questions":[{"id":"q1","question":"x","status":"open","asked_by_type":"ghost","asked_by_id":"a"}]}`)
	if _, _, err := h.mustPatch(h.user, iss.ID, &rev, "探针", bad); err == nil {
		t.Fatal("坏 asked_by_type 必须 400")
	} else if se := mustSvcErr(t, err); se.Status != 400 {
		t.Fatalf("坏 asked_by_type = %d/%s, want 400", se.Status, se.Code)
	}

	long := json.RawMessage(`{"open_questions":[{"id":"q1","question":"x","status":"open","asked_by_type":"agent","asked_by_id":"` +
		strings.Repeat("问", 200) + `"}]}`)
	if _, _, err := h.mustPatch(h.user, iss.ID, &rev, "探针", long); err == nil {
		t.Fatal("超长 asked_by_id 必须 400")
	}
}
