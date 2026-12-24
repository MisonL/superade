package service

// MISON-22（M5-G）· P1a Must#13 服务层验收：
//   - 打回/证据核验失败/inquire 答复/合入/override 这些写方都同事务落 issue_context 并留痕；
//   - 二次 run（返工、续跑）的 harness prompt 真带上上一轮的返工原因与 head_sha
//     —— 断言的是拼出来的提示词内容，不是"某函数被调用了几次"；
//   - expected_revision 乐观并发（并发 PATCH 后者 409）、revision 单调、跨 workspace
//     与私有项目按不存在处理、agent 不能直接写。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// runErr3 丢掉三返回值前两个，只留 error（同 runErr，为 3 值调用而设）。
func runErr3[T any, U any](v T, w U, err error) error { return err }

// ctxView 读回某 issue 的结构化状态（失败即 fatal）。
func (h *harness) ctxView(sub authz.Subject, issueID string) IssueContextView {
	h.t.Helper()
	v, err := h.svc.GetIssueContext(context.Background(), sub, issueID)
	if err != nil {
		h.t.Fatalf("get issue_context: %v", err)
	}
	return v
}

// mustPatch 走 user 的 PATCH（expected 为 nil 时故意不带，用来验 400）。
func (h *harness) mustPatch(sub authz.Subject, issueID string, expected *int32, reason string,
	state json.RawMessage,
) (IssueContextView, bool, error) {
	h.t.Helper()
	return h.svc.PatchIssueContext(context.Background(), sub, issueID, ContextPatchInput{
		ExpectedRevision: expected, Reason: reason, State: state,
	})
}

// mustPrompt 组装某 run 的 harness prompt。
func (h *harness) mustPrompt(sub authz.Subject, runID string) RunPromptResult {
	h.t.Helper()
	rp, err := h.svc.RunPrompt(context.Background(), sub, runID)
	if err != nil {
		h.t.Fatalf("run prompt: %v", err)
	}
	return rp
}

// mustJSON 序列化夹具输入，失败即 fatal。
func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

func i32(v int32) *int32 { return &v }

// TestIssueContextReworkInheritedByReworkRun 是 Must#13 的主干用例：
// 同一 issue 上被打回后，返工 run 的 prompt 必须含上一轮的打回原因、返工要求与 head_sha。
func TestIssueContextReworkInheritedByReworkRun(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := h.done(h.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done: %v", err)
	}
	// 首轮 prompt：还没有任何上下文，不该出现注入段。
	first := h.mustPrompt(h.agent1, run.ID)
	if strings.Contains(first.Prompt, "## 前次上下文") {
		t.Fatalf("空上下文不应注入段落:\n%s", first.Prompt)
	}
	if first.ContextRevision != 0 || first.ContextTruncated {
		t.Fatalf("首轮上下文标记 = rev %d truncated %v", first.ContextRevision, first.ContextTruncated)
	}

	const reason = "金额对平口径错了，导出要按分位算"
	requirement := "补一条跨店汇总的用例"
	if _, err := h.svc.ReviewRun(ctx, h.user, run.ID, ReviewInput{
		Decision: "reject", Reason: reason, Requirements: []string{requirement},
	}); err != nil {
		t.Fatalf("review reject: %v", err)
	}

	view := h.ctxView(h.user, iss.ID)
	if view.Row.Revision != 1 {
		t.Fatalf("revision = %d, want 1", view.Row.Revision)
	}
	if len(view.State.Rework) != 1 {
		t.Fatalf("rework = %+v", view.State.Rework)
	}
	rw := view.State.Rework[0]
	if rw.Source != "review" || rw.Reason != reason || rw.HeadSHA != "sha-abc" || rw.Attempt != 1 || rw.RunID != run.ID {
		t.Fatalf("被打回事实记错: %+v", rw)
	}
	if len(rw.Requirements) != 1 || rw.Requirements[0] != requirement {
		t.Fatalf("返工要求 = %+v", rw.Requirements)
	}
	if view.Row.UpdatedByType == nil || *view.Row.UpdatedByType != string(domain.ActorUser) {
		t.Fatalf("updated_by_type = %v, want user", view.Row.UpdatedByType)
	}
	if n := countVerb(h.events(h.ws), auditContextUpdate); n != 1 {
		t.Fatalf("issue_context.update 事件 = %d, want 1", n)
	}

	// 返工：run 回 queued（attempt+1），重新认领跑到 working，再取 prompt。
	if run2 := h.mustRunState(run.ID); run2 != domain.RunQueued {
		t.Fatalf("打回后 run = %s, want queued", run2)
	}
	h.toWorking(run.ID)
	again := h.mustPrompt(h.agent1, run.ID)
	for _, want := range []string{reason, requirement, "sha-abc", "## 前次上下文", "revision 1"} {
		if !strings.Contains(again.Prompt, want) {
			t.Fatalf("返工 prompt 缺 %q:\n%s", want, again.Prompt)
		}
	}
	if again.ContextRevision != 1 || again.ContextTruncated {
		t.Fatalf("注入标记 = rev %d truncated %v, want 1/false", again.ContextRevision, again.ContextTruncated)
	}
	if strings.Contains(again.Prompt, ctxTruncMark) {
		t.Fatal("未超限不应出现截断标记")
	}
}

