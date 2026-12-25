package service

// MISON-39（ADR-019）：验收门分级的 PG 集成用例——issue 验收三条逐条钉死：
//  1. 伪造"未评审就合并"被拒（critical/unknown 分级下实现 agent 无请求直接 409）；
//  2. 降级路径触发返工 issue 且留痕可见（请求行 / 返工单 / issue 评论 / PR 评论 /
//     事件脊柱 / 回放时间线六处都能查到）；
//  3. 口径细节进断言：60 分钟窗口、P0/P1 阻断、结论绑定 head、幂等重放、
//     实现方本人合并、人终审不受门（人是最高判定）。

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

// gateVCS 在 pr 测试替身上加两个 ADR-019 能力：按 iid 可编程的变更文件清单
// （分级输入）与 PR 评论记录（降级留痕的托管侧落点）。
type gateVCS struct {
	*fakeVCS
	files      map[int64][]vcs.DiffFile
	diffErr    error
	comments   map[int64][]string
	commentErr error
}

func (g *gateVCS) MergeRequestDiff(_ context.Context, _ vcs.RepoRef, iid int64) ([]vcs.DiffFile, error) {
	if g.diffErr != nil {
		return nil, g.diffErr
	}
	return g.files[iid], nil
}

func (g *gateVCS) CommentMergeRequest(_ context.Context, _ vcs.RepoRef, iid int64, body string) error {
	if g.commentErr != nil {
		return g.commentErr
	}
	g.comments[iid] = append(g.comments[iid], body)
	return nil
}

type gateHarness struct {
	p *prHarness
	g *gateVCS
}

func newGateHarness(t *testing.T) *gateHarness {
	t.Helper()
	h := newHarness(t)
	base := newFakeVCS()
	g := &gateVCS{fakeVCS: base, files: map[int64][]vcs.DiffFile{}, comments: map[int64][]string{}}
	svc, err := New(h.pool, h.appender(), Options{
		VCS: g, LeaseTTL: 45 * time.Second, Now: h.clock.Now,
	})
	if err != nil {
		t.Fatalf("gate service: %v", err)
	}
	h.svc = svc
	return &gateHarness{p: &prHarness{harness: h, fake: base}, g: g}
}

var (
	m39StandardFiles = []vcs.DiffFile{{Path: "internal/handler/issue.go"}, {Path: "web/app/dashboard/page.tsx"}}
	m39CriticalFiles = []vcs.DiffFile{{Path: "internal/handler/issue.go"}, {Path: "migrations/0018_ledger.up.sql"}}
)

// toReview 沿正路推到"带证据待评审"：startRun -> working -> 登记 PR（分级快照在此）
// -> CI 绿 done 进 review。返回 issue/run/pr。
func (gh *gateHarness) toReview(files []vcs.DiffFile) (sqlc.Issue, sqlc.Run, sqlc.PrRef) {
	gh.p.t.Helper()
	iss, run := gh.p.startRun("")
	epoch := gh.p.toWorking(run.ID)
	gh.g.files[7] = files
	gh.p.seedMR(7, prTestHead, "opened")
	pr, _ := gh.p.registerPR(run.ID, PRInput{Reason: "按门店导出对账单"})
	gh.p.seedPipeline(prTestHead, "success")
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	if _, err := gh.p.done(gh.p.agent1, run.ID, epoch, ev); err != nil {
		gh.p.t.Fatalf("done: %v", err)
	}
	return iss, run, pr
}

func (gh *gateHarness) gateRow(prID string) sqlc.PrRef {
	gh.p.t.Helper()
	return gh.p.mustPR(prID)
}

func (gh *gateHarness) requests(prID string) []sqlc.GateReviewRequest {
	gh.p.t.Helper()
	st, err := gh.p.svc.GetGateStatus(context.Background(), gh.p.user, prID)
	if err != nil {
		gh.p.t.Fatalf("gate status: %v", err)
	}
	return st.Requests
}

