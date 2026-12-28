package service

// MISON-39（ADR-019）：验收门分级的 PG 集成用例——issue 验收三条 + 返修五条逐条钉死：
//  1. 伪造"未评审就合并"被拒（critical/unknown 分级下实现 agent 无请求直接 409）；
//  2. 降级路径触发返工 issue 且留痕可见（请求行 / 返工单 / issue 评论 / PR 留痕投递 /
//     事件脊柱 / 回放时间线都能查到）；
//  3. 口径细节进断言：60 分钟窗口、P0/P1 阻断、结论绑定 head、幂等重放、
//     实现方本人合并、人终审不受门（人是最高判定）。
// 返修（Verifier 修后可合并轮）：
//  - 分级清单走 ChangeFilesProvider：rename 旧路径参与判定、截断清单 fail closed；
//  - 降级窗口绑定 head：head 推进旧 pending 作废，旧窗口不许替新 head 降级；
//  - Verifier 绑定项目配置 + harness 异构核验（未配置/同 harness/自指一律拒）；
//  - PR 留痕改为合并提交成功后的持久投递（outbox），合并失败不留假痕迹；
//  - 打回类结论自动把 run 退回队列并落返工上下文（不经人手）。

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

// gateVCS 在 pr 测试替身上加三个 ADR-019 能力：变更文件清单（分级输入，含 rename
// 旧路径与 overflow 截断语义）、PR 评论记录（降级留痕的托管侧落点）。
type gateVCS struct {
	*fakeVCS
	files           map[int64][]vcs.DiffFile
	changesOverride map[int64]vcs.ChangeFiles
	diffErr         error
	comments        map[int64][]string
	commentErr      error
}

func (g *gateVCS) MergeRequestDiff(_ context.Context, _ vcs.RepoRef, iid int64) ([]vcs.DiffFile, error) {
	if g.diffErr != nil {
		return nil, g.diffErr
	}
	return g.files[iid], nil
}

