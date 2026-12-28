package service

// MISON-43：daemon pr.created 接通 PR 生命周期 + ADR-019 自动评审接线。
// 覆盖 issue 验收三条：
//   1. 真实链路串成一条链：working → pr.created 落库（source=daemon）→ run.done
//      证据核验（head==已登记 PR tip、CI 绿）→ review；
//   2. 伪造 head_sha 被证据门拒（run 落 blocked，进不了评审）；
//      自报状态在协议帧里就没有字段（解码用例见 handler mison43 用例）；
//   3. 重放幂等：同 seq 重放不重复登记、不重复触发评审请求；同 (repo,number)
//      不同 seq 走核心幂等，仍是一行一请求。
// 另外钉住接线细节：critical 分级在 run 进 review 的事务里自动发起 Verifier 请求
// （gate_request_due 兑现）、standard 不触发、非归属 agent 拒、旧代次 fenced。

import (
	"context"
	"testing"
	"time"

	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

const (
	m43Head     = "aabbccddeeff0011"
	m43HeadReal = "11223344556677aa"
)

func m43Report(runID string, seq int64, epoch int64, head string) DaemonPRInput {
	return DaemonPRInput{
		RunID: runID,
		Seq:   seq, Epoch: epoch, Provider: "gitlab", Repo: "g/p", Number: 7,
		URL: prTestURL, HeadSHA: head, Title: "feat: 门店导出",
	}
}

// workingRun 起一个 working 的 run（agent-1 持有租约）。
func workingRun(p *prHarness) (sqlc.Run, int64) {
	p.t.Helper()
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)
	return run, *epoch
}

func TestMison43DaemonPRCreatedChainsEvidence(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	run, epoch := workingRun(p)
	// PR 在托管侧真实存在：tip = m43Head，CI 绿。
	p.seedMR(7, m43Head, "opened")
	p.seedPipeline(m43Head, "success")
	gh.g.files[7] = m39StandardFiles

	res, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 1, epoch, m43Head))
	if err != nil {
		t.Fatalf("DaemonPRCreated: %v", err)
	}
	if res.Replayed || res.GateNote != "not_required" || res.Number != 7 {
		t.Fatalf("ack 内容不符: %+v", res)
	}
	row := p.mustPR(res.PRID)
	if row.Source != "daemon" || row.RunID == nil || *row.RunID != run.ID {
		t.Fatalf("生命周期行来历/归属不符: %+v", row)
	}
	// 转录流里有 pr_create 事件（占 seq=1）。
	evs, err := p.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{
		WorkspaceID: p.ws, RunID: run.ID, Limit: 100, Offset: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawReport bool
	for _, e := range evs {
		if e.Kind == prReportKind && e.Src == "daemon" && e.Seq == 1 {
			sawReport = true
		}
	}
	if !sawReport {
		t.Fatal("pr.created 应占用转录流 seq 并落 pr_create 事件")
	}
	// issue 侧可见来历（trace 评论）。
	if !containsSubstring(gh.commentTexts(runIssueID(t, p, run.ID)), "daemon 上报产出 PR !7") {
		t.Fatal("issue 上应能看到 daemon 上报来历的留痕评论")
	}

	// run.done 串链：证据 head 与登记的 PR tip 一致、CI 绿 → review。
	ev := goodEvidence()
	ev.HeadSHA = m43Head
	done, err := p.done(p.agent1, run.ID, &epoch, ev)
	if err != nil {
		t.Fatalf("done 应核验通过: %v", err)
	}
	if done.State != domain.RunReview {
		t.Fatalf("state=%s", done.State)
	}
	// 证据核验通过时同 head 的 PR 行标 verified 并写 ci_state=success。
	row = p.mustPR(res.PRID)
	if !row.HeadShaVerified || derefStr(row.CiState) != "success" {
		t.Fatalf("run.done 链应把 CI 结论写进 PR 行: %+v", row)
	}
}