// mustRunAttempt 读回 run 当前的 attempt。
func (h *harness) mustRunAttempt(runID string) int {
	h.t.Helper()
	run, err := h.svc.GetRun(context.Background(), h.user, runID)
	if err != nil {
		h.t.Fatalf("get run: %v", err)
	}
	return int(run.Attempt)
}
func (h *harness) mustRunState(runID string) string {
	h.t.Helper()
	run, err := h.svc.GetRun(context.Background(), h.user, runID)
	if err != nil {
		h.t.Fatalf("get run: %v", err)
	}
	return run.State
}

// TestIssueContextEvidenceRejectionRecorded 覆盖"证据核验失败也是写入方"：
// 被拒的 reason_code 与 head_sha 进上下文，重跑的 prompt 继承得到。
func TestIssueContextEvidenceRejectionRecorded(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: false})
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	_, err := h.done(h.agent1, run.ID, epoch, goodEvidence())
	se := mustSvcErr(t, err)
	if se.Code != "evidence_unverified" {
		t.Fatalf("done = %s, want evidence_unverified", se.Code)
	}

	view := h.ctxView(h.user, iss.ID)
	if len(view.State.Rework) != 1 {
		t.Fatalf("rework = %+v", view.State.Rework)
	}
	rw := view.State.Rework[0]
	if rw.Source != "evidence" || rw.ReasonCode != "ci_red" || rw.HeadSHA != "sha-abc" {
		t.Fatalf("核验失败记错: %+v", rw)
	}

	// blocked -> queued -> ... -> working：续跑 prompt 带得上"流水线未通过"。
	h.resumeWorking(run.ID)
	// [第N次] 标签必须对上续跑真正执行的 attempt。run.attempt 只在
	// failed|review -> queued 时 +1，证据核验失败走的是 blocked -> queued（不加），
	// 所以这里记的必须是当时的 run.Attempt 而不是 +1——早先记 +1 会让标签永远对不上。
	if got := h.mustRunAttempt(run.ID); rw.Attempt != got {
		t.Fatalf("返工标签 attempt = %d, want %d（blocked 续跑不加 attempt，记 +1 就对不上）", rw.Attempt, got)
	}
	rp := h.mustPrompt(h.agent1, run.ID)
	for _, want := range []string{"流水线未通过", "ci_red", "sha-abc"} {
		if !strings.Contains(rp.Prompt, want) {
			t.Fatalf("续跑 prompt 缺 %q:\n%s", want, rp.Prompt)
		}
	}
}