// MergeRequestChangeFiles 按真实适配器的口径返回清单：rename 的旧路径也在 Paths 里，
// Complete 反映 overflow；changesOverride 可直接投放截断/异常形状。
func (g *gateVCS) MergeRequestChangeFiles(_ context.Context, _ vcs.RepoRef, iid int64) (vcs.ChangeFiles, error) {
	if g.diffErr != nil {
		return vcs.ChangeFiles{}, g.diffErr
	}
	if c, ok := g.changesOverride[iid]; ok {
		return c, nil
	}
	seen := map[string]bool{}
	var paths []string
	for _, f := range g.files[iid] {
		for _, p := range []string{f.Path, f.OldPath} {
			if p != "" && !seen[p] {
				seen[p] = true
				paths = append(paths, p)
			}
		}
	}
	return vcs.ChangeFiles{Paths: paths, Complete: true}, nil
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

// newGateHarness 默认把项目 Verifier 配成 agent-2（codex），实现 agent-1 配
// claude-code——异构成立，正路可直接走；反例用例显式改绑/清配置。
func newGateHarness(t *testing.T) *gateHarness {
	t.Helper()
	h := newHarness(t)
	// MISON-45：门用例的正路前提是「管理员预置的受信 repo」——预置 (gitlab, g/p)
	// 这条受信行，registerPR 的默认 URL 复用它；未受信自建行的负向用例另见
	// mison45_trust_pg_test.go。
	h.seedTrustedDefaultRepo()
	base := newFakeVCS()
	g := &gateVCS{fakeVCS: base, files: map[int64][]vcs.DiffFile{},
		changesOverride: map[int64]vcs.ChangeFiles{}, comments: map[int64][]string{}}
	svc, err := New(h.pool, h.appender(), Options{
		VCS: g, LeaseTTL: 45 * time.Second, Now: h.clock.Now,
	})
	if err != nil {
		t.Fatalf("gate service: %v", err)
	}
	h.svc = svc
	gh := &gateHarness{p: &prHarness{harness: h, fake: base}, g: g}
	gh.p.pid = h.project().ID // 预建项目：Verifier 绑定要有落点
	gh.bindVerifier("agent-2")
	gh.setHarness("agent-1", "claude-code")
	gh.setHarness("agent-2", "codex")
	return gh
}

func (gh *gateHarness) bindVerifier(agentID string) {
	gh.p.t.Helper()
	var v any
	if agentID != "" {
		v = agentID
	}
	if _, err := gh.p.pool.Exec(context.Background(),
		`UPDATE project SET verifier_agent_id=$1 WHERE workspace_id=$2 AND id=$3`, v, gh.p.ws, gh.p.pid); err != nil {
		gh.p.t.Fatalf("bind verifier: %v", err)
	}
}

func (gh *gateHarness) setHarness(agentID, harness string) {
	gh.p.t.Helper()
	var v any
	if harness != "" {
		v = harness
	}
	if _, err := gh.p.pool.Exec(context.Background(),
		`UPDATE agent SET harness=$1 WHERE workspace_id=$2 AND id=$3`, v, gh.p.ws, agentID); err != nil {
		gh.p.t.Fatalf("set harness: %v", err)
	}
}

var (
	// MISON-48：internal/handler/issue.go 已是指名信任根（source 服务端收口），"常规"样本
	// 换成不含任何目录模式的 dashboard.go——与 domain 侧 acceptance_test 的同步替换一致。
	m39StandardFiles = []vcs.DiffFile{{Path: "internal/handler/dashboard.go"}, {Path: "web/app/dashboard/page.tsx"}}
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

func (gh *gateHarness) requestRow(id string) sqlc.GateReviewRequest {
	gh.p.t.Helper()
	row, err := gh.p.q.GetGateRequest(context.Background(), sqlc.GetGateRequestParams{
		WorkspaceID: gh.p.ws, ID: id,
	})
	if err != nil {
		gh.p.t.Fatalf("gate request %s: %v", id, err)
	}
	return row
}

func (gh *gateHarness) deliveryRow(gateRequestID string) (sqlc.GatePrDelivery, bool) {
	gh.p.t.Helper()
	row, err := gh.p.q.GetGateDeliveryByRequest(context.Background(), sqlc.GetGateDeliveryByRequestParams{
		WorkspaceID: gh.p.ws, GateRequestID: gateRequestID,
	})
	if err != nil {
		return sqlc.GatePrDelivery{}, false
	}
	return row, true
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

	// 返修 P1-1 绕过场景 ①：把 authz 文件改名成无害路径——只看 new_path 会判 standard，
	// 分级必须同时读 rename 旧路径。
	t.Run("rename 旧路径参与分级（绕过被拒）", func(t *testing.T) {
		gh := newGateHarness(t)
		_, _, pr := gh.toReview([]vcs.DiffFile{{
			Path: "internal/handler/cleaned.go", OldPath: "internal/authz/gate.go", RenamedFile: true,
		}})
		row := gh.gateRow(pr.ID)
		if derefStr(row.GateClass) != domain.GateClassCritical {
			t.Fatalf("rename 绕过未被识别: class=%v", row.GateClass)
		}
		var cats []string
		if err := json.Unmarshal(row.GateCategories, &cats); err != nil {
			t.Fatalf("categories JSON: %v", err)
		}
		if !domain.ContainsCategory(cats, domain.CategoryAuthzTenancy) {
			t.Fatalf("categories = %v", cats)
		}
		// 关键路径未被识别的话这里就能自合并——用拒绝结果反证分级正确。
		if _, _, err := gh.p.svc.MergePR(context.Background(), gh.p.agent1, pr.ID, MergePRInput{}); err == nil {
			t.Fatal("rename 到 authz 的变更未走第二路评审就合并了")
		}
	})

	// 返修 P1-1 绕过场景 ②：巨型 diff 被截断（GitLab overflow / Gitee 分页触顶）——
	// 部分清单不能当"完整清单里没有关键文件"用，按 unknown fail closed。
	t.Run("清单截断按 unknown fail closed", func(t *testing.T) {
		gh := newGateHarness(t)
		iss, run := gh.p.startRun("")
		epoch := gh.p.toWorking(run.ID)
		gh.g.changesOverride[7] = vcs.ChangeFiles{Paths: []string{"web/app/page.tsx"}, Complete: false}
		gh.p.seedMR(7, prTestHead, "opened")
		pr, _ := gh.p.registerPR(run.ID, PRInput{Reason: "超大 diff"})
		if derefStr(gh.gateRow(pr.ID).GateClass) != domain.GateClassUnknown {
			t.Fatalf("截断清单应落 unknown: %v", gh.gateRow(pr.ID).GateClass)
		}
		gh.p.seedPipeline(prTestHead, "success")
		ev := goodEvidence()
		ev.HeadSHA = prTestHead
		if _, err := gh.p.done(gh.p.agent1, run.ID, epoch, ev); err != nil {
			t.Fatalf("done: %v", err)
		}
		if _, _, err := gh.p.svc.MergePR(context.Background(), gh.p.agent1, pr.ID, MergePRInput{}); err == nil {
			t.Fatal("截断清单下 agent 竟可自合并")
		} else if se := mustSvcErr(t, err); se.Code != "gate_verdict_missing" {
			t.Fatalf("截断拦截: %s", se.Code)
		}
		_ = iss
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

	// 真实门实现文件（返修 P1-1 点名）：service/run.go / service/pr.go 属状态机与
	// 合并门实现面，必须落 critical，不接受"目录前缀没命中就 standard"。
	gh4 := newGateHarness(t)
	_, _, pr4 := gh4.toReview([]vcs.DiffFile{{Path: "internal/service/run.go"}, {Path: "internal/service/pr.go"}})
	if derefStr(gh4.gateRow(pr4.ID).GateClass) != domain.GateClassCritical {
		t.Fatalf("门实现文件应落 critical: %v", gh4.gateRow(pr4.ID).GateClass)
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

// ---------------------------------------------------------------- Verifier 绑定（返修 P1-3）

func TestMison39VerifierBinding(t *testing.T) {
	ctx := context.Background()

	t.Run("项目未配置 Verifier：请求被拒", func(t *testing.T) {
		gh := newGateHarness(t)
		_, _, pr := gh.toReview(m39CriticalFiles)
		gh.bindVerifier("")
		if _, _, err := gh.p.svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{}); err == nil {
			t.Fatal("未配置 Verifier 也能发起评审请求")
		} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "verifier_not_configured" {
			t.Fatalf("未配置: %d/%s", se.Status, se.Code)
		}
	})

	t.Run("调用方自带 Verifier：与项目配置不符被拒", func(t *testing.T) {
		gh := newGateHarness(t) // 项目配 agent-2
		_, _, pr := gh.toReview(m39CriticalFiles)
		if _, _, err := gh.p.svc.RequestGateReview(ctx, gh.p.agent1, pr.ID,
			GateRequestInput{VerifierAgentID: "agent-3"}); err == nil {
			t.Fatal("可绕过项目配置指派别的 verifier")
		} else if se := mustSvcErr(t, err); se.Status != 400 || se.Code != "verifier_mismatch" {
			t.Fatalf("自指 verifier: %d/%s", se.Status, se.Code)
		}
	})

	t.Run("harness 未配置：无法证明异构，请求被拒", func(t *testing.T) {
		gh := newGateHarness(t)
		_, _, pr := gh.toReview(m39CriticalFiles)
		gh.setHarness("agent-2", "")
		if _, _, err := gh.p.svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{}); err == nil {
			t.Fatal("空 harness 也能开第二路评审")
		} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "verifier_harness_unverified" {
			t.Fatalf("空 harness: %d/%s", se.Status, se.Code)
		}
		gh.setHarness("agent-1", "")
		gh.setHarness("agent-2", "codex")
		if _, _, err := gh.p.svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{}); err == nil {
			t.Fatal("实现方空 harness 也能开请求")
		} else if se := mustSvcErr(t, err); se.Code != "verifier_harness_unverified" {
			t.Fatalf("实现方空 harness: %s", se.Code)
		}
	})

	t.Run("同 harness：不构成第二视角，被拒", func(t *testing.T) {
		gh := newGateHarness(t)
		_, _, pr := gh.toReview(m39CriticalFiles)
		gh.setHarness("agent-2", "claude-code")
		if _, _, err := gh.p.svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{}); err == nil {
			t.Fatal("同 harness 评审通过写入侧")
		} else if se := mustSvcErr(t, err); se.Status != 400 || se.Code != "verifier_same_harness" {
			t.Fatalf("同 harness: %d/%s", se.Status, se.Code)
		}
	})

	t.Run("Verifier 不能悬空（DB 外键钉死）", func(t *testing.T) {
		gh := newGateHarness(t)
		_, _, pr := gh.toReview(m39CriticalFiles)
		// 项目 Verifier 外键（0018）杜绝脏配置：指到不存在 agent 直接落库失败。
		if _, err := gh.p.pool.Exec(ctx,
			`UPDATE project SET verifier_agent_id='agent-ghost' WHERE workspace_id=$1 AND id=$2`,
			gh.p.ws, gh.p.pid); err == nil {
			t.Fatal("外键未拦住不存在的 verifier_agent_id")
		}
		// 原配置（agent-2）仍在，请求照旧可开。
		if _, _, err := gh.p.svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{}); err != nil {
			t.Fatalf("外键回滚后请求应正常: %v", err)
		}
	})
}

// ---------------------------------------------------------------- 请求与结论回流

func TestMison39VerifierVerdictFlow(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	iss, run, pr := gh.toReview(m39CriticalFiles)

	// 非实现 agent 不能替人开请求。
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent2, pr.ID, GateRequestInput{}); err == nil {
		t.Fatal("他人 agent 可冒名发起评审请求")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_implementer" {
		t.Fatalf("他人发起: %d/%s", se.Status, se.Code)
	}
	// 项目把自己配成 Verifier：同源盲区在写入侧就拦。
	gh.bindVerifier("agent-1")
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{}); err == nil {
		t.Fatal("Verifier 可实现 agent 自己")
	} else if se := mustSvcErr(t, err); se.Code != "self_verification" {
		t.Fatalf("指派实现 agent: %s", se.Code)
	}
	gh.bindVerifier("agent-2")

	// 正路：实现方开请求（不带 verifier，服务端取项目配置）。
	req, replayed, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{
		Reason: "改了迁移，请第二路评审",
	})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if replayed || req.State != "pending" || req.HeadSha != prTestHead || req.VerifierAgentID != "agent-2" {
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
	if got := gh.requestRow(req.ID); got.State != "pending" {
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
	// mergeable 不动 run：仍停在 review 等待实现方按结论合并。
	if p.mustRun(run.ID).State != domain.RunReview {
		t.Fatalf("mergeable 结论误改 run 状态: %s", p.mustRun(run.ID).State)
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

// ---------------------------------------------------------------- 阻断结论与自动返工（返修 P1-5）

func TestMison39BlockedVerdictAutoRework(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	iss, run, pr := gh.toReview(m39CriticalFiles)

	req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{
		Verdict: domain.GateVerdictMergeAfterFixes, Finding: domain.GateFindingP1, Reason: "回填缺分批，修完再来",
	}); err != nil {
		t.Fatalf("verdict: %v", err)
	}

	// 返修 P1-5：打回不再等人转告——run 自动退回 queued，attempt+1，
	// 返工要求进 issue_context，review_decision 落下 reject（评审人=Verifier）。
	after := p.mustRun(run.ID)
	if after.State != domain.RunQueued {
		t.Fatalf("打回后 run 未回队列: %s", after.State)
	}
	if after.Attempt != run.Attempt+1 {
		t.Fatalf("attempt 未推进: %d -> %d", run.Attempt, after.Attempt)
	}
	stCtx, cerr := p.svc.GetIssueContext(ctx, p.user, iss.ID)
	if cerr != nil {
		t.Fatalf("context: %v", cerr)
	}
	reworkSeen := false
	for _, rw := range stCtx.State.Rework {
		if rw.Source == "gate" && rw.RunID == run.ID && indexOfStr(rw.Reason, "回填缺分批") >= 0 {
			reworkSeen = true
		}
	}
	if !reworkSeen {
		t.Fatalf("issue_context 缺 gate 返工要求: %+v", stCtx.State.Rework)
	}
	decisions, derr := p.q.ListReviewDecisionsByRun(ctx, sqlc.ListReviewDecisionsByRunParams{
		WorkspaceID: p.ws, RunID: run.ID,
	})
	if derr != nil || len(decisions) != 1 || decisions[0].Decision != "reject" || decisions[0].ReviewerID != "agent-2" {
		t.Fatalf("review_decision 未按打回落库: %+v err=%v", decisions, derr)
	}
	if !containsSubstring(gh.commentTexts(iss.ID), "已自动把 run 退回队列") {
		t.Fatalf("issue 评论缺自动返工说明: %v", gh.commentTexts(iss.ID))
	}
	vp := eventPayload(t, lastEvent(t, p.events(p.ws), auditGateVerdict))
	if vp["rework_dispatch"] != "queued" {
		t.Fatalf("verdict 审计缺返工派发状态: %v", vp)
	}

	// run 已离开 review：实现 agent 直接合并被状态机拦（不是门被绕过）。
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("打回后仍能直接合并")
	} else if se := mustSvcErr(t, err); se.Code != "not_in_review" {
		t.Fatalf("打回后合并: %s", se.Code)
	}

	// 修复推新 head：重新走证据门进 review，重开请求绑定新 head。
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: "sha-fix", Reason: "补分批"}); err != nil {
		t.Fatalf("head 更新: %v", err)
	}
	epoch := p.toWorking(run.ID)
	p.seedMR(7, "sha-fix", "opened")
	p.seedPipeline("sha-fix", "success")
	ev := goodEvidence()
	ev.HeadSHA = "sha-fix"
	if _, err := p.done(p.agent1, run.ID, epoch, ev); err != nil {
		t.Fatalf("re-done: %v", err)
	}
	req2, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{Reason: "修好了"})
	if err != nil {
		t.Fatalf("重开请求: %v", err)
	}
	if req2.ID == req.ID || req2.State != "pending" || req2.HeadSha != "sha-fix" {
		t.Fatalf("重开行不符: %+v", req2)
	}

	// 打回式结论同样自动返工 + 阻断该 head 的合并。
	if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req2.ID, GateVerdictInput{
		Verdict: domain.GateVerdictNotMergeable, Finding: domain.GateFindingP0, Reason: "DDL 会锁全表，不可合并",
	}); err != nil {
		t.Fatalf("not_mergeable: %v", err)
	}
	if p.mustRun(run.ID).State != domain.RunQueued {
		t.Fatalf("not_mergeable 未自动返工: %s", p.mustRun(run.ID).State)
	}

	// run 已再次回到 queued：新一轮请求要等新证据进 review 之后才能开。
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{}); err == nil {
		t.Fatal("打回返工期间还能开新评审请求")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "not_in_review" {
		t.Fatalf("返工后开请求: %d/%s", se.Status, se.Code)
	}
}