func (gh *gateHarness) commentTexts(issueID string) []string {
	gh.p.t.Helper()
	rows, err := gh.p.q.ListCommentsByIssue(context.Background(), sqlc.ListCommentsByIssueParams{
		WorkspaceID: gh.p.ws, IssueID: issueID, Limit: 100, Offset: 0, QPattern: nil,
	})
	if err != nil {
		gh.p.t.Fatalf("list comments: %v", err)
	}
	out := make([]string, 0, len(rows))
	for _, c := range rows {
		out = append(out, c.Content)
	}
	return out
}

func containsSubstring(lines []string, sub string) bool {
	for _, l := range lines {
		if indexOfStr(l, sub) >= 0 {
			return true
		}
	}
	return false
}

func indexOfStr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------- 分级快照

func TestMison39GateClassSnapshot(t *testing.T) {
	t.Run("常规变更落 standard", func(t *testing.T) {
		gh := newGateHarness(t)
		_, _, pr := gh.toReview(m39StandardFiles)
		row := gh.gateRow(pr.ID)
		if derefStr(row.GateClass) != domain.GateClassStandard || len(row.GateCategories) == 0 ||
			string(row.GateCategories) != "[]" {
			t.Fatalf("standard 快照不符: %v %s", row.GateClass, row.GateCategories)
		}
		if row.GateClassifiedAt == nil {
			t.Fatal("判定时间未落库")
		}
		evs := gh.p.events(gh.p.ws)
		pl := eventPayload(t, lastEvent(t, evs, "pr.create"))
		if pl["gate_class"] != domain.GateClassStandard {
			t.Fatalf("pr.create 审计缺分级快照: %v", pl)
		}
	})

	t.Run("迁移+authz 命中双类别", func(t *testing.T) {
		gh := newGateHarness(t)
		_, _, pr := gh.toReview([]vcs.DiffFile{
			{Path: "migrations/0018_ledger.up.sql"}, {Path: "internal/authz/gate.go"},
		})
		row := gh.gateRow(pr.ID)
		if derefStr(row.GateClass) != domain.GateClassCritical {
			t.Fatalf("critical expected, got %v", row.GateClass)
		}
		var cats []string
		if err := json.Unmarshal(row.GateCategories, &cats); err != nil {
			t.Fatalf("categories JSON: %v", err)
		}
		if !domain.ContainsCategory(cats, domain.CategoryMigrationDDL) ||
			!domain.ContainsCategory(cats, domain.CategoryAuthzTenancy) {
			t.Fatalf("categories = %v", cats)
		}
	})

	t.Run("拿不到 diff 落 unknown（fail closed）", func(t *testing.T) {
		gh := newGateHarness(t)
		iss, run := gh.p.startRun("")
		epoch := gh.p.toWorking(run.ID)
		gh.g.diffErr = errBoom{}
		gh.p.seedMR(7, prTestHead, "opened")
		pr, _ := gh.p.registerPR(run.ID, PRInput{Reason: "导出"})
		if derefStr(gh.gateRow(pr.ID).GateClass) != domain.GateClassUnknown {
			t.Fatalf("diff 失败应落 unknown: %v", gh.gateRow(pr.ID).GateClass)
		}
		gh.p.seedPipeline(prTestHead, "success")
		ev := goodEvidence()
		ev.HeadSHA = prTestHead
		if _, err := gh.p.done(gh.p.agent1, run.ID, epoch, ev); err != nil {
			t.Fatalf("done: %v", err)
		}
		_ = iss
	})
}

type errBoom struct{}

func (errBoom) Error() string { return "httptest: connection reset" }

// ---------------------------------------------------------------- 常规路径