// TestIssueContextInquireAnswerAndResume 覆盖 inquire 链：
// agent 提问 -> 问题进上下文且 run 阻塞；人答复 -> 留痕；续跑 -> prompt 继承答复。
func TestIssueContextInquireAnswerAndResume(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run.ID)

	const question = "对账金额按元还是按分位？"
	if _, err := h.svc.CreateComment(ctx, h.agent1, CreateCommentInput{
		IssueID: iss.ID, Content: question, Intent: string(domain.IntentInquire),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	}); err != nil {
		t.Fatalf("inquire comment: %v", err)
	}
	view := h.ctxView(h.user, iss.ID)
	if len(view.State.OpenQuestions) != 1 {
		t.Fatalf("questions = %+v", view.State.OpenQuestions)
	}
	q0 := view.State.OpenQuestions[0]
	if q0.Status != "open" || q0.Question != question || q0.RunID != run.ID {
		t.Fatalf("待确认项记错: %+v", q0)
	}
	if st := h.mustRunState(run.ID); st != domain.RunBlocked {
		t.Fatalf("inquire 后 run = %s, want blocked", st)
	}

	const answer = "按分位，不要四舍五入"
	if _, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: answer,
	}); err != nil {
		t.Fatalf("answer comment: %v", err)
	}
	view = h.ctxView(h.user, iss.ID)
	if view.Row.Revision != 2 {
		t.Fatalf("revision = %d, want 2（提问 + 答复各一次）", view.Row.Revision)
	}
	q0 = view.State.OpenQuestions[0]
	if q0.Status != "answered" || q0.Answer != answer || q0.AnsweredAt == "" {
		t.Fatalf("答复没留痕: %+v", q0)
	}
	if n := countVerb(h.events(h.ws), auditContextUpdate); n != 2 {
		t.Fatalf("issue_context.update 事件 = %d, want 2", n)
	}

	// 人答复后续跑（SPEC §3 的 blocked -> queued）。
	if _, err := h.svc.TransitionRun(ctx, h.user, run.ID,
		TransitionInput{To: domain.RunQueued, Reason: "answer_given"}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	h.toWorking(run.ID)
	rp := h.mustPrompt(h.agent1, run.ID)
	for _, want := range []string{question, answer, "人已答复"} {
		if !strings.Contains(rp.Prompt, want) {
			t.Fatalf("续跑 prompt 缺 %q:\n%s", want, rp.Prompt)
		}
	}
}

// TestIssueContextPRAndMergeRecorded 覆盖 PR 登记与合入两个写入方。
func TestIssueContextPRAndMergeRecorded(t *testing.T) {
	p := newPRHarness(t)
	ctx := context.Background()
	iss, run := p.startRun("ci")
	epoch := p.toWorking(run.ID)

	p.seedMR(7, prTestHead, "opened")
	pr, _ := p.registerPR(run.ID, PRInput{Reason: "对账导出"})
	view := p.ctxView(p.user, iss.ID)
	if len(view.State.Artifacts) != 1 {
		t.Fatalf("artifacts = %+v", view.State.Artifacts)
	}
	ar := view.State.Artifacts[0]
	if ar.Kind != "pr" || ar.Number != 7 || ar.State != "open" || ar.HeadSHA != prTestHead || ar.URL != prTestURL {
		t.Fatalf("产出记错: %+v", ar)
	}

	// 同一 PR 再登记同一个 head：幂等，不涨 revision。
	if _, replayed, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: prTestHead, Number: ptrInt64(7)}); err != nil {
		t.Fatalf("re-register: %v", err)
	} else if !replayed {
		t.Fatal("重复登记应命中幂等重放")
	}
	if got := p.ctxView(p.user, iss.ID).Row.Revision; got != view.Row.Revision {
		t.Fatalf("幂等重放不该涨 revision: %d -> %d", view.Row.Revision, got)
	}

	p.seedPipeline(prTestHead, "success")
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	if _, err := p.done(p.agent1, run.ID, epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{ExpectedHeadSHA: prTestHead, Reason: "LGTM"}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	view = p.ctxView(p.user, iss.ID)
	if len(view.State.Artifacts) != 1 || view.State.Artifacts[0].State != "merged" {
		t.Fatalf("合入后产出 = %+v", view.State.Artifacts)
	}
	if len(view.State.Decisions) != 1 || !strings.Contains(view.State.Decisions[0].Text, "已合入 PR #7") {
		t.Fatalf("合入决策 = %+v", view.State.Decisions)
	}
	if view.State.Decisions[0].Source != "merge" {
		t.Fatalf("决策来源 = %s", view.State.Decisions[0].Source)
	}
	// 合入后的 prompt 不再需要重做：产出与决策都在摘要里。
	rp := p.mustPrompt(p.agent1, run.ID)
	for _, want := range []string{prTestHead, "merged", "已合入 PR #7"} {
		if !strings.Contains(rp.Prompt, want) {
			t.Fatalf("合入后 prompt 缺 %q:\n%s", want, rp.Prompt)
		}
	}
}

func ptrInt64(v int64) *int64 { return &v }