// 门判定层的阻断语义：结论未过时即便请求齐备也不得进终态。
func TestMison39VerdictHeadBindingBlocksStale(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, run, pr := gh.toReview(m39CriticalFiles)
	req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	// 直接改库把结论置成 mergeable（模拟并发路径写坏/回放脏数据），再把 PR head 推进：
	// 合并门必须因 head 不符拒绝，"评审旧提交、合并新提交"走不通。
	if _, err := p.pool.Exec(ctx,
		`UPDATE gate_review_request SET state='mergeable', decided_at=now() WHERE workspace_id=$1 AND id=$2`,
		p.ws, req.ID); err != nil {
		t.Fatalf("force verdict: %v", err)
	}
	if _, err := p.pool.Exec(ctx,
		`UPDATE pr_ref SET head_sha='sha-sneak' WHERE workspace_id=$1 AND id=$2`, p.ws, pr.ID); err != nil {
		t.Fatalf("force head: %v", err)
	}
	if _, err := p.pool.Exec(ctx,
		`UPDATE run SET evidence_head_sha='sha-sneak' WHERE workspace_id=$1 AND id=$2`, p.ws, run.ID); err != nil {
		t.Fatalf("force evidence: %v", err)
	}
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("旧 head 的「可合并」结论被用来合并新 head")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "gate_verdict_stale" {
		t.Fatalf("stale verdict 拦截: %d/%s", se.Status, se.Code)
	}
}

// ---------------------------------------------------------------- 60 分钟降级（验收 ②）