func TestMison43CriticalAutoGateRequest(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	run, epoch := workingRun(p)
	p.seedMR(7, m43Head, "opened")
	p.seedPipeline(m43Head, "success")
	gh.g.files[7] = m39CriticalFiles // migrations/** → critical

	res, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 1, epoch, m43Head))
	if err != nil {
		t.Fatalf("DaemonPRCreated: %v", err)
	}
	if res.GateClass != domain.GateClassCritical || res.GateNote != "deferred" {
		t.Fatalf("critical 上报应 deferred: %+v", res)
	}
	// run 还在 working：请求不该已存在（第二路评审绑定带证据的产出）。
	if got := gh.requests(res.PRID); len(got) != 0 {
		t.Fatalf("working 阶段不应提前发评审请求: %+v", got)
	}
	row := p.mustPR(res.PRID)
	if !row.GateRequestDue {
		t.Fatal("critical 上报应置 gate_request_due")
	}

	// run 进 review 的事务里自动补发：pending 请求 + Verifier=agent-2 + issue 留痕。
	ev := goodEvidence()
	ev.HeadSHA = m43Head
	if _, err := p.done(p.agent1, run.ID, &epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}
	reqs := gh.requests(res.PRID)
	if len(reqs) != 1 || reqs[0].State != "pending" || reqs[0].VerifierAgentID != "agent-2" ||
		reqs[0].HeadSha != m43Head {
		t.Fatalf("进 review 应自动落一条 pending 评审请求: %+v", reqs)
	}
	if !containsSubstring(gh.commentTexts(runIssueID(t, p, run.ID)), "发起第二路评审") {
		t.Fatal("issue 上应看到自动发起的评审请求留痕")
	}
	if p.mustPR(res.PRID).GateRequestDue {
		t.Fatal("补发兑现后 due 标记必须清除")
	}
}

func TestMison43ReplayIdempotent(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	run, epoch := workingRun(p)
	p.seedMR(7, m43Head, "opened")
	p.seedPipeline(m43Head, "success")
	gh.g.files[7] = m39CriticalFiles

	first, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 1, epoch, m43Head))
	if err != nil {
		t.Fatalf("首达: %v", err)
	}
	// 同 seq 重放（断线补发的正常路径）：回放既有行，不再走登记与接线。
	again, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 1, epoch, m43Head))
	if err != nil {
		t.Fatalf("重放: %v", err)
	}
	if !again.Replayed || again.PRID != first.PRID {
		t.Fatalf("重放应回放首达行: %+v vs %+v", again, first)
	}
	prs, err := p.svc.ListPRsByRun(context.Background(), p.user, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 {
		t.Fatalf("重放不得重复建 PR 行: %d 条", len(prs))
	}
	// 进 review 后请求恰好一条——重放不重复触发评审请求。
	ev := goodEvidence()
	ev.HeadSHA = m43Head
	if _, err := p.done(p.agent1, run.ID, &epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}
	if reqs := gh.requests(first.PRID); len(reqs) != 1 {
		t.Fatalf("重放后评审请求应仍为一条: %+v", reqs)
	}
	// 不同 seq 的同一 PR（head/url 未变）：核心幂等，仍一行、审计不重复 created。
	three, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 9, epoch, m43Head))
	if err != nil {
		// run 已进 review：晚到帧按"不翻动已定态记录"回放——这里也接受两种正确形态。
		t.Fatalf("二报: %v", err)
	}
	if three.PRID != first.PRID {
		t.Fatalf("同 (repo,number) 不同 seq 应回放同一行: %+v", three)
	}
	evs := gh.p.events(gh.p.ws)
	if n := countVerb(evs, "pr.create"); n != 1 {
		t.Fatalf("pr.create 审计应只有一条 created，实际 %d", n)
	}
}

func TestMison43FencedAndOwnership(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	run, epoch := workingRun(p)
	p.seedMR(7, m43Head, "opened")
	gh.g.files[7] = m39StandardFiles

	// 旧代次 daemon：fenced。
	if _, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 1, epoch-1, m43Head)); err == nil {
		t.Fatal("旧 epoch 必须被围栏拒绝")
	} else if se := asServiceErr(err); se == nil || se.Code != "fenced" {
		t.Fatalf("应 fenced，实际 %v", err)
	}
	// 非归属 agent：拒。
	if _, err := p.svc.DaemonPRCreated(context.Background(), p.agent2, m43Report(run.ID, 2, epoch, m43Head)); err == nil {
		t.Fatal("别的 agent 不能替别人的 run 上报 PR")
	} else if se := asServiceErr(err); se == nil || se.Code != "not_your_run" {
		t.Fatalf("应 not_your_run，实际 %v", err)
	}
	// 校验不过的帧（head 非法/seq 缺失）：nack 语义、零副作用。
	if _, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 0, epoch, m43Head)); err == nil {
		t.Fatal("seq<=0 必须拒")
	}
	if _, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 3, epoch, "not-a-sha")); err == nil {
		t.Fatal("非法 head_sha 必须拒")
	}
	if prs, _ := p.svc.ListPRsByRun(context.Background(), p.user, run.ID); len(prs) != 0 {
		t.Fatal("被拒的帧不得留下 PR 行")
	}
}