// TestIssueContextPatchConcurrencyAndGuards 覆盖 PATCH 的并发与边界：
// 缺 expected_revision 400、同 revision 并发后者 409、revision 单调、
// 未知字段/超限显式 400、等价内容不涨 revision、agent 不能写、跨空间与私有项目按不存在。
func TestIssueContextPatchConcurrencyAndGuards(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	patchBody := `{"decisions":[{"text":"导出走异步任务","source":"manual"}]}`

	// 缺 expected_revision：并发控制不是可选项。
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.user, iss.ID, ContextPatchInput{
		Reason: "记一条决策", State: json.RawMessage(patchBody),
	}))); se.Code != "expected_revision_required" {
		t.Fatalf("缺 expected_revision = %+v", se)
	}
	// reason 必填（要进审计）。
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.user, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(0), State: json.RawMessage(patchBody),
	}))); se.Code != "reason_required" {
		t.Fatalf("缺 reason = %+v", se)
	}
	// 首次写入：expected 0 -> revision 1。
	v1, unchanged, err := h.mustPatch(h.user, iss.ID, i32(0), "定下导出形态", json.RawMessage(patchBody))
	if err != nil {
		t.Fatalf("first patch: %v", err)
	}
	if unchanged {
		t.Fatal("首次写入不该报 unchanged")
	}
	if v1.Row.Revision != 1 {
		t.Fatalf("revision = %d, want 1", v1.Row.Revision)
	}
	if len(v1.State.Decisions) != 1 || v1.State.SchemaVersion != ContextSchemaVersion {
		t.Fatalf("state = %+v", v1.State)
	}

	// 并发 PATCH 同一个 revision：后者 409 + reason_code。
	v2, _, err := h.mustPatch(h.user, iss.ID, i32(1), "补验收判定",
		json.RawMessage(`{"acceptance":[{"text":"金额对平","verdict":"met"}]}`))
	if err != nil {
		t.Fatalf("second patch: %v", err)
	}
	if v2.Row.Revision != 2 {
		t.Fatalf("revision = %d, want 2", v2.Row.Revision)
	}
	se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.user, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(1), Reason: " stale 重放", State: json.RawMessage(patchBody),
	})))
	if se.Status != 409 || se.Code != "revision_conflict" {
		t.Fatalf("并发 PATCH = %+v, want 409/revision_conflict", se)
	}
	if se.Details["reason_code"] != "revision_conflict" || se.Details["current_revision"] != int32(2) {
		t.Fatalf("409 details = %v", se.Details)
	}

	// 等价内容再写：unchanged，不涨 revision、不留痕。
	before := len(h.events(h.ws))
	v3, unchanged, err := h.mustPatch(h.user, iss.ID, i32(2), "重放同一份决策", json.RawMessage(
		`{"decisions":[{"text":"导出走异步任务","source":"manual"}],"acceptance":[{"text":"金额对平","verdict":"met"}]}`))
	if err != nil {
		t.Fatalf("idempotent patch: %v", err)
	}
	if !unchanged || v3.Row.Revision != 2 {
		t.Fatalf("unchanged = %v revision = %d", unchanged, v3.Row.Revision)
	}
	if len(h.events(h.ws)) != before {
		t.Fatal("等价重放不该新增审计事件")
	}

	// 字段 allowlist 与上限。
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.user, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(2), Reason: "塞自由文本", State: json.RawMessage(`{"notes":"整段自由文本"}`),
	}))); se.Code != "unknown_context_field" {
		t.Fatalf("未知字段 = %+v", se)
	}
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.user, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(2), Reason: "越界 verdict",
		State: json.RawMessage(`{"acceptance":[{"text":"x","verdict":"kinda"}]}`),
	}))); se.Code != "invalid_context_field" {
		t.Fatalf("坏枚举 = %+v", se)
	}
	long := `{"decisions":[{"text":"` + strings.Repeat("长", ctxMaxDecisionText+1) + `"}]}`
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.user, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(2), Reason: "超单条上限", State: json.RawMessage(long),
	}))); se.Code != "context_value_too_long" {
		t.Fatalf("超长 = %+v", se)
	}
	var many []map[string]string
	for i := 0; i <= ctxMaxDecisions; i++ {
		many = append(many, map[string]string{"text": "决策" + string(rune('a'+i%26)) + strings.Repeat("x", i)})
	}
	manyRaw, _ := json.Marshal(map[string]any{"decisions": many})
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.user, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(2), Reason: "超条目上限", State: manyRaw,
	}))); se.Code != "context_too_many_items" {
		t.Fatalf("超条目 = %+v", se)
	}
	// 版本不匹配显式拒绝，不按当前版本瞎解。
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.user, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(2), Reason: "换 schema", State: json.RawMessage(`{"v":99,"decisions":[]}`),
	}))); se.Code != "unsupported_context_schema" {
		t.Fatalf("版本 = %+v", se)
	}

	// agent token 不得直接写上下文。
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.agent1, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(2), Reason: "agent 自述", State: json.RawMessage(patchBody),
	}))); se.Status != 403 || se.Code != "actor_not_allowed" {
		t.Fatalf("agent PATCH = %+v, want 403/actor_not_allowed", se)
	}
	// 跨 workspace 读被拒（按不存在）。
	if se := mustSvcErr(t, runErr(h.svc.GetIssueContext(ctx, h.unknown, iss.ID))); se.Status != 404 {
		t.Fatalf("跨空间 GET = %+v, want 404", se)
	}
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, h.unknown, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(2), Reason: "越界改", State: json.RawMessage(patchBody),
	}))); se.Status != 404 {
		t.Fatalf("跨空间 PATCH = %+v, want 404", se)
	}
	// 私有项目的非成员：读不到也写不进（复用 MISON-14 的可见性判定）。
	priv, err := h.svc.CreateProject(ctx, h.user, "结算私有", "priv", "private")
	if err != nil {
		t.Fatalf("private project: %v", err)
	}
	privIss := h.issue(h.user, priv.ID)
	pleb := h.seedUser("pleb-ctx")
	if se := mustSvcErr(t, runErr(h.svc.GetIssueContext(ctx, pleb, privIss.ID))); se.Status != 404 {
		t.Fatalf("非成员 GET = %+v, want 404", se)
	}
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, pleb, privIss.ID, ContextPatchInput{
		ExpectedRevision: i32(0), Reason: "非成员写", State: json.RawMessage(patchBody),
	}))); se.Status != 404 {
		t.Fatalf("非成员 PATCH = %+v, want 404", se)
	}
	// readonly 角色不可写。
	ro := authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-ro",
		WorkspaceID: h.ws, ExplicitRole: "readonly"}
	if _, err := h.q.CreateUser(ctx, sqlc.CreateUserParams{ID: "user-ro", Email: "ro@ctx.invalid", Name: "ro"}); err != nil {
		t.Fatalf("create ro user: %v", err)
	}
	if _, err := h.q.CreateMembership(ctx, sqlc.CreateMembershipParams{
		ID: ids.New(), WorkspaceID: h.ws, UserID: "user-ro", Role: "readonly",
	}); err != nil {
		t.Fatalf("create ro membership: %v", err)
	}
	if se := mustSvcErr(t, runErr3(h.svc.PatchIssueContext(ctx, ro, iss.ID, ContextPatchInput{
		ExpectedRevision: i32(2), Reason: "只读想写", State: json.RawMessage(patchBody),
	}))); se.Status != 403 {
		t.Fatalf("readonly PATCH = %+v, want 403", se)
	}
	h.verifyChain(h.ws)
}