func TestMison39DowngradeAfterWindow(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	iss, run, pr := gh.toReview(m39CriticalFiles)

	req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{Reason: "紧急收口"})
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
	down := gh.requestRow(req.ID)
	if down.State != "downgraded" || down.DowngradedAt == nil || down.ReworkIssueID == nil {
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

	// 痕迹 4：托管侧 PR 留痕走持久投递（返修 P2-4）——合并事务提交后由队列送走。
	deliv, ok := gh.deliveryRow(req.ID)
	if !ok {
		t.Fatal("降级 PR 留痕没有入投递队列")
	}
	if deliv.State != "sent" {
		t.Fatalf("留痕投递未结算: %+v", deliv)
	}
	if len(gh.g.comments[7]) != 1 || !containsSubstring(gh.g.comments[7], "未经独立评审 + 已跑证据") {
		t.Fatalf("PR 评论: %v", gh.g.comments[7])
	}

	// 痕迹 5：事件脊柱 + run.merge gate_mode=downgraded；链仍完整。
	evs := p.events(p.ws)
	dgp := eventPayload(t, lastEvent(t, evs, auditGateDowngrade))
	if dgp["rework_issue_number"] != float64(rework.Number) || dgp["pr_comment"] != "queued" {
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

// 返修 P2-4：PR 留痕不再先于合并结果说谎。
//   - VCS 合并失败 → 事务回滚，投递行不存在、评论零条（"已合并"的假留痕不可能出现）；
//   - 合并成功但评论发送失败 → 留痕行留在队列退避重试，补投后送达。
func TestMison39DowngradeDeliveryHonesty(t *testing.T) {
	ctx := context.Background()

	t.Run("合并失败无假留痕", func(t *testing.T) {
		gh := newGateHarness(t)
		p := gh.p
		_, run, pr := gh.toReview(m39CriticalFiles)
		if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{}); err != nil {
			t.Fatalf("request: %v", err)
		}
		p.fake.mergeErrs[7] = errBoom{}
		p.clock.Advance(GateDowngradeWindowDefault + time.Minute)
		if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
			t.Fatal("VCS 合并失败竟然成功")
		} else if se := mustSvcErr(t, err); se.Code != "vcs_merge_failed" {
			t.Fatalf("合并失败码: %s", se.Code)
		}
		if len(gh.g.comments[7]) != 0 {
			t.Fatalf("合并失败却发出了 PR 评论: %v", gh.g.comments[7])
		}
		if _, ok := gh.deliveryRow(gh.requests(pr.ID)[0].ID); ok {
			t.Fatal("合并失败却留下了投递行")
		}
		if gh.requestRow(gh.requests(pr.ID)[0].ID).State != "pending" {
			t.Fatal("合并失败不应把请求置 downgraded")
		}
		if p.mustRun(run.ID).State != domain.RunReview || p.mustPR(pr.ID).Merged {
			t.Fatal("失败合并污染了现场")
		}
	})

	t.Run("评论失败退避补投", func(t *testing.T) {
		gh := newGateHarness(t)
		p := gh.p
		_, _, pr := gh.toReview(m39CriticalFiles)
		req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		gh.g.commentErr = errBoom{}
		p.clock.Advance(GateDowngradeWindowDefault + time.Minute)
		if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "超时降级"}); err != nil {
			t.Fatalf("评论失败不应阻断降级合并: %v", err)
		}
		// 合并已落地；留痕行还在队列里（发送失败，退避中）。
		deliv, ok := gh.deliveryRow(req.ID)
		if !ok {
			t.Fatal("降级后留痕未入队")
		}
		if deliv.State == "sent" || len(gh.g.comments[7]) != 0 {
			t.Fatalf("发送失败却标了送达: %+v %v", deliv, gh.g.comments[7])
		}
		if deliv.Attempts < 1 || derefStr(deliv.LastError) == "" {
			t.Fatalf("失败未留痕: %+v", deliv)
		}
		dgp := eventPayload(t, lastEvent(t, p.events(p.ws), auditGateDowngrade))
		if dgp["pr_comment"] != "queued" {
			t.Fatalf("降级审计: %v", dgp)
		}
		// 修好 VCS 后到点补投。退避基准是库侧 now()（与 feishu_outbound 同口径），
		// 用例直接把 available_at 拨到过去模拟"退避期已过"。
		gh.g.commentErr = nil
		if _, err := p.pool.Exec(ctx,
			`UPDATE gate_pr_delivery SET available_at = available_at - interval '2 hours'
			 WHERE workspace_id=$1 AND gate_request_id=$2`, p.ws, req.ID); err != nil {
			t.Fatalf("backdate delivery: %v", err)
		}
		if n, err := p.svc.DrainGatePRDeliveries(ctx, 10); err != nil {
			t.Fatalf("drain: %v", err)
		} else if n < 1 {
			t.Fatal("补投没有结算任何行")
		}
		if len(gh.g.comments[7]) != 1 || !containsSubstring(gh.g.comments[7], "未经独立评审 + 已跑证据") {
			t.Fatalf("补投后 PR 评论: %v", gh.g.comments[7])
		}
		if row, _ := gh.deliveryRow(req.ID); row.State != "sent" {
			t.Fatalf("投递行未置 sent: %+v", row)
		}
	})
}

// ---------------------------------------------------------------- head 与窗口绑定（返修 P1-2）

// 降级窗口属于登记时的 head：head 推进后（这里模拟绕过 RegisterPR 的库内推进，
// 如 webhook 直接更新），旧 pending 的 60 分钟不得替新 head 降级合并。
func TestMison39StaleWindowCannotDowngradeNewHead(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, run, pr := gh.toReview(m39CriticalFiles)
	req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := p.pool.Exec(ctx,
		`UPDATE pr_ref SET head_sha='sha-late' WHERE workspace_id=$1 AND id=$2`, p.ws, pr.ID); err != nil {
		t.Fatalf("force head: %v", err)
	}
	if _, err := p.pool.Exec(ctx,
		`UPDATE run SET evidence_head_sha='sha-late' WHERE workspace_id=$1 AND id=$2`, p.ws, run.ID); err != nil {
		t.Fatalf("force evidence: %v", err)
	}
	p.clock.Advance(GateDowngradeWindowDefault + 10*time.Minute)
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("旧 head 的降级窗口给新 head 开了后门")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "gate_request_stale" {
		t.Fatalf("stale 窗口拦截: %d/%s", se.Status, se.Code)
	}
	// 且没留下任何降级产物。
	if _, ok := gh.deliveryRow(req.ID); ok {
		t.Fatal("被拒合并竟入队了 PR 留痕")
	}
	if gh.requestRow(req.ID).State != "pending" {
		t.Fatal("被拒合并污染了请求行")
	}
	if p.mustPR(pr.ID).Merged {
		t.Fatal("PR 被标 merged")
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
	if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{}); err == nil {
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
	req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
	if err != nil {
		t.Fatalf("review 后开请求: %v", err)
	}
	// 返修 P1-2：head 经 RegisterPR 推进——旧 pending 在同一次登记里自动置 stale。
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: "sha-fix", Reason: "补提交"}); err != nil {
		t.Fatalf("head 更新: %v", err)
	}
	if got := gh.requestRow(req.ID); got.State != "stale" {
		t.Fatalf("登记新 head 后旧 pending 未自动作废: %s", got.State)
	}
	upd := lastEvent(t, p.events(p.ws), "pr.create")
	if pl := eventPayload(t, upd); pl["staled_gate_requests"] != float64(1) {
		t.Fatalf("pr.create 审计缺 stale 计数: %v", pl)
	}
	// 新 head 重开：绑定新 head，全新计时。
	req2, replayed, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
	if err != nil || replayed {
		t.Fatalf("重开: %v %+v", err, req2)
	}
	if req2.HeadSha != "sha-fix" || req2.State != "pending" {
		t.Fatalf("新请求没绑定新 head: %+v", req2)
	}
	rows := gh.requests(pr.ID)
	if len(rows) != 2 {
		t.Fatalf("重开历史条数: %+v", rows)
	}
}

