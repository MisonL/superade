package service

// MISON-49 回归（需真实 PostgreSQL 17）：attempt 归属与评审等待不再跨时钟源比较。
//
// 旧实现把三类时间戳放进同一条比较链：事件脊柱 ts（app 侧 time.Now()）、
// run_event.created_at / review_decision.decided_at（库侧 now()）、
// run.review_requested_at（注入的服务时钟）。宿主与库不同机（容器/VM 部署）时
// 偏差即可翻转归属——本地实测两种签名：打回决策落进下一轮（:211），
// 新一轮转录落回上一轮（:205）；评审等待因 decided_at < review_requested_at
// 被判不可信而静默丢样（mison19:403）。
//
// 两条用例都用远超真实偏差的量注入错位（UPDATE 移 2h / fakeClock 拨 2h），
// 在任何机器（含 app 与库同钟的 CI）上旧实现必红、新实现必绿。

import (
	"context"
	"testing"
	"time"

	"github.com/superade/superade/internal/domain"
)

// buildTwoAttemptRework 铺一条与 TestReplayReworkAttemptTwoFailureLocate 同形状的
// 两轮流程：attempt0 上报+进评审 -> 打回 -> 重认领 -> attempt1 从种子续号上报。
// 返回 run 与 attempt0 已用的 daemon 最大 seq（服务端发号种子）。
func buildTwoAttemptRework(t *testing.T, h *harness) (runID string, seed int64) {
	t.Helper()
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	runID = run.ID
	epoch := h.toWorking(runID)
	e0 := *epoch

	reportEv(t, h, runID, e0, 1, "assistant", `{"message":{"content":[{"type":"text","text":"第一轮改动"}]}}`)
	if _, err := h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: runID, Epoch: e0, Seq: 2, InputTokens: 10, OutputTokens: 5, CostMicrousd: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.TransitionRun(ctx, h.agent1, runID, TransitionInput{
		To: domain.RunReview, LeaseEpoch: &e0, Evidence: goodEvidence(),
	}); err != nil {
		t.Fatalf("to review: %v", err)
	}
	h.clock.Advance(time.Second)
	if _, err := h.svc.ReviewRun(ctx, h.user, runID, ReviewInput{
		Decision: "reject", Reason: "验收点2没满足", Requirements: []string{"补错误路径测试"},
	}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	seed, err := h.svc.RunDaemonSeq(ctx, h.agent1, runID)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	h.clock.Advance(time.Second)
	epoch2 := h.claim(runID)
	e1 := *epoch2
	reportEv(t, h, runID, e1, seed+1, "assistant", `{"message":{"content":[{"type":"text","text":"第二轮按返工要求补测"}]}}`)
	if _, err := h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: runID, Epoch: e1, Seq: seed + 2, InputTokens: 20, OutputTokens: 8, CostMicrousd: 250,
	}); err != nil {
		t.Fatal(err)
	}
	return runID, seed
}

// assertReworkAttribution 钉住两轮归属：转录各归各轮、成本 100/250、
// 打回决策归第一轮、失败定位锚在打回节点。
func assertReworkAttribution(t *testing.T, h *harness, runID string, seed int64) {
	t.Helper()
	res, err := h.svc.RunReplay(context.Background(), h.user, runID, 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if len(res.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(res.Attempts))
	}
	a0, a1 := res.Attempts[0], res.Attempts[1]
	if a0.Events < 1 || a1.Events < 1 {
		t.Fatalf("两轮都应各有事件: a0=%d a1=%d", a0.Events, a1.Events)
	}
	if a0.CostMicrousd != 100 || a1.CostMicrousd != 250 {
		t.Fatalf("逐 attempt 成本切分错: a0=%d a1=%d", a0.CostMicrousd, a1.CostMicrousd)
	}
	if a0.FailureReasonCode != "review_rejected" {
		t.Fatalf("第一轮失败归因 = %q, want review_rejected", a0.FailureReasonCode)
	}
	if a1.FailureReasonCode != "" {
		t.Fatalf("第二轮尚无失败: %+v", a1)
	}
	if res.Failure == nil || res.Failure.ReasonCode != "review_rejected" || res.Failure.Attempt != 0 {
		t.Fatalf("failure = %+v, want review_rejected@attempt0", res.Failure)
	}
	if res.Failure.Index < 0 || res.Timeline[res.Failure.Index].Marker != MarkerReviewReject {
		t.Fatalf("failure.index 未指向打回节点: %+v", res.Failure)
	}
	var sawSecondRound bool
	for _, it := range res.Timeline {
		if it.Src == "daemon" && it.Attempt == 1 && it.Seq == seed+1 &&
			it.Text == "第二轮按返工要求补测" {
			sawSecondRound = true
		}
	}
	if !sawSecondRound {
		t.Fatalf("第二轮事件归属错乱: %+v", res.Timeline)
	}
}