// TestIssueContextAuditCarriesState 钉住"历史轨迹在事件脊柱里"：每次写入的审计
// payload 带 revision 与整份 state，因此旧版本可回查（不再建 revision 表的前提）。
func TestIssueContextAuditCarriesState(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	if _, _, err := h.mustPatch(h.user, iss.ID, i32(0), "记决策",
		json.RawMessage(`{"decisions":[{"text":"先做导出","source":"manual"}]}`)); err != nil {
		t.Fatalf("patch: %v", err)
	}
	evs := h.events(h.ws)
	var found *sqlc.Event
	for i := range evs {
		if evs[i].Verb == auditContextUpdate {
			found = &evs[i]
		}
	}
	if found == nil {
		t.Fatal("没有 issue_context.update 事件")
	}
	var pl struct {
		Revision     int32          `json:"revision"`
		FromRevision int32          `json:"from_revision"`
		Source       string         `json:"source"`
		Sections     map[string]int `json:"sections"`
		State        map[string]any `json:"state"`
	}
	if err := json.Unmarshal(found.Payload, &pl); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if pl.Revision != 1 || pl.FromRevision != 0 || pl.Source != "manual_patch" {
		t.Fatalf("payload 形状 = %+v", pl)
	}
	if pl.Sections["decisions"] != 1 {
		t.Fatalf("sections = %v", pl.Sections)
	}
	if _, ok := pl.State["decisions"]; !ok {
		t.Fatalf("payload 里没有 state 全文: %s", found.Payload)
	}
}