// ---------------------------------------------------------------- 信任根写侧（返修二轮 P1）

// TestMison39GateTrustRootConfig 钉住独立评审补出的信任根缺口：
// project.verifier_agent_id 决定「谁是第二路评审者」，agent.harness 决定「它和实现方
// 是否真的异构」。这两个字段若实现 agent 或普通成员可写，它就能把 Verifier 改成自己
// 可控的 agent、或把自己的 harness 改成与 Verifier 不同，从而自己签发第二路结论——
// 门形同虚设。写侧因此收紧到 authz.VerbGateTrust（仅 workspace owner/admin 的真人）。
func TestMison39GateTrustRootConfig(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	svc := gh.p.svc
	member := authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-1",
		WorkspaceID: gh.p.ws, ExplicitRole: "member"}

	t.Run("实现 agent 不得改写 harness", func(t *testing.T) {
		if _, err := svc.SetAgentHarness(ctx, gh.p.agent1, "agent-1", "codex"); err == nil {
			t.Fatal("agent 改写自己的 harness 被放行——异构判定可凭空伪造")
		} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "permission_denied" {
			t.Fatalf("agent 改自己 harness: %d/%s", se.Status, se.Code)
		}
		if _, err := svc.SetAgentHarness(ctx, gh.p.agent1, "agent-2", ""); err == nil {
			t.Fatal("agent 清除 Verifier 的 harness 被放行")
		} else if se := mustSvcErr(t, err); se.Status != 403 {
			t.Fatalf("agent 清 Verifier harness: %d/%s", se.Status, se.Code)
		}
	})

	t.Run("agent 与 member 都不得重绑项目 Verifier", func(t *testing.T) {
		v := "agent-1"
		if _, err := svc.UpdateProject(ctx, gh.p.agent1, gh.p.pid, nil, nil, &v); err == nil {
			t.Fatal("实现 agent 把项目 Verifier 改成自己被放行——第二路退化成自评")
		} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "permission_denied" {
			t.Fatalf("agent 重绑 Verifier: %d/%s", se.Status, se.Code)
		}
		if _, err := svc.UpdateProject(ctx, member, gh.p.pid, nil, nil, &v); err == nil {
			t.Fatal("普通成员重绑 Verifier 被放行")
		} else if se := mustSvcErr(t, err); se.Status != 403 {
			t.Fatalf("member 重绑 Verifier: %d/%s", se.Status, se.Code)
		}
		// 收紧只落在信任根字段上：同一张表的普通字段（改名）不受影响。
		name := "改名不受限"
		if _, err := svc.UpdateProject(ctx, gh.p.agent1, gh.p.pid, &name, nil, nil); err != nil {
			t.Fatalf("agent 改项目名应照常放行: %v", err)
		}
	})

	t.Run("带 harness 的建 agent 同属写信任根", func(t *testing.T) {
		if _, err := svc.CreateAgent(ctx, gh.p.agent1, CreateAgentInput{Name: "Sneaky", Harness: "codex"}); err == nil {
			t.Fatal("agent 可新建「异构 harness」的 agent——绕开自身 harness 记录的旁路")
		} else if se := mustSvcErr(t, err); se.Status != 403 {
			t.Fatalf("agent 建 harness agent: %d/%s", se.Status, se.Code)
		}
		if _, err := svc.CreateAgent(ctx, gh.p.agent1, CreateAgentInput{Name: "Plain"}); err != nil {
			t.Fatalf("不带 harness 的常规建 agent 不应受影响: %v", err)
		}
		// 独立自查提的另一种主体：workspace 普通成员同样不能带 harness 建 agent
		// （rolesFor[gate.trust_config] 只放 owner/admin，成员在矩阵上就该拒）。
		if _, err := svc.CreateAgent(ctx, member, CreateAgentInput{Name: "MemberBuilt", Harness: "codex"}); err == nil {
			t.Fatal("member 带 harness 建 agent 被放行——评审者身份仍可由非管理员制造")
		} else if se := mustSvcErr(t, err); se.Status != 403 {
			t.Fatalf("member 建 harness agent: %d/%s", se.Status, se.Code)
		}
	})

	t.Run("拒绝之后信任根原值未被动过", func(t *testing.T) {
		a1, err := gh.p.q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: gh.p.ws, ID: "agent-1"})
		if err != nil {
			t.Fatalf("读 agent-1: %v", err)
		}
		if derefStr(a1.Harness) != "claude-code" {
			t.Fatalf("agent-1 harness 被改成 %q", derefStr(a1.Harness))
		}
		pj, err := gh.p.q.GetProject(ctx, sqlc.GetProjectParams{WorkspaceID: gh.p.ws, ID: gh.p.pid})
		if err != nil {
			t.Fatalf("读项目: %v", err)
		}
		if derefStr(pj.VerifierAgentID) != "agent-2" {
			t.Fatalf("项目 Verifier 被改成 %q", derefStr(pj.VerifierAgentID))
		}
	})

	t.Run("owner 真人可配置；改绑到实现方仍被自评防线拦", func(t *testing.T) {
		if _, err := svc.SetAgentHarness(ctx, gh.p.user, "agent-1", "claude-code"); err != nil {
			t.Fatalf("owner 设置 harness 应放行: %v", err)
		}
		v := "agent-1"
		if _, err := svc.UpdateProject(ctx, gh.p.user, gh.p.pid, nil, nil, &v); err != nil {
			t.Fatalf("owner 重绑 Verifier 应放行: %v", err)
		}
		_, _, pr := gh.toReview(m39CriticalFiles)
		// 配置面之外还有服务端防线：Verifier == 实现 agent 一律拒。
		if _, _, err := svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{}); err == nil {
			t.Fatal("Verifier 指到实现方自己也能开第二路")
		} else if se := mustSvcErr(t, err); se.Status != 400 || se.Code != "self_verification" {
			t.Fatalf("自评拦截: %d/%s", se.Status, se.Code)
		}
		// 正常配置（异构的 agent-2）下请求可成立，说明收紧没把正路一起堵死。
		v2 := "agent-2"
		if _, err := svc.UpdateProject(ctx, gh.p.user, gh.p.pid, nil, nil, &v2); err != nil {
			t.Fatalf("owner 改回 agent-2 应放行: %v", err)
		}
		if _, replay, err := svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{}); err != nil {
			t.Fatalf("正路评审请求: %v", err)
		} else if replay {
			t.Fatal("首轮请求不应是重放")
		}
	})
}