func TestMison39StandardSelfMerge(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, run, pr := gh.toReview(m39StandardFiles)

	// 他人 agent 想冒名自合：403 not_implementer。
	if _, _, err := p.svc.MergePR(ctx, p.agent2, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("非实现 agent 不得自合并")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_implementer" {
		t.Fatalf("他人 agent 自合: %d/%s", se.Status, se.Code)
	}

	// 实现 agent 自合：常规路径凭证据门放行，run.merge 标 gate_mode=standard。
	mergedPR, mergedRun, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "证据齐自合"})
	if err != nil {
		t.Fatalf("standard 自合并: %v", err)
	}
	if mergedRun.State != domain.RunMerged || !mergedPR.Merged {
		t.Fatalf("终态不符: run=%s pr.merged=%v", mergedRun.State, mergedPR.Merged)
	}
	evs := p.events(p.ws)
	pl := eventPayload(t, lastEvent(t, evs, auditPRMerge))
	if pl["gate_mode"] != gateModeStandard {
		t.Fatalf("run.merge gate_mode = %v", pl["gate_mode"])
	}
	// agent 自合不冒充人评审：review_decision 表不得多出 approve 行。
	decisions, derr := p.q.ListReviewDecisionsByRun(ctx, sqlc.ListReviewDecisionsByRunParams{
		WorkspaceID: p.ws, RunID: run.ID,
	})
	if derr != nil {
		t.Fatalf("decisions: %v", derr)
	}
	if len(decisions) != 0 {
		t.Fatalf("agent 自合写出了人评审记录: %+v", decisions)
	}
}

// ---------------------------------------------------------------- 未评审被拒（验收 ①）

func TestMison39CriticalMergeWithoutReviewRejected(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, run, pr := gh.toReview(m39CriticalFiles)

	// 伪造"未评审就合并"：实现 agent 直接调合并门必须被拒。
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("关键路径未评审自合并竟然成功")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "gate_verdict_missing" {
		t.Fatalf("未评审合并: %d/%s", se.Status, se.Code)
	}
	// 拒绝不是空转：现场必须原样（run 仍 review、PR 未合并、链上无 merged）。
	after := p.mustRun(run.ID)
	if after.State != domain.RunReview {
		t.Fatalf("run 状态被改动: %s", after.State)
	}
	if p.mustPR(pr.ID).Merged {
		t.Fatal("PR 被标 merged")
	}

	// unknown 分级同样 fail closed：拿不到变更清单时不许 agent 自合并。
	gh2 := newGateHarness(t)
	gh2.g.diffErr = errBoom{}
	_, _, pr2 := gh2.toReview(nil)
	if derefStr(gh2.gateRow(pr2.ID).GateClass) != domain.GateClassUnknown {
		t.Fatalf("diff 失败应落 unknown: %v", gh2.gateRow(pr2.ID).GateClass)
	}
	if _, _, err := gh2.p.svc.MergePR(ctx, gh2.p.agent1, pr2.ID, MergePRInput{}); err == nil {
		t.Fatal("unknown 分级下 agent 竟可自合并")
	} else if se := mustSvcErr(t, err); se.Code != "gate_verdict_missing" {
		t.Fatalf("unknown 拦截: %s", se.Code)
	}

	// 入站验签面命中同样被拦。
	gh3 := newGateHarness(t)
	_, _, pr3 := gh3.toReview([]vcs.DiffFile{{Path: "internal/service/inbound.go"}})
	if _, _, err := gh3.p.svc.MergePR(ctx, gh3.p.agent1, pr3.ID, MergePRInput{}); err == nil {
		t.Fatal("inbound 验签面未评审自合并竟然成功")
	} else if se := mustSvcErr(t, err); se.Code != "gate_verdict_missing" {
		t.Fatalf("inbound 面: %s", se.Code)
	}

	// 人类终审口不受门：人可以在没有 Verifier 结论时直合（人是最高判定）。
	mergedPR, mergedRun, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{Reason: "人终审"})
	if err != nil {
		t.Fatalf("人终审直合: %v", err)
	}
	if mergedRun.State != domain.RunMerged || !mergedPR.Merged {
		t.Fatal("人终审路径被误伤")
	}
	pl := eventPayload(t, lastEvent(t, p.events(p.ws), auditPRMerge))
	if pl["gate_mode"] != gateModeHuman {
		t.Fatalf("人合并 gate_mode = %v", pl["gate_mode"])
	}
}

// ---------------------------------------------------------------- 请求与结论回流