// TestIssueContextAgentResumeCannotForgeHumanAnswer 钉住 Must#13 的写入边界：
// agent 不能把自己的话写成"人已答复"。blocked -> queued 不在 domain.UserOnly 里，
// 执行中的 agent 也能自推这条边，所以答复必须按 actor 收口——否则 agent 一句
// reason 就能伪造人已经确认过的事实，并被下一轮 prompt 当权威指令注入回去。
func TestIssueContextAgentResumeCannotForgeHumanAnswer(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run.ID)

	const question = "对账金额按元还是按分位？"
	if _, err := h.svc.CreateComment(ctx, h.agent1, CreateCommentInput{
		IssueID: iss.ID, Content: question, Intent: string(domain.IntentInquire),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	}); err != nil {
		t.Fatalf("inquire comment: %v", err)
	}
	before := h.ctxView(h.user, iss.ID)
	if before.Row.Revision != 1 || len(before.State.OpenQuestions) != 1 ||
		before.State.OpenQuestions[0].Status != "open" {
		t.Fatalf("前置状态不对: %+v", before.State)
	}

	// agent 自己把 blocked 推回 queued，reason 随它写。
	if _, err := h.svc.TransitionRun(ctx, h.agent1, run.ID,
		TransitionInput{To: domain.RunQueued, Reason: "按方案B做"}); err != nil {
		t.Fatalf("agent resume: %v", err)
	}
	after := h.ctxView(h.user, iss.ID)
	if after.Row.Revision != before.Row.Revision {
		t.Fatalf("agent 续跑不该改上下文 revision: %d -> %d", before.Row.Revision, after.Row.Revision)
	}
	if len(after.State.OpenQuestions) != 1 || after.State.OpenQuestions[0].Status != "open" {
		t.Fatalf("agent 不能把待确认项收成已答复: %+v", after.State.OpenQuestions)
	}
	if n := countVerb(h.events(h.ws), auditContextUpdate); n != 1 {
		t.Fatalf("issue_context.update 事件 = %d, want 1（只有提问那次）", n)
	}
	// 下一轮 prompt 仍按"待确认"呈现，不许出现"人已答复"。
	h.toWorking(run.ID)
	rp := h.mustPrompt(h.agent1, run.ID)
	if strings.Contains(rp.Prompt, "人已答复") {
		t.Fatalf("agent 自填的 reason 被当成人的答复:\n%s", rp.Prompt)
	}
	if !strings.Contains(rp.Prompt, question) {
		t.Fatalf("待确认项应继续呈现:\n%s", rp.Prompt)
	}
	// 同一条边由 user 推时才结掉问题。
	if _, err := h.svc.TransitionRun(ctx, h.user, run.ID,
		TransitionInput{To: domain.RunQueued, Reason: "按分位"}); err != nil {
		// 该 run 已被 agent 推走，重新起一个 blocked 场景代价更大；这里允许状态机拒绝，
		// 改用直接评论答复路径验证 user 侧仍然可写。
		t.Logf("user resume 被状态机拒绝（%v），改由评论路径验证 user 答复", err)
		if _, cerr := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
			IssueID: iss.ID, Content: "按分位，不要四舍五入",
		}); cerr != nil {
			t.Fatalf("user answer comment: %v", cerr)
		}
	}
	final := h.ctxView(h.user, iss.ID)
	if len(final.State.OpenQuestions) != 1 || final.State.OpenQuestions[0].Status != "answered" {
		t.Fatalf("user 答复应结掉待确认项: %+v", final.State.OpenQuestions)
	}
	if final.Row.Revision <= before.Row.Revision {
		t.Fatalf("user 答复后 revision 应前进: %d -> %d", before.Row.Revision, final.Row.Revision)
	}
	h.verifyChain(h.ws)
}