// TestMison39GateClassSnapshotFailsClosed 钉住独立自查 F4 的口径：分级快照写不进库时，
// PR 登记必须以真实原因失败，head 与 gate_class 保持登记前一致。
//
// 修前的说法要纠正一处：审计报告认为"只记日志继续返回"会让新 head 沿用旧 gate_class
// 从而放行自合并——在 PostgreSQL 里不成立：语句报错后事务进入 aborted，后续语句全部
// 失败，那次登记本来就会回滚。真正的缺陷是真实错误被吞掉、调用方拿到下一条语句的
// 500（`stale_gate_requests`），看起来像门出了别的问题。本用例同时钉住这两点。
func TestMison39GateClassSnapshotFailsClosed(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, run, pr := gh.toReview(m39StandardFiles) // 首登记：standard 快照已落库
	// 故障注入：只拦分级快照那条 UPDATE（head 更新语句不涉及 gate_class）。
	if _, err := p.pool.Exec(ctx, `
		CREATE FUNCTION m39_block_gate_class() RETURNS trigger AS $fn$
		BEGIN RAISE EXCEPTION 'injected: gate_class write blocked'; END
		$fn$ LANGUAGE plpgsql;
		CREATE TRIGGER m39_block_gate_class_upd BEFORE UPDATE OF gate_class ON pr_ref
		FOR EACH ROW EXECUTE FUNCTION m39_block_gate_class()`); err != nil {
		t.Fatalf("注入分级写故障: %v", err)
	}
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: "sha-sneaky", Reason: "偷推关键路径改动"}); err == nil {
		t.Fatal("快照写失败仍登记成功——新 head 会沿用旧 head 的 standard")
	} else if se := mustSvcErr(t, err); se.Code != "gate_class_snapshot" {
		t.Fatalf("快照写失败的错误码: %d/%s", se.Status, se.Code)
	}
	// head 与分级必须一起退回登记前：不能一个前进、一个留下旧判定。
	got := p.mustPR(pr.ID)
	if got.HeadSha != pr.HeadSha {
		t.Fatalf("head 已推进到 %q，但分级没跟着重算", got.HeadSha)
	}
	if derefStr(got.GateClass) != domain.GateClassStandard {
		t.Fatalf("gate_class 意外变成 %q", derefStr(got.GateClass))
	}
	// 撤掉故障后同一请求能正常落地并按新清单重算——证明拦的是写失败，不是 head 更新本身。
	if _, err := p.pool.Exec(ctx, "DROP TRIGGER m39_block_gate_class_upd ON pr_ref"); err != nil {
		t.Fatalf("撤故障: %v", err)
	}
	gh.g.files[7] = m39CriticalFiles
	after, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: "sha-sneaky", Reason: "重试"})
	if err != nil {
		t.Fatalf("撤故障后登记: %v", err)
	}
	if after.HeadSha != "sha-sneaky" {
		t.Fatalf("head = %q", after.HeadSha)
	}
	// after 是 head 更新语句的返回行，早于快照写入——重算结果要从库里读。
	if recalc := derefStr(p.mustPR(after.ID).GateClass); recalc != domain.GateClassCritical {
		t.Fatalf("重算后 gate_class = %q，应随新清单变 critical", recalc)
	}
}

// ---------------------------------------------------------------- 辅助

// 独立评审 F-1：旧 head 的「可合并」结论不得堵死新 head 的降级窗口。
// 场景是返修最常见的一条：Verifier 评审通过 → 实现方又推了修复提交 → Verifier 从此失联。
// 修复前 mergeable 的旧行会先返回 gate_verdict_stale，pending 分支永远走不到，
// ADR-019 决策 3 的 60 分钟逃生门对这条 PR 永久失效。
func TestMison39DowngradeReachableAfterStaleMergeable(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, run, pr := gh.toReview(m39CriticalFiles)
	first, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
	if err != nil {
		t.Fatalf("first request: %v", err)
	}
	if _, err := p.pool.Exec(ctx,
		`UPDATE gate_review_request SET state='mergeable', decided_at=now() WHERE workspace_id=$1 AND id=$2`,
		p.ws, first.ID); err != nil {
		t.Fatalf("force mergeable: %v", err)
	}
	// 结论之后再推修复提交：PR head 前进，run 证据链与托管侧 tip 一起跟上，
	// 排除降级窗口以外的拦截原因。
	const fixedHead = "sha-head-fixed"
	p.seedMR(7, fixedHead, "opened")
	p.seedPipeline(fixedHead, "success")
	if _, err := p.pool.Exec(ctx,
		`UPDATE pr_ref SET head_sha=$3 WHERE workspace_id=$1 AND id=$2`, p.ws, pr.ID, fixedHead); err != nil {
		t.Fatalf("advance head: %v", err)
	}
	if _, err := p.pool.Exec(ctx,
		`UPDATE run SET evidence_head_sha=$3 WHERE workspace_id=$1 AND id=$2`, p.ws, run.ID, fixedHead); err != nil {
		t.Fatalf("advance evidence: %v", err)
	}
	second, replayed, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{Reason: "修复后请重评"})
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	if replayed || second.ID == first.ID || second.State != "pending" || second.HeadSha != fixedHead {
		t.Fatalf("新 head 未另开请求: %+v replayed=%v", second, replayed)
	}
	// 窗口内：报「等结论」，而不是拿旧 head 的结论说事。
	p.clock.Advance(GateDowngradeWindowDefault - time.Minute)
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("窗口未到就降级")
	} else if se := mustSvcErr(t, err); se.Code != "gate_pending" {
		t.Fatalf("窗口内应为 gate_pending，实得 %s：旧 head 的 mergeable 把新 head 的窗口堵死了", se.Code)
	}
	// 超窗：逃生门可达，降级留痕照常落全。
	p.clock.Advance(2 * time.Minute)
	if _, merged, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "窗口已过"}); err != nil {
		t.Fatalf("降级合并应可达，实得 %v", err)
	} else if merged.State != domain.RunMerged {
		t.Fatalf("run = %s", merged.State)
	}
	if row := gh.requestRow(second.ID); row.State != "downgraded" || row.ReworkIssueID == nil {
		t.Fatalf("新请求未落降级痕迹: %+v", row)
	}
	if row := gh.requestRow(first.ID); row.State != "mergeable" {
		t.Fatalf("历史结论行被改写: %+v", row)
	}
}

// 独立评审 F-2：unknown 是「清单暂时取不到」的 fail closed 临时态，不能被幂等重放固化。
// 托管侧一次抖动（超时 / 导出失败 / 清单截断）后同 head 重试，应重算快照；否则该 PR
// 永久钉在 critical，Verifier 会收到一批本不需要的评审请求。
func TestMison39UnknownReplayRecomputesClass(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	_, run := p.startRun("")
	p.toWorking(run.ID)
	gh.g.files[7] = m39StandardFiles
	gh.g.diffErr = errBoom{} // 登记时托管侧不可读
	p.seedMR(7, prTestHead, "opened")
	pr, _ := p.registerPR(run.ID, PRInput{Reason: "登记"})
	if got := gateClassOrDefault(pr.GateClass); got != domain.GateClassUnknown {
		t.Fatalf("清单取不到应落 unknown，实得 %s", got)
	}
	firstSnap := p.mustPR(pr.ID)
	// 故障恢复，同 head 同 URL 重复登记 → 幂等重放，但快照要重算
	gh.g.diffErr = nil
	p.clock.Advance(time.Minute) // fakeClock 只在显式推进时走表，用于核对重算时间已刷新
	again, replayed := p.registerPR(run.ID, PRInput{Reason: "登记"})
	if !replayed {
		t.Fatal("同 head 同 URL 的重复登记应为幂等重放")
	}
	if again.ID != pr.ID {
		t.Fatalf("重放却新建了 PR 行: %s vs %s", again.ID, pr.ID)
	}
	if got := gateClassOrDefault(again.GateClass); got != domain.GateClassStandard {
		t.Fatalf("重放后应按可读清单重算为 standard，实得 %s（unknown 被固化）", got)
	}
	fresh := p.mustPR(pr.ID)
	if got := gateClassOrDefault(fresh.GateClass); got != domain.GateClassStandard {
		t.Fatalf("库内快照未更新: %s", got)
	}
	if fresh.GateClassifiedAt == nil || !fresh.GateClassifiedAt.After(*firstSnap.GateClassifiedAt) {
		t.Fatalf("重算时间未刷新: %v", fresh.GateClassifiedAt)
	}
}