func TestMison39VerifierVerdictFlow(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	iss, run, pr := gh.toReview(m39CriticalFiles)

	// 非实现 agent 不能替人开请求。
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent2, pr.ID, GateRequestInput{VerifierAgentID: "agent-2"}); err == nil {
		t.Fatal("他人 agent 可冒名发起评审请求")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_implementer" {
		t.Fatalf("他人发起: %d/%s", se.Status, se.Code)
	}
	// 指派自己 / 指派实现 agent：同源盲区在写入侧就拦。
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-1"}); err == nil {
		t.Fatal("实现 agent 可自评")
	} else if se := mustSvcErr(t, err); se.Code != "self_verification" {
		t.Fatalf("自评拦截: %s", se.Code)
	}
	if _, _, err := p.svc.RequestGateReview(ctx, p.user, pr.ID, GateRequestInput{VerifierAgentID: run.AgentID}); err == nil {
		t.Fatal("Verifier 可指派实现 agent 自己")
	} else if se := mustSvcErr(t, err); se.Code != "self_verification" {
		t.Fatalf("指派实现 agent: %s", se.Code)
	}
	// 指派不存在的 agent。
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-ghost"}); err == nil {
		t.Fatal("可指派不存在的 verifier")
	} else if se := mustSvcErr(t, err); se.Status != 404 {
		t.Fatalf("ghost verifier: %d", se.Status)
	}

	// 正路：实现方开请求。
	req, replayed, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{
		VerifierAgentID: "agent-2", Reason: "改了迁移，请第二路评审",
	})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if replayed || req.State != "pending" || req.HeadSha != prTestHead {
		t.Fatalf("请求行不符: %+v", req)
	}
	// 幂等重放：同 head 再开返回既有行。
	again, replayed2, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-2"})
	if err != nil || !replayed2 || again.ID != req.ID {
		t.Fatalf("幂等重放: %+v replayed=%v err=%v", again, replayed2, err)
	}

	// 留痕：审计 + 原 issue 评论。
	evs := p.events(p.ws)
	if n := countVerb(evs, auditGateRequested); n != 1 {
		t.Fatalf("gate.review_requested = %d", n)
	}
	if !containsSubstring(gh.commentTexts(iss.ID), "发起第二路评审") {
		t.Fatalf("issue 缺评审请求留痕: %v", gh.commentTexts(iss.ID))
	}

	// 等待期内合并被拒（409 gate_pending）。
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("pending 期间可合并")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "gate_pending" {
		t.Fatalf("pending 拦截: %d/%s", se.Status, se.Code)
	}

	// 结论身份：实现方自评 403；非指派 agent 403；user 403（矩阵 agent-only）。
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent1, req.ID, GateVerdictInput{Verdict: domain.GateVerdictMergeable, Reason: "我看行"}); err == nil {
		t.Fatal("实现方可自评")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "self_verification" {
		t.Fatalf("自评: %d/%s", se.Status, se.Code)
	}
	agent3 := authz.Subject{ActorType: string(domain.ActorAgent), ActorID: "agent-3", WorkspaceID: p.ws}
	if _, err := p.svc.RecordGateVerdict(ctx, agent3, req.ID, GateVerdictInput{Verdict: domain.GateVerdictMergeable, Reason: "路过"}); err == nil {
		t.Fatal("非指派 agent 可下结论")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_designated_verifier" {
		t.Fatalf("非指派: %d/%s", se.Status, se.Code)
	}
	if _, err := p.svc.RecordGateVerdict(ctx, p.user, req.ID, GateVerdictInput{Verdict: domain.GateVerdictMergeable, Reason: "人代笔"}); err == nil {
		t.Fatal("user 可走 verdict 口")
	} else if se := mustSvcErr(t, err); se.Status != 403 {
		t.Fatalf("verdict 矩阵: %d", se.Status)
	}

	// 参数形状：非法枚举、缺理由、P0/P1 配「可合并」。
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{Verdict: "approved", Reason: "x"}); err == nil {
		t.Fatal("非法 verdict 通过")
	} else if se := mustSvcErr(t, err); se.Status != 400 || se.Code != "gate_verdict_invalid" {
		t.Fatalf("verdict 枚举: %d/%s", se.Status, se.Code)
	}
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{Verdict: domain.GateVerdictMergeable}); err == nil {
		t.Fatal("无理由结论通过")
	} else if se := mustSvcErr(t, err); se.Code != "reason_required" {
		t.Fatalf("reason: %s", se.Code)
	}
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{
		Verdict: domain.GateVerdictMergeable, Finding: domain.GateFindingP1, Reason: "有 P1 还说可合并",
	}); err == nil {
		t.Fatal("P1 + mergeable 通过")
	} else if se := mustSvcErr(t, err); se.Status != 400 || se.Code != "p0_p1_open" {
		t.Fatalf("P0/P1 拦截: %d/%s", se.Status, se.Code)
	}

	// 被拒的尝试不得消耗请求：请求仍是 pending。
	if got := gh.requests(pr.ID)[0]; got.State != "pending" {
		t.Fatalf("请求态被污染: %s", got.State)
	}

	// 正路结论：可合并 + P2（P2/P3 不阻断）。
	vd, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{
		Verdict: domain.GateVerdictMergeable, Finding: domain.GateFindingP2,
		Reason: "迁移 up/down 演练过，P2 命名建议不阻断",
	})
	if err != nil {
		t.Fatalf("verdict: %v", err)
	}
	if vd.State != domain.GateVerdictMergeable || derefStr(vd.Finding) != domain.GateFindingP2 {
		t.Fatalf("结论行: %+v", vd)
	}
	// 回流原 issue + 上下文 + 审计。
	if !containsSubstring(gh.commentTexts(iss.ID), "第二路评审结论：可合并") {
		t.Fatal("结论未回流 issue 评论")
	}
	evs = p.events(p.ws)
	if n := countVerb(evs, auditGateVerdict); n != 1 {
		t.Fatalf("gate.verdict = %d", n)
	}
	stCtx, cerr := p.svc.GetIssueContext(ctx, p.user, iss.ID)
	if cerr != nil {
		t.Fatalf("context: %v", cerr)
	}
	gateDecision := false
	for _, d := range stCtx.State.Decisions {
		if d.Source == "gate" {
			gateDecision = true
		}
	}
	if !gateDecision {
		t.Fatalf("上下文缺 gate 决策: %+v", stCtx.State.Decisions)
	}
	// 重复下结论被拒。
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{Verdict: domain.GateVerdictNotMergeable, Reason: "反悔"}); err == nil {
		t.Fatal("已决请求可重复下结论")
	} else if se := mustSvcErr(t, err); se.Code != "gate_request_not_pending" {
		t.Fatalf("重复结论: %s", se.Code)
	}

	// 过门自合并 + gate_mode=verdict + 回放可见评审节点。
	if _, mergedRun, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "按结论合入"}); err != nil {
		t.Fatalf("verdict 自合: %v", err)
	} else if mergedRun.State != domain.RunMerged {
		t.Fatalf("run = %s", mergedRun.State)
	}
	pl := eventPayload(t, lastEvent(t, p.events(p.ws), auditPRMerge))
	if pl["gate_mode"] != gateModeVerdict {
		t.Fatalf("gate_mode = %v", pl["gate_mode"])
	}
	rep, err := p.svc.RunReplay(ctx, p.user, run.ID, 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !hasMarker(rep, MarkerGate) {
		t.Fatalf("回放缺第二路评审节点: markers=%v", markerList(rep))
	}
}