// TestMison43ForgedHeadBlocked 钉死验收"伪造 head_sha 被拒"：daemon 上报的 head 与
// 托管侧实际 MR tip 不一致时，run.done 的证据门必须以 head_sha_not_pr_tip 落 blocked，
// 绝不进评审——登记本身只是"来历"，放行只读回说了算。
func TestMison43ForgedHeadBlocked(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	run, epoch := workingRun(p)
	// 托管侧 tip 是 m43HeadReal；daemon 谎报 m43Head。
	p.seedMR(7, m43HeadReal, "opened")
	p.seedPipeline(m43Head, "success") // 谎报 SHA 甚至"有绿流水线"也不够
	gh.g.files[7] = m39StandardFiles

	if _, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 1, epoch, m43Head)); err != nil {
		t.Fatalf("DaemonPRCreated: %v", err)
	}
	ev := goodEvidence()
	ev.HeadSHA = m43Head
	done, err := p.done(p.agent1, run.ID, &epoch, ev)
	if err == nil {
		t.Fatalf("伪造 head 竟然进了评审: %+v", done)
	}
	if done.State != domain.RunBlocked {
		t.Fatalf("证据被拒应落 blocked，实际 %s", done.State)
	}
	if derefStr(done.LastErrorCode) != "head_sha_not_pr_tip" {
		t.Fatalf("reason_code 应为 head_sha_not_pr_tip，实际 %q", derefStr(done.LastErrorCode))
	}
	if p.mustPR(runPRID(t, p, run.ID)).HeadShaVerified {
		t.Fatal("伪造 head 不得标 verified")
	}
}

