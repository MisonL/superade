package service

// MISON-27 验收（回放半场，需真实 PostgreSQL 17）：
//  1. 乱序写入与同 seq 重放后，时间线的流内顺序与条数正确（覆盖 (run_id,seq,src) 分区，
//     daemon 与 server 的同号 seq 是两条独立流，不互斥、不重复）；
//  2. 打回后 attempt=2 的回放能定位上一轮失败原因（review_rejected + 返工要求），
//     failure.index 可跳到对应事件；新轮事件从服务端发号种子之后继续，不被去重吞掉；
//  3. 逐轮 usage 与累计成本、多 attempt 汇总；
//  4. fenced 拒写（旧代次写入）落脊柱痕迹并在时间线打标。

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/superade/superade/internal/domain"
)

func reportEv(t *testing.T, h *harness, runID string, epoch int64, seq int64, kind string, payload string) {
	t.Helper()
	_, err := h.svc.ReportRunEvent(context.Background(), h.agent1, RunEventInput{
		RunID: runID, Epoch: epoch, Seq: seq, Kind: kind, Payload: json.RawMessage(payload),
	})
	if err != nil {
		t.Fatalf("report run=%s seq=%d: %v", runID, seq, err)
	}
}

func TestReplayStreamOrderAndSameSeqDedup(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	// 乱序到达：seq 3 → 1 → 2；再重放 seq=1（断线重发的正常路径，应 dedup 而非重复入库）。
	reportEv(t, h, run.ID, *epoch, 3, "assistant", `{"message":{"content":[{"type":"text","text":"第三条"}]}}`)
	reportEv(t, h, run.ID, *epoch, 1, "assistant", `{"message":{"content":[{"type":"tool_use","name":"EditFile"},{"type":"text","text":"第一条"}]}}`)
	reportEv(t, h, run.ID, *epoch, 2, "user", `{"message":{"content":[{"type":"tool_result","is_error":false}]}}`)
	dup, err := h.svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: *epoch, Seq: 1, Kind: "assistant",
		Payload: json.RawMessage(`{"message":{"content":[{"type":"text","text":"重放的旧 seq"}]}}`),
	})
	if err != nil || !dup {
		t.Fatalf("同 seq 重放应幂等成功: deduped=%v err=%v", dup, err)
	}
	// 用量一段（同流继续发号）。
	if _, err := h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: *epoch, Seq: 4, Model: "m-1", InputTokens: 100, OutputTokens: 40, CostMicrousd: 7000,
	}); err != nil {
		t.Fatal(err)
	}
	// 服务端注入 live_note：server 流自己的 seq 空间，从 1 起——与 daemon 的 seq=1 同号并存。
	if _, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "补充：金额取税后", Intent: string(domain.IntentLiveNote),
		SteerRunID: run.ID, Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := h.svc.RunReplay(ctx, h.user, run.ID, 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}

	// daemon 流：按流内 seq 单调（3,1,2 乱序入库后回放仍是 1,2,3,4），无重复。
	var dSeqs, sSeqs []int64
	for _, it := range res.Timeline {
		switch it.Src {
		case "daemon":
			dSeqs = append(dSeqs, it.Seq)
		case "server":
			sSeqs = append(sSeqs, it.Seq)
		}
	}
	if len(dSeqs) != 4 {
		t.Fatalf("daemon 事件数 = %v, want 4 条（重放不翻倍）", dSeqs)
	}
	for i := 1; i < len(dSeqs); i++ {
		if dSeqs[i-1] >= dSeqs[i] {
			t.Fatalf("daemon 流内序错乱: %v", dSeqs)
		}
	}
	if len(sSeqs) != 1 || sSeqs[0] != 1 {
		t.Fatalf("server 流 = %v, want [1]（live_note 与 daemon seq=1 同号并存）", sSeqs)
	}
	if res.Totals.Events != 5 {
		t.Fatalf("totals.events = %d, want 5", res.Totals.Events)
	}

	// 工具节点与文本摘要从 payload 抽出。
	var sawTool bool
	for _, it := range res.Timeline {
		if it.Src == "daemon" && it.Seq == 1 {
			if it.Tool == nil || it.Tool.Name != "EditFile" {
				t.Fatalf("seq=1 应识别 tool_use/EditFile, got %+v", it.Tool)
			}
			sawTool = true
		}
	}
	if !sawTool {
		t.Fatal("未找到 seq=1 节点")
	}
	// steer 标记 + 评论正文引用。
	var steered bool
	for _, it := range res.Timeline {
		if it.Marker == MarkerSteer {
			steered = true
			if it.Text == "" {
				t.Fatal("steer 节点应带评论摘要")
			}
		}
	}
	if !steered {
		t.Fatal("live_note 未标 steer")
	}

	// 逐段 usage 与累计成本。
	var usage *ReplayUsage
	var cum *int64
	for i := len(res.Timeline) - 1; i >= 0; i-- {
		if res.Timeline[i].Usage != nil {
			usage = res.Timeline[i].Usage
			cum = res.Timeline[i].CumulativeCost
			break
		}
	}
	if usage == nil || usage.InputTokens != 100 || usage.OutputTokens != 40 || usage.CostMicrousd != 7000 {
		t.Fatalf("usage 节点错: %+v", usage)
	}
	if cum == nil || *cum != 7000 {
		t.Fatalf("累计成本错: %v", cum)
	}
	if res.Totals.InTok != 100 || res.Totals.CostMicrousd != 7000 {
		t.Fatalf("totals 与 run_usage 不符: %+v", res.Totals)
	}
	h.events(h.ws)
}