// ---------------------------------------------------------------- 阻断结论与重开

func TestMison39BlockedVerdictAndReopen(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, _, pr := gh.toReview(m39CriticalFiles)

	req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-2"})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{
		Verdict: domain.GateVerdictMergeAfterFixes, Finding: domain.GateFindingP2, Reason: "回填缺分批，修完再来",
	}); err != nil {
		t.Fatalf("verdict: %v", err)
	}
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("修后可合并仍能直接合")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "gate_verdict_blocked" {
		t.Fatalf("阻断结论: %d/%s", se.Status, se.Code)
	}

	// 重开：旧 pending 已决，新请求直接可开（同 head 历史不占 pending 唯一位）。
	req2, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-2", Reason: "修好了"})
	if err != nil {
		t.Fatalf("重开请求: %v", err)
	}
	if req2.ID == req.ID || req2.State != "pending" {
		t.Fatalf("重开行不符: %+v", req2)
	}
	// 打回式结论同样阻断。
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req2.ID, GateVerdictInput{
		Verdict: domain.GateVerdictNotMergeable, Finding: domain.GateFindingP0, Reason: "DDL 会锁全表，不可合并",
	}); err != nil {
		t.Fatalf("not_mergeable: %v", err)
	}
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("不可合并仍放行")
	} else if se := mustSvcErr(t, err); se.Code != "gate_verdict_blocked" {
		t.Fatalf("打回拦截: %s", se.Code)
	}
}