// TestMison43PRSyncBackflow 走读回回流全链：head 漂移作废旧核验与 pending 请求、
// 冲突出现/解除留痕一次、托管侧合并落 merged+留痕且 run 不进终态、
// webhook 入队→泵消费（含同仓风暴合并与 CI 状态快照）。
func TestMison43PRSyncBackflow(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	run, epoch := workingRun(p)
	p.seedMR(7, m43Head, "opened")
	p.seedPipeline(m43Head, "success")
	gh.g.files[7] = m39CriticalFiles
	res, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 1, epoch, m43Head))
	if err != nil {
		t.Fatalf("上报: %v", err)
	}
	prID := res.PRID
	issID := runIssueID(t, p, run.ID)
	ev := goodEvidence()
	ev.HeadSHA = m43Head
	if _, err := p.done(p.agent1, run.ID, &epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}
	reqs := gh.requests(prID)
	if len(reqs) != 1 || reqs[0].State != "pending" {
		t.Fatalf("前置：应有一条 pending 请求: %+v", reqs)
	}

	// 1) PR 在托管侧推了新提交 + 出现冲突 → head 漂移（旧核验作废、pending 置 stale）
	//    + merge_status 回流留痕。
	updated := m43HeadReal
	p.fake.mrs[7] = vcs.MergeRequest{
		IID: 7, SHA: updated, State: "opened", WebURL: prTestURL,
		MergeStatus: "cannot_be_merged", SourceBranch: "superade/run/x",
	}
	p.fake.pipelines[updated] = vcs.Pipeline{ID: 102, SHA: updated, Status: "running", WebURL: prTestPipelineURL}
	syncRes, err := p.svc.SyncPRStatus(context.Background(), p.user, prID)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !containsStr(syncRes.Changed, "head") || !containsStr(syncRes.Changed, "merge_status") {
		t.Fatalf("本轮应落 head 漂移与冲突回流: %+v", syncRes)
	}
	row := p.mustPR(prID)
	if row.HeadSha != updated || row.HeadShaVerified || derefStr(row.MergeStatus) != "cannot_be_merged" {
		t.Fatalf("读回快照不符: %+v", row)
	}
	if gh.requests(prID)[0].State != "stale" {
		t.Fatal("head 漂移必须把旧 pending 评审请求置 stale")
	}
	if !containsSubstring(gh.commentTexts(issID), "与目标分支冲突") {
		t.Fatal("冲突应回流到 issue")
	}

	// 2) 重复读回同一状态：no_change，不再刷评论。
	commentsBefore := countSubstring(gh.commentTexts(issID), "与目标分支冲突")
	again, err := p.svc.SyncPRStatus(context.Background(), p.user, prID)
	if err != nil {
		t.Fatalf("sync2: %v", err)
	}
	if again.Note != "no_change" || len(again.Changed) != 0 {
		t.Fatalf("状态未变应 no_change: %+v", again)
	}
	if countSubstring(gh.commentTexts(issID), "与目标分支冲突") != commentsBefore {
		t.Fatal("未变化的读回不得重复留痕")
	}

	// 3) 托管侧人工合并回流：PR 行落 merged/merged_at，run 保持 review（外部信号
	//    不越过状态机），issue 留痕；平台用户映射不到时 merged_by 留空。
	mergedAt := gh.p.clock.Now().Add(-time.Minute)
	p.fake.mrs[7] = vcs.MergeRequest{
		IID: 7, SHA: updated, State: "merged", WebURL: prTestURL,
		MergedAt: mergedAt, MergedBy: "ghost-user",
	}
	syncRes, err = p.svc.SyncPRStatus(context.Background(), p.user, prID)
	if err != nil {
		t.Fatalf("sync3: %v", err)
	}
	if !containsStr(syncRes.Changed, "merged") {
		t.Fatalf("应落 merged 回流: %+v", syncRes)
	}
	row = p.mustPR(prID)
	if !row.Merged || row.ReviewState != "merged" || row.MergedAt == nil || row.MergedBy != nil {
		t.Fatalf("托管合并快照不符（merged_by 映射不到必须留空）: %+v", row)
	}
	fresh, err := p.svc.GetRun(context.Background(), p.user, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.State != domain.RunReview {
		t.Fatalf("外部合并不该推 run 终态: %s", fresh.State)
	}
	if !containsSubstring(gh.commentTexts(issID), "已在托管侧合并") {
		t.Fatal("托管合并应回流 issue")
	}

	// 4) webhook 事件 → 入队 → 泵消费：同仓风暴合并成一条任务，读回按 tip 刷新。
	//    新 PR（另一 run）走同样链路验证队列路径。
	run2, epoch2 := workingRun(p)
	p.seedMR(8, m43Head, "opened")
	p.fake.pipelines[m43Head] = vcs.Pipeline{ID: 103, SHA: m43Head, Status: "failed", WebURL: prTestPipelineURL}
	res2, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, DaemonPRInput{
		RunID: run2.ID, Seq: 1, Epoch: epoch2, Number: 8,
		URL:     "https://gitlab.example.com/g/p/-/merge_requests/8",
		HeadSHA: m43Head, Provider: "gitlab",
	})
	if err != nil {
		t.Fatalf("第二上报: %v", err)
	}
	repoID := p.mustPR(res2.PRID).RepoID
	for i := 0; i < 3; i++ {
		if err := p.svc.EnqueuePRSyncJob(context.Background(), p.ws, repoID); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	jobs, err := p.q.GetPRSyncJobByRepo(context.Background(), sqlc.GetPRSyncJobByRepoParams{
		WorkspaceID: p.ws, RepoID: repoID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].State != "pending" {
		t.Fatalf("同仓入队应合并为一条 pending: %+v", jobs)
	}
	settled, err := p.svc.DrainPRSyncJobs(context.Background(), 10)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if settled != 1 {
		t.Fatalf("应结算一条任务，实际 %d", settled)
	}
	jobs, _ = p.q.GetPRSyncJobByRepo(context.Background(), sqlc.GetPRSyncJobByRepoParams{
		WorkspaceID: p.ws, RepoID: repoID,
	})
	if jobs[0].State != "done" {
		t.Fatalf("任务应 done: %+v", jobs[0])
	}
	// 泵内读回把 CI failed 落到第二个 PR 行（run2 的 PR 原本没有 ci_state），
	// 并把第一个 PR（已 merged）作为 settled 跳过（tip 不再读流水线）。
	if derefStr(p.mustPR(res2.PRID).CiState) != "failed" {
		t.Fatalf("泵应把流水线失败快照进 PR 行: %+v", p.mustPR(res2.PRID))
	}
	if n := countSubstring(gh.commentTexts(runIssueID(t, p, run2.ID)), "流水线失败"); n != 1 {
		t.Fatalf("CI 失败应留痕一条，实际 %d", n)
	}
}

// ---------------------------------------------------------------- 小工具

func runIssueID(t *testing.T, p *prHarness, runID string) string {
	t.Helper()
	run, err := p.svc.GetRun(context.Background(), p.user, runID)
	if err != nil {
		t.Fatal(err)
	}
	return run.IssueID
}

func runPRID(t *testing.T, p *prHarness, runID string) string {
	t.Helper()
	prs, err := p.svc.ListPRsByRun(context.Background(), p.user, runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 {
		t.Fatalf("期望一条 PR，实际 %d", len(prs))
	}
	return prs[0].ID
}

func asServiceErr(err error) *Error {
	if err == nil {
		return nil
	}
	if se, ok := err.(*Error); ok {
		return se
	}
	return nil
}

func containsStr(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func countSubstring(lines []string, sub string) int {
	n := 0
	for _, l := range lines {
		if indexOfStr(l, sub) >= 0 {
			n++
		}
	}
	return n
}

// TestMison43PRSyncBreakWindowMergeStatus 钉住评审 P1：托管吐 pr_ref CHECK 词表外
// 的 merge_status（GitLab 的 checking/cannot_be_merged_recheck 类瞬时值）时，
// 这一维只能跳过写入——绝不允许撞 CHECK 把本轮已落的 merged 事实与 ci 快照一起回滚。
func TestMison43PRSyncBreakWindowMergeStatus(t *testing.T) {
	gh := newGateHarness(t)
	p := gh.p
	run, epoch := workingRun(p)
	p.seedMR(7, m43Head, "opened")
	p.seedPipeline(m43Head, "success")
	res, err := p.svc.DaemonPRCreated(context.Background(), p.agent1, m43Report(run.ID, 1, epoch, m43Head))
	if err != nil {
		t.Fatalf("上报: %v", err)
	}
	prID := res.PRID
	issID := runIssueID(t, p, run.ID)
	ev := goodEvidence()
	ev.HeadSHA = m43Head
	if _, err := p.done(p.agent1, run.ID, &epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}

	// 1) opened + 破窗 merge_status（词表外）：sync 不得报错；merge_status 不落库；
	//    同轮其余维度照常结算（修前此步直接 500 sync_merge_status 且整轮回滚）。
	p.fake.mrs[7] = vcs.MergeRequest{
		IID: 7, SHA: m43Head, State: "opened", WebURL: prTestURL,
		MergeStatus: "cannot_be_merged_recheck", SourceBranch: "superade/run/x",
	}
	if _, err := p.svc.SyncPRStatus(context.Background(), p.user, prID); err != nil {
		t.Fatalf("破窗值不应掀翻整轮读回: %v", err)
	}
	row := p.mustPR(prID)
	if derefStr(row.MergeStatus) != "" {
		t.Fatalf("词表外值不得写入 merge_status: %q", derefStr(row.MergeStatus))
	}
	if row.Merged || row.ReviewState == "merged" {
		t.Fatalf("本轮不应有合并事实: %+v", row)
	}
	if row.SyncedAt == nil {
		t.Fatal("结算时间戳应照常刷新")
	}

	// 2) 同轮托管 merged + 仍是破窗值：合并事实与留痕必须落库，不被 CHECK 拖垮。
	mergedAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	p.fake.mrs[7] = vcs.MergeRequest{
		IID: 7, SHA: m43Head, State: "merged", WebURL: prTestURL,
		MergeStatus: "checking", MergedAt: mergedAt, MergedBy: "ghost-user",
		SourceBranch: "superade/run/x",
	}
	syncRes, err := p.svc.SyncPRStatus(context.Background(), p.user, prID)
	if err != nil {
		t.Fatalf("merged+破窗值同轮: %v", err)
	}
	if !containsStr(syncRes.Changed, "merged") {
		t.Fatalf("合并事实应照常回流: %+v", syncRes)
	}
	row = p.mustPR(prID)
	if !row.Merged || derefStr(row.MergeStatus) != "" {
		t.Fatalf("merged 应落库、破窗 merge_status 应跳过: %+v", row)
	}
	if !containsSubstring(gh.commentTexts(issID), "已在托管侧合并") {
		t.Fatal("合并回流应留痕 issue")
	}
	runRow := p.mustRun(run.ID)
	if runRow.State != string(domain.RunReview) {
		t.Fatalf("托管合并不得推 run 终态: %s", runRow.State)
	}
}