// 独立评审 F-3：人换绑项目 Verifier 即撤销旧 Verifier 的资格。三处都要跟上：
// 重开请求不再回放旧行、迟到结论不予采信、旧 pending 不能当降级依据。
func TestMison39VerifierReboundInvalidates(t *testing.T) {
	ctx := context.Background()

	addAgent3 := func(gh *gateHarness) {
		gh.p.t.Helper()
		if _, err := gh.p.q.CreateAgent(ctx, sqlc.CreateAgentParams{
			ID: "agent-3", WorkspaceID: gh.p.ws, Name: "Cy", RuntimeID: strPtr("rt-1"),
			Instructions: "", Visibility: "workspace",
		}); err != nil && !isUniqueViolation(err) {
			gh.p.t.Fatalf("create agent-3: %v", err)
		}
		gh.setHarness("agent-3", "qoder-cli")
	}

	t.Run("换绑后重开请求不复用旧行", func(t *testing.T) {
		gh := newGateHarness(t)
		p := gh.p
		addAgent3(gh)
		_, _, pr := gh.toReview(m39CriticalFiles)
		first, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		gh.bindVerifier("agent-3")
		second, replayed, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
		if err != nil {
			t.Fatalf("request after rebind: %v", err)
		}
		if replayed || second.ID == first.ID || second.VerifierAgentID != "agent-3" {
			t.Fatalf("换绑后仍复用旧 Verifier 的请求行: %+v replayed=%v", second, replayed)
		}
		if row := gh.requestRow(first.ID); row.State != "stale" {
			t.Fatalf("旧请求未作废: %+v", row)
		}
	})

	t.Run("被撤的 Verifier 迟到结论不采信", func(t *testing.T) {
		gh := newGateHarness(t)
		p := gh.p
		addAgent3(gh)
		_, _, pr := gh.toReview(m39CriticalFiles)
		req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		gh.bindVerifier("agent-3")
		if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{
			Verdict: domain.GateVerdictMergeable, Reason: "换绑前就想好了",
		}); err == nil {
			t.Fatal("被撤的 Verifier 仍能交 mergeable 结论满足门")
		} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "gate_verifier_rebounded" {
			t.Fatalf("迟到结论: %d/%s", se.Status, se.Code)
		}
		if row := gh.requestRow(req.ID); row.State != "pending" {
			t.Fatalf("被拒的结论仍改写了请求行: %+v", row)
		}
		// 收紧只落在撤销语义上：按现行 Verifier 重开的请求，结论照常受理。
		agent3 := authz.Subject{ActorType: string(domain.ActorAgent), ActorID: "agent-3", WorkspaceID: p.ws}
		fresh, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
		if err != nil {
			t.Fatalf("rebind request: %v", err)
		}
		if fresh.VerifierAgentID != "agent-3" {
			t.Fatalf("重开的请求未绑现行 Verifier: %+v", fresh)
		}
		if _, err := p.svc.RecordGateVerdict(ctx, agent3, fresh.ID, GateVerdictInput{
			Verdict: domain.GateVerdictMergeable, Reason: "现行 Verifier",
		}); err != nil {
			t.Fatalf("现行 Verifier 结论被拒: %v", err)
		}
	})

	t.Run("换绑后旧 pending 不能作降级依据", func(t *testing.T) {
		gh := newGateHarness(t)
		p := gh.p
		addAgent3(gh)
		_, _, pr := gh.toReview(m39CriticalFiles)
		if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{}); err != nil {
			t.Fatalf("request: %v", err)
		}
		gh.bindVerifier("agent-3")
		p.clock.Advance(GateDowngradeWindowDefault + time.Minute)
		if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
			t.Fatal("换绑后仍按旧 Verifier 的 pending 降级合并")
		} else if se := mustSvcErr(t, err); se.Code != "gate_verifier_rebounded" {
			t.Fatalf("期望 gate_verifier_rebounded，实得 %s", se.Code)
		}
		// 按现行 Verifier 重开后，降级窗口重新计时，逃生门仍然可达。
		if _, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{}); err != nil {
			t.Fatalf("rebind request: %v", err)
		}
		p.clock.Advance(GateDowngradeWindowDefault + time.Minute)
		if _, merged, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "新窗口已过"}); err != nil {
			t.Fatalf("重开后应可降级，实得 %v", err)
		} else if merged.State != domain.RunMerged {
			t.Fatalf("run = %s", merged.State)
		}
	})

	t.Run("换绑前已记录的 mergeable 结论也不再放行", func(t *testing.T) {
		// 二轮 P3-B：撤销只落在 pending 上时，「先拿到 mergeable、后人换绑」这条路仍
		// 能把合并免掉——而结论是在一个已不被项目信任的主体名下录的。合并门命中
		// mergeable 时也要核项目现行配置。
		gh := newGateHarness(t)
		p := gh.p
		addAgent3(gh)
		_, _, pr := gh.toReview(m39CriticalFiles)
		req, _, err := p.svc.RequestGateReview(ctx, p.agent1, pr.ID, GateRequestInput{})
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if _, err := p.svc.RecordGateVerdict(ctx, p.agent2, req.ID, GateVerdictInput{
			Verdict: domain.GateVerdictMergeable, Reason: "换绑前评审通过",
		}); err != nil {
			t.Fatalf("mergeable 结论: %v", err)
		}
		// 结论有效时先证明门是通的（排除"本来就合不动"的假阳性）。
		if _, merged, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "按结论合并"}); err != nil {
			t.Fatalf("有 mergeable 结论时应可合并: %v", err)
		} else if merged.State != domain.RunMerged {
			t.Fatalf("run = %s", merged.State)
		}
		// 换一个现场重放同一时序：结论录好后换绑，合并必须被拒。
		gh2 := newGateHarness(t)
		p2 := gh2.p
		addAgent3(gh2)
		_, _, pr2 := gh2.toReview(m39CriticalFiles)
		req2, _, err := p2.svc.RequestGateReview(ctx, p2.agent1, pr2.ID, GateRequestInput{})
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if _, err := p2.svc.RecordGateVerdict(ctx, p2.agent2, req2.ID, GateVerdictInput{
			Verdict: domain.GateVerdictMergeable, Reason: "换绑前评审通过",
		}); err != nil {
			t.Fatalf("mergeable 结论: %v", err)
		}
		gh2.bindVerifier("agent-3")
		if _, _, err := p2.svc.MergePR(ctx, p2.agent1, pr2.ID, MergePRInput{}); err == nil {
			t.Fatal("换绑后旧 Verifier 的 mergeable 结论仍放行合并")
		} else if se := mustSvcErr(t, err); se.Code != "gate_verifier_rebounded" {
			t.Fatalf("期望 gate_verifier_rebounded，实得 %s", se.Code)
		}
		// 按现行 Verifier 重开并给结论后，合并恢复可用——撤销不是永久封死。
		fresh, _, err := p2.svc.RequestGateReview(ctx, p2.agent1, pr2.ID, GateRequestInput{})
		if err != nil {
			t.Fatalf("rebind request: %v", err)
		}
		agent3 := authz.Subject{ActorType: string(domain.ActorAgent), ActorID: "agent-3", WorkspaceID: p2.ws}
		if _, err := p2.svc.RecordGateVerdict(ctx, agent3, fresh.ID, GateVerdictInput{
			Verdict: domain.GateVerdictMergeable, Reason: "现行 Verifier 重评",
		}); err != nil {
			t.Fatalf("现行 Verifier 结论: %v", err)
		}
		if _, merged, err := p2.svc.MergePR(ctx, p2.agent1, pr2.ID, MergePRInput{Reason: "重评后合并"}); err != nil {
			t.Fatalf("重评后应可合并: %v", err)
		} else if merged.State != domain.RunMerged {
			t.Fatalf("run = %s", merged.State)
		}
	})
}