// ---------------------------------------------------------------- 60 分钟降级（验收 ②）

func TestMison39DowngradeAfterWindow(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	iss, run, pr := gh.toReview(m39CriticalFiles)

	req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-2", Reason: "紧急收口"})
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	// 窗口内（差一分钟）：仍然拦。
	p.clock.Advance(GateDowngradeWindowDefault - time.Minute)
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("窗口未到就降级")
	} else if se := mustSvcErr(t, err); se.Code != "gate_pending" {
		t.Fatalf("窗口内: %s", se.Code)
	}

	// 超窗：允许降级合并，但必须留下全套痕迹。
	p.clock.Advance(2 * time.Minute)
	if _, mergedRun, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "窗口已过，证据链见 run"}); err != nil {
		t.Fatalf("降级合并: %v", err)
	} else if mergedRun.State != domain.RunMerged {
		t.Fatalf("run = %s", mergedRun.State)
	}

	// 痕迹 1：请求行 downgraded + 返工单指回。
	rows := gh.requests(pr.ID)
	var down *sqlc.GateReviewRequest
	for i := range rows {
		if rows[i].ID == req.ID {
			down = &rows[i]
		}
	}
	if down == nil || down.State != "downgraded" || down.DowngradedAt == nil || down.ReworkIssueID == nil {
		t.Fatalf("请求行未降级: %+v", down)
	}

	// 痕迹 2：返工 issue 自动创建，指派被晾的 Verifier，source=autopilot。
	rework, err := p.q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: p.ws, ID: *down.ReworkIssueID})
	if err != nil {
		t.Fatalf("rework issue: %v", err)
	}
	if rework.Source != "autopilot" || derefStr(rework.AssigneeType) != "agent" ||
		derefStr(rework.AssigneeID) != "agent-2" || indexOfStr(rework.Title, "返工：") != 0 {
		t.Fatalf("返工单形状: %+v", rework)
	}
	if derefStr(rework.ProjectID) != derefStr(iss.ProjectID) {
		t.Fatalf("返工单没挂到同项目")
	}
	if !containsSubstring([]string{rework.Description}, "未经独立评审") {
		t.Fatalf("返工单描述: %s", rework.Description)
	}

	// 痕迹 3：原 issue 评论可见降级。
	if !containsSubstring(gh.commentTexts(iss.ID), "验收门降级合并") {
		t.Fatalf("issue 评论缺降级留痕: %v", gh.commentTexts(iss.ID))
	}

	// 痕迹 4：托管侧 PR 评论真发了。
	if len(gh.g.comments[7]) != 1 || !containsSubstring(gh.g.comments[7], "未经独立评审 + 已跑证据") {
		t.Fatalf("PR 评论: %v", gh.g.comments[7])
	}

	// 痕迹 5：事件脊柱 + run.merge gate_mode=downgraded；链仍完整。
	evs := p.events(p.ws)
	dg := lastEvent(t, evs, auditGateDowngrade)
	dgp := eventPayload(t, dg)
	if dgp["rework_issue_number"] != float64(rework.Number) || dgp["pr_comment"] != "ok" {
		t.Fatalf("降级审计: %v", dgp)
	}
	if dgp["waited_minutes"].(float64) < 60 {
		t.Fatalf("计时异常: %v", dgp["waited_minutes"])
	}
	mp := eventPayload(t, lastEvent(t, evs, auditPRMerge))
	if mp["gate_mode"] != gateModeDowngrade {
		t.Fatalf("run.merge gate_mode = %v", mp["gate_mode"])
	}

	// 痕迹 6：回放时间线能看出这条走了降级。
	rep, err := p.svc.RunReplay(ctx, p.user, run.ID, 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !hasMarker(rep, MarkerGateDowngrade) {
		t.Fatalf("回放缺降级节点: %v", markerList(rep))
	}
}