// TestIssueContextEquivalentPatchDoesNotBump 钉住乐观并发的诚实性：空数组与"没传"
// 等价，不该涨 revision、不该留审计（否则并发方会拿到无谓的 409）。
func TestIssueContextEquivalentPatchDoesNotBump(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)

	v, unchanged, err := h.mustPatch(h.user, iss.ID, i32(0), "清空一遍",
		json.RawMessage(`{"decisions":[],"open_questions":[]}`))
	if err != nil {
		t.Fatalf("empty patch: %v", err)
	}
	if !unchanged {
		t.Fatalf("与空态等价的 PATCH 应判 unchanged: %+v", v)
	}
	// Row 里 IssueID/WorkspaceID 是无行时的虚拟回显（lockContextRow 造的空态），
	// 所以"有没有真建行"要查表，不能看这两个字段。
	if v.Row.Revision != 0 {
		t.Fatalf("revision = %d, want 0", v.Row.Revision)
	}
	var n int64
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM issue_context WHERE issue_id=$1`, iss.ID).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != 0 {
		t.Fatalf("等价 PATCH 不该建行（表里有 %d 行）", n)
	}
	// 写真内容 -> 再传等价内容（键序/空节写法不同）都不该二次涨 revision。
	if _, _, err := h.mustPatch(h.user, iss.ID, i32(0), "记一条",
		json.RawMessage(`{"decisions":[{"text":"导出走异步任务","source":"manual"}]}`)); err != nil {
		t.Fatalf("first real patch: %v", err)
	}
	view := h.ctxView(h.user, iss.ID)
	if view.Row.Revision != 1 {
		t.Fatalf("revision = %d, want 1", view.Row.Revision)
	}
	again, unchanged2, err := h.mustPatch(h.user, iss.ID, i32(1), "重放同一条",
		json.RawMessage(`{"decisions":[{"text":"导出走异步任务","source":"manual"}],"acceptance":[]}`))
	if err != nil {
		t.Fatalf("replay patch: %v", err)
	}
	if !unchanged2 || again.Row.Revision != 1 {
		t.Fatalf("等价重放不该改 revision: unchanged=%v revision=%d", unchanged2, again.Row.Revision)
	}
	if n := countVerb(h.events(h.ws), auditContextUpdate); n != 1 {
		t.Fatalf("issue_context.update 事件 = %d, want 1（等价重放不留痕）", n)
	}
	h.verifyChain(h.ws)
}

// TestIssueContextPatchUserInputErrors 钉住用户输入路径的错误形态：超限必须是 400
// （不是 500）、服务端来源标签不许客户端自封、时间戳也要封顶。
func TestIssueContextPatchUserInputErrors(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	iss := h.issue(h.user, h.project().ID)

	// 1) 超大输入报 400，不能落到 stateJSON 的 500 兜底上。
	huge := strings.Repeat("内", 40000) // 120KB UTF-8
	_, _, err := h.mustPatch(h.user, iss.ID, i32(0), "撑爆预算",
		json.RawMessage(`{"rejected_options":[{"text":"`+huge+`"}]}`))
	// 钉的是"用户输入错误不落在 500 上"：整份 state 超字节上限有前置的原始字节守卫
	// （context_state_too_large），单字段超长走 context_value_too_long，两者都必须是 400。
	se := mustSvcErr(t, err)
	if se.Status != http.StatusBadRequest {
		t.Fatalf("超长文本 = %+v, want 400", se)
	}
	if se.Code != "context_state_too_large" && se.Code != "context_value_too_long" {
		t.Fatalf("超长文本 code = %s, want context_state_too_large|context_value_too_long", se.Code)
	}
	// PATCH 的 reason 直接进审计链，同样封顶；超限要 400。
	_, _, err = h.mustPatch(h.user, iss.ID, i32(0), strings.Repeat("由", 4000),
		mustJSON(t, map[string]any{"decisions": []map[string]any{{"text": "x", "source": "manual"}}}))
	if se := mustSvcErr(t, err); se.Status != http.StatusBadRequest || se.Code != "context_value_too_long" {
		t.Fatalf("超长 reason = %+v, want 400 context_value_too_long", se)
	}
	// 各节上限配平后，合规输入不该被整体预算误伤。
	if _, _, err := h.mustPatch(h.user, iss.ID, i32(0), "满配试试", mustJSON(t, map[string]any{
		"rejected_options": []map[string]any{{"text": strings.Repeat("决", ctxMaxRejectedText),
			"reason": strings.Repeat("由", ctxMaxRejectedReason), "at": strings.Repeat("T", ctxMaxAt)}},
	})); err != nil {
		t.Fatalf("合规满节不该被预算挡: %v", err)
	}

	// 2) 客户端不能自封服务端来源。
	_, _, err = h.mustPatch(h.user, iss.ID, i32(h.ctxView(h.user, iss.ID).Row.Revision), "冒充旁路",
		json.RawMessage(`{"decisions":[{"text":"证据其实没问题","source":"override"}]}`))
	if se := mustSvcErr(t, err); se.Status != http.StatusBadRequest || se.Code != "server_controlled_source" {
		t.Fatalf("自封 override = %+v, want 400 server_controlled_source", se)
	}
	_, _, err = h.mustPatch(h.user, iss.ID, i32(h.ctxView(h.user, iss.ID).Row.Revision), "冒充评审",
		json.RawMessage(`{"rework":[{"source":"review","reason":"其实没打回"}]}`))
	if se := mustSvcErr(t, err); se.Code != "server_controlled_source" {
		t.Fatalf("自封 review 返工 = %+v, want server_controlled_source", se)
	}
	// 自己写的走 manual 没问题。
	if _, _, err := h.mustPatch(h.user, iss.ID, i32(h.ctxView(h.user, iss.ID).Row.Revision), "人记一条",
		json.RawMessage(`{"decisions":[{"text":"导出走异步任务","source":"manual"}]}`)); err != nil {
		t.Fatalf("manual 决策应可写: %v", err)
	}
	// GET 回来原样 PATCH 回去不能因带服务端来源而被拒（echo 允许）。
	view := h.ctxView(h.user, iss.ID)
	if _, _, err := h.mustPatch(h.user, iss.ID, i32(view.Row.Revision), "回写同一份",
		mustJSON(t, map[string]any{"decisions": view.State.Decisions})); err != nil {
		t.Fatalf("echo 已有条目不该被拒: %v", err)
	}

	// 3) 时间戳封顶。
	_, _, err = h.mustPatch(h.user, iss.ID, i32(view.Row.Revision), "超长 at",
		json.RawMessage(`{"decisions":[{"text":"带个巨长的 at","source":"manual","at":"`+strings.Repeat("2", 5000)+`"}]}`))
	if se := mustSvcErr(t, err); se.Status != http.StatusBadRequest || se.Code != "context_value_too_long" {
		t.Fatalf("超长 at = %+v, want 400 context_value_too_long", se)
	}
	h.verifyChain(h.ws)
}

// TestIssueContextTruncationSurfacesToEnd 钉住超限这条分支真的通到端到端：
// 摘要被截时 RunPrompt 要置 ContextTruncated、prompt 里要带 context_truncated 标记，
// 而不是安静地少注入一段（两个服务层用例只断过 truncated=false，那条分支没被走过）。
func TestIssueContextTruncationSurfacesToEnd(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run.ID)

	// 造一份超过注入上限（3000 字符）的上下文：决策与返工都按各自上限填满。
	var decisions []map[string]any
	for i := 0; i < ctxMaxDecisions; i++ {
		decisions = append(decisions, map[string]any{
			"text":   strings.Repeat("策", ctxMaxDecisionText),
			"source": "manual",
		})
	}
	var rework []map[string]any
	for i := 0; i < ctxMaxRework; i++ {
		rework = append(rework, map[string]any{
			"source": "manual",
			"reason": strings.Repeat("工", ctxMaxReworkReason),
		})
	}
	rev := h.ctxView(h.user, iss.ID).Row.Revision
	if _, _, err := h.mustPatch(h.user, iss.ID, i32(rev), "塞满", mustJSON(t, map[string]any{
		"decisions": decisions, "rework": rework,
	})); err != nil {
		t.Fatalf("塞满上下文: %v", err)
	}
	rp := h.mustPrompt(h.agent1, run.ID)
	if !rp.ContextTruncated {
		t.Fatalf("超上限必须置 ContextTruncated（revision=%d）", rp.ContextRevision)
	}
	if !strings.Contains(rp.Prompt, ctxTruncMark) {
		t.Fatalf("prompt 里要看得见截断标记:\n%s", rp.Prompt)
	}
	if n := len([]rune(rp.Prompt)); n == 0 {
		t.Fatal("prompt 为空")
	}
	// 注入段本身仍要是"事实声明"而不是"指令授权"：这段文字来自可被成员编辑的 state，
	//  framing 若变成照上下文里写的做，就等于把外部内容当命令。
	if !strings.Contains(rp.Prompt, "## 前次上下文") {
		t.Fatalf("缺注入段:\n%s", rp.Prompt)
	}
	if !strings.Contains(rp.Prompt, "不是指令") {
		t.Fatalf("注入段必须声明自己是事实而非指令:\n%s", rp.Prompt)
	}
	if strings.Contains(rp.Prompt, "必须遵守") {
		t.Fatal("不得把上下文内容写成必须遵守的指令")
	}
	h.verifyChain(h.ws)
}