// TestReplayAttemptAttributionUnderClockSkew 模拟库侧时钟相对 app 侧偏移
// （本地稳定红的方向是 VM 钟超前；反向偏移对应旧的 a1=0 签名），断言两轮归属
// 不随之翻转。旧实现（时间戳二次分桶）在注入 ±2h 后必红。
func TestReplayAttemptAttributionUnderClockSkew(t *testing.T) {
	for _, dir := range []struct {
		name string
		tbl  string
	}{
		{"db_ahead", "+ interval '2 hours'"},
		{"db_behind", "- interval '2 hours'"},
	} {
		t.Run(dir.name, func(t *testing.T) {
			h := newHarness(t)
			h.svc = h.service(ciVerifier{accept: true})
			runID, seed := buildTwoAttemptRework(t, h)
			ctx := context.Background()
			if _, err := h.pool.Exec(ctx,
				`UPDATE run_event SET created_at = created_at`+dir.tbl+` WHERE run_id = $1`, runID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.pool.Exec(ctx,
				`UPDATE review_decision SET decided_at = decided_at`+dir.tbl+` WHERE run_id = $1`, runID); err != nil {
				t.Fatal(err)
			}
			assertReworkAttribution(t, h, runID, seed)
			h.events(h.ws)
		})
	}
}

// TestMetricsReviewWaitSampleClockConsistent 评审等待不得因时间源错位丢样。
// 场景对齐真实缺陷：run 的全部服务端时间戳（review_requested_at、决策后的
// decided_at）走服务时钟，而旧实现的 decided_at 走库侧 DEFAULT now()。这里把
// 注入时钟拨到真实时间 +2h（在认领之前拨，租约按服务时钟续，链路合法），旧实现
// 的 approve 决策就会落在 review_requested_at 之前 2h：等待时长为负，被"只取
// 可信段"静默剔除（Samples=0）；修复后 decided_at 与 review_requested_at 同钟源
// 落库，样本保留（Samples=1）。
func TestMetricsReviewWaitSampleClockConsistent(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.clock.Advance(2 * time.Hour) // 服务时钟超前库钟（本地实测的反向即 VM 滞后）
	epoch := h.toWorking(run.ID)
	e0 := *epoch
	if _, err := h.svc.TransitionRun(ctx, h.agent1, run.ID, TransitionInput{
		To: domain.RunReview, LeaseEpoch: &e0, Evidence: goodEvidence(),
	}); err != nil {
		t.Fatalf("to review: %v", err)
	}
	if _, err := h.svc.ReviewRun(ctx, h.user, run.ID, ReviewInput{
		Decision: "approve", Reason: "LGTM",
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	sum, err := h.svc.MetricsSummary(ctx, h.user, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if sum.ReviewWait.Samples != 1 {
		t.Fatalf("review_wait 样本 = %d, want 1（时间源错位不得把样本判成不可信丢掉）", sum.ReviewWait.Samples)
	}
	if sum.ReviewWait.AvgSeconds < 0 {
		t.Fatalf("review_wait 均值为负: %+v", sum.ReviewWait)
	}
}