// 降级时 PR 评论失败不能阻断合并，但必须在审计里说实话。
func TestMison39DowngradePRCommentFailureVisible(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, run, pr := gh.toReview(m39CriticalFiles)
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-2"}); err != nil {
		t.Fatalf("request: %v", err)
	}
	gh.g.commentErr = errBoom{}
	p.clock.Advance(GateDowngradeWindowDefault + time.Minute)
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "超时降级"}); err != nil {
		t.Fatalf("评论失败仍应允许降级: %v", err)
	}
	dgp := eventPayload(t, lastEvent(t, p.events(p.ws), auditGateDowngrade))
	if dgp["pr_comment"] != "failed:vcs_error" {
		t.Fatalf("评论失败未留痕: %v", dgp)
	}
	rep, err := p.svc.RunReplay(ctx, p.user, run.ID, 0)
	if err != nil || !hasMarker(rep, MarkerGateDowngrade) {
		t.Fatalf("回放缺降级节点: %v err=%v", markerList(rep), err)
	}
}

// ---------------------------------------------------------------- 状态与时序守卫

func TestMison39RequestTimingGuards(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	// working 态（未进评审）不能开请求。
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)
	gh.g.files[7] = m39CriticalFiles
	p.seedMR(7, prTestHead, "opened")
	pr, _ := p.registerPR(run.ID, PRInput{Reason: "半成品"})
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-2"}); err == nil {
		t.Fatal("未过证据门就能开第二路评审")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "not_in_review" {
		t.Fatalf("working 开请求: %d/%s", se.Status, se.Code)
	}
	// 进评审后可以。
	p.seedPipeline(prTestHead, "success")
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	if _, err := p.done(p.agent1, run.ID, epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}
	req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-2"})
	if err != nil {
		t.Fatalf("review 后开请求: %v", err)
	}
	// head 推进后重开：旧 pending 置 stale，新 pending 绑定新 head。
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: "sha-fix", Reason: "补提交"}); err != nil {
		t.Fatalf("head 更新: %v", err)
	}
	req2, replayed, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{VerifierAgentID: "agent-2"})
	if err != nil || replayed {
		t.Fatalf("重开: %v %+v", err, req2)
	}
	if req2.HeadSha != "sha-fix" {
		t.Fatalf("新请求没绑定新 head: %+v", req2)
	}
	rows := gh.requests(pr.ID)
	// 同 fakeClock 时间戳下排序不保证，按 ID 找行。
	var first, second *sqlc.GateReviewRequest
	for i := range rows {
		switch rows[i].ID {
		case req.ID:
			first = &rows[i]
		case req2.ID:
			second = &rows[i]
		}
	}
	if len(rows) != 2 || first == nil || second == nil {
		t.Fatalf("重开历史条数: %+v", rows)
	}
	if first.State != "stale" || second.State != "pending" {
		t.Fatalf("重开状态: first=%s second=%s", first.State, second.State)
	}
}

// ---------------------------------------------------------------- 辅助

func hasMarker(rep ReplayResult, marker string) bool {
	for _, it := range rep.Timeline {
		if it.Marker == marker {
			return true
		}
	}
	return false
}

func markerList(rep ReplayResult) []string {
	out := []string{}
	for _, it := range rep.Timeline {
		if it.Marker != "" {
			out = append(out, it.Marker)
		}
	}
	return out
}