func TestReplayReworkAttemptTwoFailureLocate(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	e0 := *epoch

	// attempt 0：两条转录 + 一段用量，然后带证据进评审。
	reportEv(t, h, run.ID, e0, 1, "assistant", `{"message":{"content":[{"type":"text","text":"第一轮改动"}]}}`)
	if _, err := h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: e0, Seq: 2, InputTokens: 10, OutputTokens: 5, CostMicrousd: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.TransitionRun(ctx, h.agent1, run.ID, TransitionInput{
		To: domain.RunReview, LeaseEpoch: &e0, Evidence: goodEvidence(),
	}); err != nil {
		t.Fatalf("to review: %v", err)
	}
	h.clock.Advance(time.Second)
	// 人打回（review -> queued，attempt+1，返工要求写进 issue_context）。
	if _, err := h.svc.ReviewRun(ctx, h.user, run.ID, ReviewInput{
		Decision: "reject", Reason: "验收点2没满足", Requirements: []string{"补错误路径测试"},
	}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	got, err := h.svc.GetRun(ctx, h.user, run.ID)
	if err != nil || got.Attempt != 1 || got.State != domain.RunQueued {
		t.Fatalf("reject 后 run = %s attempt=%d err=%v", got.State, got.Attempt, err)
	}

	// 服务端发号种子：新认领方必须从已入库的最大 daemon seq 之后继续。
	seed, err := h.svc.RunDaemonSeq(ctx, h.agent1, run.ID)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if seed != 2 {
		t.Fatalf("seed = %d, want 2", seed)
	}
	h.clock.Advance(time.Second)
	epoch2 := h.claim(run.ID)
	e1 := *epoch2
	if e1 <= e0 {
		t.Fatalf("重认领 epoch 应递增: %d -> %d", e0, e1)
	}
	// attempt 1：从种子续号上报（撞主键即被吞，这里必须新增成功）。
	reportEv(t, h, run.ID, e1, seed+1, "assistant", `{"message":{"content":[{"type":"text","text":"第二轮按返工要求补测"}]}}`)
	if _, err := h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: e1, Seq: seed + 2, InputTokens: 20, OutputTokens: 8, CostMicrousd: 250,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := h.svc.RunReplay(ctx, h.user, run.ID, 0)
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
	if a1.FailureReasonCode != "" {
		t.Fatalf("第二轮尚无失败: %+v", a1)
	}
	if a0.FailureReasonCode != "review_rejected" {
		t.Fatalf("第一轮失败归因 = %q, want review_rejected", a0.FailureReasonCode)
	}

	// 失败定位：锚到上一轮打回事件，可跳转。
	if res.Failure == nil {
		t.Fatal("failure 缺失")
	}
	if res.Failure.ReasonCode != "review_rejected" || res.Failure.Attempt != 0 {
		t.Fatalf("failure = %+v, want review_rejected@attempt0", res.Failure)
	}
	if res.Failure.Index < 0 || res.Timeline[res.Failure.Index].Marker != MarkerReviewReject {
		t.Fatalf("failure.index 未指向打回节点: %+v", res.Failure)
	}

	// rework_queued 边界与返工要求（issue_context 只读并入）都要在时间线上。
	var sawBoundary, sawRework bool
	for _, it := range res.Timeline {
		if it.Marker == MarkerReworkQueued {
			sawBoundary = true
		}
		if it.Marker == MarkerRework && it.ReasonCode == "" {
			sawRework = true // 打回返工的 requirements 条目（无独立 reason_code）
		}
	}
	if !sawBoundary {
		t.Fatal("缺 rework_queued 边界节点")
	}
	if !sawRework {
		t.Fatal("缺返工要求节点（issue_context.rework）")
	}
	// 第二轮事件不得被第一轮同 seq 吞掉：daemon 流里应有 seq=seed+1 的文本。
	var sawSecondRounds bool
	for _, it := range res.Timeline {
		if it.Src == "daemon" && it.Attempt == 1 && it.Seq == seed+1 &&
			it.Tool == nil && it.Text == "第二轮按返工要求补测" {
			sawSecondRounds = true
		}
	}
	if !sawSecondRounds {
		t.Fatalf("第二轮事件未从种子续号入库: %+v", res.Timeline)
	}
	// 累计成本贯穿两轮（挂在最后一个 usage 节点上）。
	var last *ReplayItem
	for i := len(res.Timeline) - 1; i >= 0; i-- {
		if res.Timeline[i].Usage != nil {
			last = &res.Timeline[i]
			break
		}
	}
	if last == nil || last.CumulativeCost == nil || *last.CumulativeCost != 350 {
		var dump []any
		if last != nil {
			dump = []any{last.Src, last.Seq, last.CumulativeCost}
		}
		t.Fatalf("最终累计成本 = %v, want 350", dump)
	}
	if !res.ContextAvailable || res.ContextRevision < 1 {
		t.Fatalf("上下文应可读: %+v", res)
	}
	h.events(h.ws)
}

func TestReplayFencedRejectMarker(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	reportEv(t, h, run.ID, *epoch, 1, "assistant", `{"text":"新代次写入"}`)

	// 模拟旧代次 daemon 迟到的写入：fence 拒（fenced）→ handler 侧补痕（RecordLeaseReject）
	// → 回放时间线出现 fenced_reject 标记。
	if _, err := h.svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: *epoch + 99, Seq: 2, Kind: "assistant", Payload: json.RawMessage(`{}`),
	}); err == nil {
		t.Fatal("旧代次写入应被拒")
	} else if se := mustSvcErr(t, err); se.Code != "fenced" {
		t.Fatalf("拒绝码 = %s", se.Code)
	}
	if err := h.svc.RecordLeaseReject(ctx, h.agent1, run.ID, "run.event", "fenced"); err != nil {
		t.Fatalf("record: %v", err)
	}
	// 抑制窗：同 run 同码 30s 内只留一条痕迹（旧 daemon 排队重发的每条 nack 不刷脊柱）。
	if err := h.svc.RecordLeaseReject(ctx, h.agent1, run.ID, "run.event", "fenced"); err != nil {
		t.Fatalf("record 2: %v", err)
	}
	var rejects int
	if err := h.pool.QueryRow(ctx,
		`SELECT count(*) FROM event WHERE workspace_id=$1 AND run_id=$2 AND verb='run.fenced_reject'`,
		h.ws, run.ID).Scan(&rejects); err != nil {
		t.Fatal(err)
	}
	if rejects != 1 {
		t.Fatalf("抑制窗失效：fenced_reject 痕迹 = %d, want 1", rejects)
	}
	res, err := h.svc.RunReplay(ctx, h.user, run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, it := range res.Timeline {
		if it.Marker == MarkerFencedReject && it.ReasonCode == "fenced" {
			found = true
		}
	}
	if !found {
		t.Fatalf("fenced_reject 标记缺失: %+v", res.Timeline)
	}
	// 被拒写入没有污染转录流。
	for _, it := range res.Timeline {
		if it.Src == "daemon" && it.Seq == 2 {
			t.Fatal("被拒事件不应入库")
		}
	}
	h.events(h.ws)
}