// 二轮 P2-A：托管侧自报「完整」但清单为空。空清单意味着没有任何文件被核对过，
// 不等于「没改关键文件」——旧实现只在报错/截断时 fail closed，`Complete=true, Paths=[]`
// （字段改名、版本差异、未认证返回空对象）会直接判 standard，分级门就此 fail open。
func TestMison39EmptyChangeFilesFailClosed(t *testing.T) {
	ctx := context.Background()
	gh := newGateHarness(t)
	p := gh.p
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)
	gh.g.changesOverride[7] = vcs.ChangeFiles{Paths: nil, Complete: true}
	p.seedMR(7, prTestHead, "opened")
	pr, _ := p.registerPR(run.ID, PRInput{Reason: "托管侧返回空清单"})
	if got := gateClassOrDefault(pr.GateClass); got != domain.GateClassUnknown {
		t.Fatalf("响应分级 = %s，应为 unknown", got)
	}
	if got := gateClassOrDefault(p.mustPR(pr.ID).GateClass); got != domain.GateClassUnknown {
		t.Fatalf("库内分级 = %s，应为 unknown（空清单被当成完整清单放行）", got)
	}
	p.seedPipeline(prTestHead, "success")
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	if _, err := p.done(p.agent1, run.ID, epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("空清单下实现 agent 未经第二路评审就合并成功")
	} else if se := mustSvcErr(t, err); se.Code != "gate_verdict_missing" {
		t.Fatalf("拦截原因 = %s，应为 gate_verdict_missing", se.Code)
	}
}

// 二轮 P2-B：本轮真正承载 `gate.trust_config` 的文件单独变更必须判 critical。
// 这些路径原先全在目录外，「新挂一条 agent 可写 agent.harness /
// project.verifier_agent_id 的路由」能被实现方自合并，异构第二路就变成自己签发的东西。
func TestMison39TrustRootFilesClassifyCritical(t *testing.T) {
	ctx := context.Background()
	for _, paths := range [][]string{
		{"internal/handler/routes.go", "internal/handler/daemonws.go"},
		{"internal/service/config.go"},
		{"internal/service/workspace.go"},
		{"internal/handler/preview.go", "internal/handler/resources.go"},
		{"internal/service/issue_context.go"},
	} {
		gh := newGateHarness(t)
		p := gh.p
		_, run := p.startRun("")
		epoch := p.toWorking(run.ID)
		gh.g.changesOverride[7] = vcs.ChangeFiles{Paths: paths, Complete: true}
		p.seedMR(7, prTestHead, "opened")
		pr, _ := p.registerPR(run.ID, PRInput{Reason: "信任根文件"})
		row := p.mustPR(pr.ID)
		if got := gateClassOrDefault(row.GateClass); got != domain.GateClassCritical {
			t.Fatalf("%v 分级 = %s，应为 critical", paths, got)
		}
		var cats []string
		if err := json.Unmarshal(row.GateCategories, &cats); err != nil {
			t.Fatalf("categories JSON: %v", err)
		}
		if !domain.ContainsCategory(cats, domain.CategoryAuthzTenancy) {
			t.Fatalf("%v 未归入 authz/tenancy 类别: %v", paths, cats)
		}
		// 分级的硬证据：证据齐备但没有 Verifier 结论时实现 agent 合不动。
		p.seedPipeline(prTestHead, "success")
		ev := goodEvidence()
		ev.HeadSHA = prTestHead
		if _, err := p.done(p.agent1, run.ID, epoch, ev); err != nil {
			t.Fatalf("done: %v", err)
		}
		if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
			t.Fatalf("%v 未评审即可自合并", paths)
		} else if se := mustSvcErr(t, err); se.Code != "gate_verdict_missing" {
			t.Fatalf("%v 拦截原因 = %s", paths, se.Code)
		}
	}
}

// 二轮 P3-C：RegisterPR 的响应体要带上刚落的分级快照。created/updated 两行取自
// SetPRGateClass 之前，实现方从首次登记响应里读不到自己被判定成哪一级。
func TestMison39RegisterResponseCarriesGateClass(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	_, run := p.startRun("")
	p.toWorking(run.ID)
	gh.g.files[7] = m39CriticalFiles
	p.seedMR(7, prTestHead, "opened")
	pr, _ := p.registerPR(run.ID, PRInput{Reason: "首次登记"})
	if got := gateClassOrDefault(pr.GateClass); got != domain.GateClassCritical {
		t.Fatalf("首次登记响应分级 = %s，应为 critical", got)
	}
	if pr.GateClassifiedAt == nil {
		t.Fatal("首次登记响应缺 gate_classified_at")
	}
	// head 前进：响应分级要跟着新快照走，不能回放旧值。
	gh.g.changesOverride[7] = vcs.ChangeFiles{Paths: []string{"web/app/dashboard/page.tsx"}, Complete: true}
	p.seedMR(7, "sha-head-2", "opened")
	p.seedPipeline("sha-head-2", "success")
	p.clock.Advance(time.Minute)
	up, _ := p.registerPR(run.ID, PRInput{Reason: "推了新提交", HeadSHA: "sha-head-2"})
	if got := gateClassOrDefault(up.GateClass); got != domain.GateClassStandard {
		t.Fatalf("head 更新响应分级 = %s，应为 standard", got)
	}
	if got := gateClassOrDefault(p.mustPR(pr.ID).GateClass); got != domain.GateClassStandard {
		t.Fatalf("库内分级 = %s，与响应不一致", got)
	}
}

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
