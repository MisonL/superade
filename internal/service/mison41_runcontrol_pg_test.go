package service

// MISON-41 服务端控制面验收（需真实 PostgreSQL）：
//  - cancel：意图落 cancelling → 投递控制帧（来源/request_id/epoch）→ daemon ack 落
//    cancelled 终态、收租约、写明来源与信号链；重放 ack 不产生二次终态；
//  - 竞态：done 先到则取消 409；取消先到则迟到的 run.done 被吸收；
//  - interrupt：落 interrupted（非终态）→ ack 留痕但**不**释放租约（续跑/再取消都要
//    同代次 epoch）；之后可续跑（→working）或取消收口；
//  - 掉线补投：PendingRunControls 按意图事件还原同一 request_id / source / epoch，
//    且只发给租约持有者 runtime；
//  - 越权：占用态/orphaned 的取消、打断只有 run 自己的 agent 与人类能下达；
//  - 超限事件：分块头校验（合法收、非法拒）、超限直发拒收、收尾核分块完整性；
//  - 进程树残留：ack TreeGone=false 时终态落 cancelled 且 last_error_code 留痕。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/superade/superade/internal/daemon/protocol"
	"github.com/superade/superade/internal/domain"
)

type fakeControlRouter struct {
	cancels    []RunControlCommand
	interrupts []RunControlCommand
	failNext   bool
}

func (f *fakeControlRouter) SendCancel(_ string, cmd RunControlCommand) error {
	f.cancels = append(f.cancels, cmd)
	return nil
}
func (f *fakeControlRouter) SendInterrupt(_ string, cmd RunControlCommand) error {
	f.interrupts = append(f.interrupts, cmd)
	return nil
}

// controlHarness 建一套挂了假控制路由的服务（同一连接池/身份夹具）。
func controlHarness(t *testing.T) (*harness, *fakeControlRouter, *Service) {
	t.Helper()
	h := newHarness(t)
	router := &fakeControlRouter{}
	svc, err := New(h.pool, h.appender(), Options{
		LeaseTTL: 45 * time.Second, Now: h.clock.Now, RunControl: router,
	})
	if err != nil {
		t.Fatalf("service with control router: %v", err)
	}
	return h, router, svc
}

func TestCancelRunDeliversAndAckClosesTerminal(t *testing.T) {
	h, router, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	out, err := svc.CancelRun(ctx, h.user, run.ID, "用户点取消")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if out.State != domain.RunCancelling {
		t.Fatalf("占用态取消应落 cancelling，实际 %s", out.State)
	}
	// 控制帧已下发：来源=user、带 request_id 与租约代次。
	if len(router.cancels) != 1 {
		t.Fatalf("应下发 1 条 run.cancel，实际 %d", len(router.cancels))
	}
	cmd := router.cancels[0]
	if cmd.RunID != run.ID || cmd.Source != "user" || cmd.RequestID == "" || cmd.Epoch != *epoch || cmd.Reason != "用户点取消" {
		t.Fatalf("控制帧字段不符: %+v", cmd)
	}

	// 重连补投读回同一份意图（request_id 不换）。
	pending, err := svc.PendingRunControls(ctx, h.agent1, "rt-1")
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(pending) != 1 || pending[0].Kind != StopKindCancel ||
		pending[0].RequestID != cmd.RequestID || pending[0].Source != "user" || pending[0].Epoch != *epoch {
		t.Fatalf("待补投控制帧应与原意图一致: %+v", pending)
	}

	// daemon 回执：进程树按 SIGTERM 收干净 → 终态 cancelled。
	acked, err := svc.DaemonRunCancelled(ctx, h.agent1, RunCancelledInput{
		RunID: run.ID, Epoch: *epoch, RequestID: cmd.RequestID, Source: "user",
		Reason: "用户点取消", Escalation: "sigterm", TreeGone: true,
	})
	if err != nil {
		t.Fatalf("cancel ack: %v", err)
	}
	if acked.State != domain.RunCancelled || acked.EndedAt == nil {
		t.Fatalf("ack 后应为 cancelled 终态且落 ended_at: %+v", acked)
	}
	if acked.LastErrorCode != nil && *acked.LastErrorCode != "" {
		t.Fatalf("收干净时不该留残留错误码: %s", *acked.LastErrorCode)
	}
	// 租约已收（expires_at 不再在将来）。
	lease, err := h.q.GetLease(ctx, run.ID)
	if err != nil {
		t.Fatalf("get lease: %v", err)
	}
	if lease.ExpiresAt.After(h.clock.Now()) {
		t.Fatalf("取消终态应释放租约: expires_at=%s now=%s", lease.ExpiresAt, h.clock.Now())
	}
	// 待补投清空。
	pending, _ = svc.PendingRunControls(ctx, h.agent1, "rt-1")
	if len(pending) != 0 {
		t.Fatalf("终态后不应再补投: %+v", pending)
	}

	// 重放 ack：幂等，不产生二次终态（审计里到 cancelled 的迁移仍只有一条）。
	again, err := svc.DaemonRunCancelled(ctx, h.agent1, RunCancelledInput{
		RunID: run.ID, Epoch: *epoch, Escalation: "sigterm", TreeGone: true,
	})
	if err != nil || again.State != domain.RunCancelled {
		t.Fatalf("重放 ack 应幂等返回 cancelled: state=%s err=%v", again.State, err)
	}
	// 再点一次取消也幂等。
	if again2, err := svc.CancelRun(ctx, h.user, run.ID, "再点一次"); err != nil || again2.State != domain.RunCancelled {
		t.Fatalf("重复取消应幂等: state=%s err=%v", again2.State, err)
	}
	cancelledTransitions := 0
	for _, ev := range h.readEvents(h.ws) {
		if ev.Verb != "run.transition" {
			continue
		}
		var p struct {
			To               string `json:"to"`
			CancelSource     string `json:"cancel_source"`
			CancelEscalation string `json:"cancel_escalation"`
			CancelTreeGone   *bool  `json:"cancel_tree_gone"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		if p.To == domain.RunCancelled {
			cancelledTransitions++
			if p.CancelSource != "user" || p.CancelEscalation != "sigterm" || p.CancelTreeGone == nil || !*p.CancelTreeGone {
				t.Fatalf("取消终态的审计载荷应写明来源与收口结果: %+v", p)
			}
		}
	}
	if cancelledTransitions != 1 {
		t.Fatalf("到 cancelled 的终态迁移应恰好 1 条，实际 %d", cancelledTransitions)
	}

	// 回放时间线：取消请求/确认/终止都能看见（来源、信号链）。
	replay, err := svc.RunReplay(ctx, h.user, run.ID, 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	markers := map[string]bool{}
	for _, it := range replay.Timeline {
		markers[it.Marker] = true
	}
	for _, want := range []string{MarkerCancelRequested, MarkerCancelAck, MarkerCancel} {
		if !markers[want] {
			t.Fatalf("回放应含 %s 标记，实际 %v", want, markers)
		}
	}
	h.verifyChain(h.ws)
}

func TestCancelAckResidualProcessLeavesTrace(t *testing.T) {
	h, _, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := svc.CancelRun(ctx, h.user, run.ID, "取消"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	acked, err := svc.DaemonRunCancelled(ctx, h.agent1, RunCancelledInput{
		RunID: run.ID, Epoch: *epoch, Source: "user", Escalation: "sigkill",
		TreeGone: false, ResidualPIDs: 1,
	})
	if err != nil {
		t.Fatalf("ack: %v", err)
	}
	if acked.State != domain.RunCancelled {
		t.Fatalf("残留也应按取消终态落库: %s", acked.State)
	}
	if acked.LastErrorCode == nil || *acked.LastErrorCode != "cancel_residual_process" {
		t.Fatalf("未收干净必须留 last_error_code=cancel_residual_process，实际 %v", acked.LastErrorCode)
	}
}

func TestCancelVsDoneFirstWins(t *testing.T) {
	ctx := context.Background()

	// 场景 A：run.done 先到 → review 已成立，再取消被状态机拒（409），终态不被覆盖。
	hA, _, svcA := controlHarness(t)
	projA := hA.project()
	issA := hA.issueWith(hA.user, projA.ID, "none")
	runA, _ := hA.enqueue(hA.user, issA.ID, "agent-1")
	epochA := hA.toWorking(runA.ID)
	if _, err := svcA.RunDone(ctx, hA.agent1, RunDoneInput{RunID: runA.ID, Epoch: *epochA, Evidence: *goodEvidence()}); err != nil {
		t.Fatalf("done first: %v", err)
	}
	_, err := svcA.CancelRun(ctx, hA.user, runA.ID, "晚了")
	if err == nil {
		t.Fatal("done 已进 review 后再取消应被拒")
	}
	if se := mustSvcErr(t, err); se.Status != 409 {
		t.Fatalf("期望 409，实际 %d (%s)", se.Status, se.Code)
	}
	gotA, _ := svcA.GetRun(ctx, hA.user, runA.ID)
	if gotA.State != domain.RunReview {
		t.Fatalf("done 先到应保持 review，实际 %s", gotA.State)
	}

	// 场景 B：取消先到（cancelling）→ 迟到的 run.done 被吸收，不开 review，终态唯一。
	hB, _, svcB := controlHarness(t)
	projB := hB.project()
	issB := hB.issueWith(hB.user, projB.ID, "none")
	runB, _ := hB.enqueue(hB.user, issB.ID, "agent-1")
	epochB := hB.toWorking(runB.ID)
	if _, err := svcB.CancelRun(ctx, hB.user, runB.ID, "取消"); err != nil {
		t.Fatalf("cancel first: %v", err)
	}
	absorbed, err := svcB.RunDone(ctx, hB.agent1, RunDoneInput{RunID: runB.ID, Epoch: *epochB, Evidence: *goodEvidence()})
	if err != nil {
		t.Fatalf("cancelling 中的 run.done 应被吸收而不是报错: %v", err)
	}
	if absorbed.State != domain.RunCancelling {
		t.Fatalf("迟到的 done 不应改状态，实际 %s", absorbed.State)
	}
	acked, err := svcB.DaemonRunCancelled(ctx, hB.agent1, RunCancelledInput{
		RunID: runB.ID, Epoch: *epochB, Source: "user", Escalation: "sigint", TreeGone: true,
	})
	if err != nil || acked.State != domain.RunCancelled {
		t.Fatalf("ack 后应 cancelled: state=%s err=%v", acked.State, err)
	}
	// 终态之后的 done 重放同样吸收（不产生第二个终态）。
	if late, err := svcB.RunDone(ctx, hB.agent1, RunDoneInput{RunID: runB.ID, Epoch: *epochB, Evidence: *goodEvidence()}); err != nil || late.State != domain.RunCancelled {
		t.Fatalf("终态后 done 重放应幂等吸收: state=%s err=%v", late.State, err)
	}
	replay, err := svcB.RunReplay(ctx, hB.user, runB.ID, 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	for _, it := range replay.Timeline {
		if it.Marker == MarkerReviewRequested {
			t.Fatalf("取消先到的 run 不应出现 review 节点: %+v", it)
		}
	}

	// 场景 C：旧代次的取消回执被围栏拒绝。
	hC, _, svcC := controlHarness(t)
	projC := hC.project()
	issC := hC.issueWith(hC.user, projC.ID, "none")
	runC, _ := hC.enqueue(hC.user, issC.ID, "agent-1")
	epochC := hC.toWorking(runC.ID)
	if _, err := svcC.CancelRun(ctx, hC.user, runC.ID, "取消"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	_, err = svcC.DaemonRunCancelled(ctx, hC.agent1, RunCancelledInput{
		RunID: runC.ID, Epoch: *epochC + 99, Source: "user", Escalation: "sigint", TreeGone: true,
	})
	if se := mustSvcErr(t, err); se.Code != "fenced" {
		t.Fatalf("旧代次回执应 fenced，实际 %s", se.Code)
	}
}

func TestInterruptRunParksThenCancelCloses(t *testing.T) {
	h, router, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	out, err := svc.InterruptRun(ctx, h.user, run.ID, "人要看现场")
	if err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if out.State != domain.RunInterrupted {
		t.Fatalf("打断应落 interrupted（非终态），实际 %s", out.State)
	}
	if out.EndedAt != nil {
		t.Fatalf("interrupted 不是终态，不该落 ended_at")
	}
	if len(router.interrupts) != 1 || router.interrupts[0].Source != "user" || router.interrupts[0].RequestID == "" {
		t.Fatalf("应下发带来源的 run.interrupt: %+v", router.interrupts)
	}
	// 意图成立但 daemon 还没回执：待补投里能看到这条打断。
	pending, _ := svc.PendingRunControls(ctx, h.agent1, "rt-1")
	if len(pending) != 1 || pending[0].Kind != StopKindInterrupt {
		t.Fatalf("待补投应含打断意图: %+v", pending)
	}

	acked, err := svc.DaemonRunInterrupted(ctx, h.agent1, RunInterruptedInput{
		RunID: run.ID, Epoch: *epoch, RequestID: router.interrupts[0].RequestID,
		Source: "user", Escalation: "sigint", TreeGone: true, SessionRef: "sess-1",
	})
	if err != nil || acked.State != domain.RunInterrupted {
		t.Fatalf("interrupt ack: state=%s err=%v", acked.State, err)
	}
	// 返修 F4：打断 ack **不**释放租约。SPEC-P1-03 §3 的 interrupted→working（续跑）与
	// interrupted→cancelling 都要持有者带同代次 epoch 走，而 NeedsLease(interrupted) 要求
	// 租约未过期——ack 一释放，持有者就再也回不到自己的 run，只能等 TTL 到点被收成
	// orphaned 重派（等于"打断"实际是"终止"）。
	lease, _ := h.q.GetLease(ctx, run.ID)
	if !lease.ExpiresAt.After(h.clock.Now()) || lease.Epoch != *epoch {
		t.Fatalf("打断 ack 后租约应仍是活的且代次不变: epoch=%d want %d expires=%s now=%s",
			lease.Epoch, *epoch, lease.ExpiresAt, h.clock.Now())
	}
	// 同一 request_id 的 ack 重放幂等（挂起态内重复回执不重复写留痕）。
	if _, err := svc.DaemonRunInterrupted(ctx, h.agent1, RunInterruptedInput{
		RunID: run.ID, Epoch: *epoch, RequestID: router.interrupts[0].RequestID,
		Source: "user", Escalation: "sigint", TreeGone: true,
	}); err != nil {
		t.Fatalf("重复 ack 应幂等: %v", err)
	}
	if n := countRunEventKind(t, svc, h, run.ID, runEventInterruptAcked); n != 1 {
		t.Fatalf("同一 request_id 的 ack 重放不该二次留痕，实际 %d 条", n)
	}
	interruptAudits := 0
	for _, ev := range h.readEvents(h.ws) {
		if ev.Verb == "run.interrupt" {
			interruptAudits++
		}
	}
	if interruptAudits != 1 {
		t.Fatalf("run.interrupt 审计应恰好 1 条，实际 %d", interruptAudits)
	}
	// 持有者带同代次 epoch 续跑（session_ref 留痕的意义就在这条边上）。
	resumed, err := svc.TransitionRun(ctx, h.agent1, run.ID,
		TransitionInput{To: domain.RunWorking, LeaseEpoch: epoch, Reason: "接着跑"})
	if err != nil {
		t.Fatalf("interrupted -> working 续跑应被接受（租约仍在持有者手里）: %v", err)
	}
	if resumed.State != domain.RunWorking {
		t.Fatalf("续跑后状态应是 working，实际 %s", resumed.State)
	}
	// 上一轮打断意图不应再补投（状态已离开 interrupted）。
	if pending, _ := svc.PendingRunControls(ctx, h.agent1, "rt-1"); len(pending) != 0 {
		t.Fatalf("续跑后不应再补投上一轮打断: %+v", pending)
	}

	// 第二轮打断必须带**新** request_id 才被认作一次新确认（返修 F7：幂等锚点按
	// request_id 配对，否则新一轮 ack 会被上一轮的 acked 事件吞掉）。
	round2, err := svc.InterruptRun(ctx, h.user, run.ID, "再看一次现场")
	if err != nil || round2.State != domain.RunInterrupted {
		t.Fatalf("第二轮打断: state=%s err=%v", round2.State, err)
	}
	req2 := router.interrupts[1].RequestID
	if req2 == router.interrupts[0].RequestID || req2 == "" {
		t.Fatalf("第二轮应是独立意图: %q", req2)
	}
	if _, err := svc.DaemonRunInterrupted(ctx, h.agent1, RunInterruptedInput{
		RunID: run.ID, Epoch: *epoch, RequestID: req2,
		Source: "user", Escalation: "sigint", TreeGone: true, SessionRef: "sess-2",
	}); err != nil {
		t.Fatalf("第二轮 ack: %v", err)
	}
	if n := countRunEventKind(t, svc, h, run.ID, runEventInterruptAcked); n != 2 {
		t.Fatalf("第二轮打断的 ack 必须另留一条痕（不能被上一轮吞掉），实际 %d 条", n)
	}

	// 挂起的 interrupted 可以被取消收口成终态（已收过 DA 的进程只回 already_gone）。
	cancelOut, err := svc.CancelRun(ctx, h.user, run.ID, "还是取消吧")
	if err != nil {
		t.Fatalf("cancel after interrupt: %v", err)
	}
	if cancelOut.State != domain.RunCancelling {
		t.Fatalf("interrupted 取消应走 cancelling：%s", cancelOut.State)
	}
	final, err := svc.DaemonRunCancelled(ctx, h.agent1, RunCancelledInput{
		RunID: run.ID, Epoch: *epoch, Source: "user", Escalation: "already_gone", TreeGone: true,
	})
	if err != nil || final.State != domain.RunCancelled {
		t.Fatalf("已中断 run 的取消回执应收口成 cancelled: state=%s err=%v", final.State, err)
	}

	replay, err := svc.RunReplay(ctx, h.user, run.ID, 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	markers := map[string]bool{}
	for _, it := range replay.Timeline {
		markers[it.Marker] = true
	}
	for _, want := range []string{MarkerInterrupt, MarkerInterruptAck, MarkerCancelRequested, MarkerCancelAck} {
		if !markers[want] {
			t.Fatalf("回放应含 %s，实际 %v", want, markers)
		}
	}
}

func TestReportRunEventChunkValidation(t *testing.T) {
	h, _, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	raw := []byte(`{"text":"` + strings.Repeat("<a>", 120*1024) + `"}`)
	chunks := protocol.SplitEventChunks("assistant", raw, protocol.MaxEventPayloadBytes)
	if len(chunks) == 0 {
		t.Fatal("构造的超限事件应分块")
	}
	for i, ch := range chunks {
		payload, perr := ch.Payload()
		if perr != nil {
			t.Fatalf("chunk payload: %v", perr)
		}
		if _, err := svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
			RunID: run.ID, Epoch: *epoch, Seq: int64(i + 1), Kind: "assistant", Payload: payload,
		}); err != nil {
			t.Fatalf("第 %d 块应被受理: %v", i, err)
		}
	}
	// 落库形态可判读：chunk 头完整、truncated 与哈希都在。
	evs, err := svc.ListRunEvents(ctx, h.user, run.ID, 50, 0)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(evs) != len(chunks) {
		t.Fatalf("应落 %d 条分块事件，实际 %d", len(chunks), len(evs))
	}
	meta, ok := protocol.ChunkMetaOf(evs[0].Payload)
	if !ok || meta.Count != len(chunks) {
		t.Fatalf("落库事件应保留分块留痕头: ok=%v meta=%+v", ok, meta)
	}
	if meta.FullSHA256 == meta.KeptSHA256 {
		t.Fatalf("构造用例应触发截断（full != kept）: %+v", meta)
	}

	// 自报头造假：count 越界 → chunk_invalid。
	bad := protocol.ChunkEvent{Chunked: true, V: protocol.ChunkEventVersion, Chunk: protocol.ChunkMeta{
		Index: 0, Count: 99, Kind: "assistant", TotalBytes: 10, KeptBytes: 10,
		FullSHA256: "sha256:" + strings.Repeat("a", 64), KeptSHA256: "sha256:" + strings.Repeat("a", 64),
	}, Text: "x"}
	badRaw, _ := json.Marshal(bad)
	_, err = svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: *epoch, Seq: 999, Kind: "assistant", Payload: badRaw,
	})
	if se := mustSvcErr(t, err); se.Code != "chunk_invalid" {
		t.Fatalf("伪造分块头应被拒 chunk_invalid，实际 %s", se.Code)
	}
	// 超限直发（旧版 daemon 行为）→ payload_too_large，显式拒收不静默丢。
	huge := []byte(`{"text":"` + strings.Repeat("x", protocol.MaxEventPayloadBytes+10) + `"}`)
	_, err = svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: *epoch, Seq: 1000, Kind: "assistant", Payload: huge,
	})
	if se := mustSvcErr(t, err); se.Code != "payload_too_large" {
		t.Fatalf("超限直发应被拒 payload_too_large，实际 %s", se.Code)
	}
}

// TestCancelNonOccupiedIsDirectTerminal：未占用态的取消不经过 daemon，直接终态并写明来源。
func TestCancelNonOccupiedIsDirectTerminal(t *testing.T) {
	h, router, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	out, err := svc.CancelRun(ctx, h.user, run.ID, "还没跑就取消")
	if err != nil {
		t.Fatalf("cancel queued: %v", err)
	}
	if out.State != domain.RunCancelled || out.EndedAt == nil {
		t.Fatalf("queued 取消应直接终态: %+v", out.State)
	}
	if len(router.cancels) != 0 {
		t.Fatalf("没有执行体时不该下发控制帧: %+v", router.cancels)
	}
	evs, _ := svc.ListRunEvents(ctx, h.user, run.ID, 50, 0)
	var sawAck bool
	for _, ev := range evs {
		if ev.Kind != RunEventCancelAcked {
			continue
		}
		var ack stopAckEvent
		if err := json.Unmarshal(ev.Payload, &ack); err != nil {
			t.Fatalf("cancel_acked payload: %v", err)
		}
		sawAck = true
		if ack.Source != "user" || ack.Escalation != EscalationNoExecutor || !ack.TreeGone {
			t.Fatalf("直接终态也写明来源与无可收执行体: %+v", ack)
		}
	}
	if !sawAck {
		t.Fatal("直接终态应落 cancel_acked 事件（回放可见）")
	}
	var transitions int
	for _, ev := range h.readEvents(h.ws) {
		if ev.Verb == "run.transition" {
			transitions++
		}
	}
	if transitions != 1 {
		t.Fatalf("queued→cancelled 应恰好一条迁移审计，实际 %d", transitions)
	}
}

// countRunEventKind 数该 run 上某一类 run_event 的条数（幂等与"是否二次留痕"的判据）。
func countRunEventKind(t *testing.T, svc *Service, h *harness, runID, kind string) int {
	t.Helper()
	evs, err := svc.ListRunEvents(context.Background(), h.user, runID, 200, 0)
	if err != nil {
		t.Fatalf("list run events: %v", err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

// TestCrossAgentStopOnOccupiedRunForbidden 验返修 F1（Verifier P1-1）：占用态的取消/打断
// 由服务端下达时不要求 epoch（CollabDriven 绕开围栏），于是"agent 只能动自己名下的 run"
// 这条必须显式核回来——否则同 workspace 的另一个 agent 就能终止别人正在跑的进程树。
func TestCrossAgentStopOnOccupiedRunForbidden(t *testing.T) {
	h, router, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run.ID)

	if _, err := svc.CancelRun(ctx, h.agent2, run.ID, "别的 agent 点取消"); err == nil {
		t.Fatal("跨 agent 取消占用态 run 应被拒")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("跨 agent 取消应 403 not_your_run，实际 %d/%s", se.Status, se.Code)
	}
	if _, err := svc.InterruptRun(ctx, h.agent2, run.ID, "别的 agent 打断"); err == nil {
		t.Fatal("跨 agent 打断占用态 run 应被拒")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("跨 agent 打断应 403 not_your_run，实际 %d/%s", se.Status, se.Code)
	}
	// 拒绝要干净：不改状态、不下发控制帧。
	cur, err := svc.GetRun(ctx, h.user, run.ID)
	if err != nil || cur.State != domain.RunWorking {
		t.Fatalf("越权请求不该改状态: state=%s err=%v", cur.State, err)
	}
	if len(router.cancels) != 0 || len(router.interrupts) != 0 {
		t.Fatalf("越权请求不该下发控制帧: cancels=%v interrupts=%v", router.cancels, router.interrupts)
	}
	// 正路没被误伤：人类 actor 可以（取消本来就是给人的控制面）。
	if out, err := svc.CancelRun(ctx, h.user, run.ID, "真人取消"); err != nil || out.State != domain.RunCancelling {
		t.Fatalf("用户取消应成功: state=%s err=%v", out.State, err)
	}
	// 持有者 agent 自己也可以。
	issB := h.issueWith(h.user, proj.ID, "none")
	runB, _ := h.enqueue(h.user, issB.ID, "agent-1")
	h.toWorking(runB.ID)
	if out, err := svc.CancelRun(ctx, h.agent1, runB.ID, "自己收"); err != nil || out.State != domain.RunCancelling {
		t.Fatalf("持有者 agent 取消自己的 run 应成功: state=%s err=%v", out.State, err)
	}
	// MISON-47（N8 收口）：queued 这类无执行体的状态也不放开——cancelTarget 直接落
	// 终态，跳过归属门等于别的 agent 能凭空终结他人名下的 run。人类 actor 仍可。
	issC := h.issueWith(h.user, proj.ID, "none")
	runC, _ := h.enqueue(h.user, issC.ID, "agent-1")
	if _, err := svc.CancelRun(ctx, h.agent2, runC.ID, "queued 取消"); err == nil {
		t.Fatal("跨 agent 取消他人 queued run 应被拒（MISON-47）")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("跨 agent 取消 queued 应 403 not_your_run，实际 %d/%s", se.Status, se.Code)
	}
	if got, _ := svc.GetRun(ctx, h.user, runC.ID); got.State != domain.RunQueued {
		t.Fatalf("越权取消不该改状态，实际 %s", got.State)
	}
	if out, err := svc.CancelRun(ctx, h.user, runC.ID, "真人取消 queued"); err != nil || out.State != domain.RunCancelled {
		t.Fatalf("用户取消他人 queued run 应照旧成功: state=%s err=%v", out.State, err)
	}
	// orphaned 的取消落 cancelling（cancelTarget），也走控制面：跨 agent 同样 403。
	issD := h.issueWith(h.user, proj.ID, "none")
	runD, _ := h.enqueue(h.user, issD.ID, "agent-1")
	h.toWorking(runD.ID)
	h.clock.Advance(60 * time.Second) // 超过 45s 租约 TTL
	if _, rerr := svc.RecoverExpiredLeases(ctx, h.admin); rerr != nil {
		t.Fatalf("recover expired: %v", rerr)
	}
	if got, _ := svc.GetRun(ctx, h.user, runD.ID); got.State != domain.RunOrphaned {
		t.Fatalf("用例前提：working 租约过期应收成 orphaned，实际 %s", got.State)
	}
	if _, err := svc.CancelRun(ctx, h.agent2, runD.ID, "越权取消孤儿"); err == nil {
		t.Fatal("跨 agent 取消 orphaned run 应被拒")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("跨 agent 取消 orphaned 应 403 not_your_run，实际 %d/%s", se.Status, se.Code)
	}
	h.verifyChain(h.ws)
}

// TestPendingControlsOnlyForLeaseHolder 验返修 F5：补投只发给租约上记着的那个 runtime。
// 同一 agent 有多个 runtime（换机、改 runtime 名）时，让非持有者连上并替它回
// no_record，等于把远端还在跑的 run 收成终态。
func TestPendingControlsOnlyForLeaseHolder(t *testing.T) {
	h, _, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run.ID)
	if _, err := svc.CancelRun(ctx, h.user, run.ID, "取消"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	mine, err := svc.PendingRunControls(ctx, h.agent1, "rt-1")
	if err != nil || len(mine) != 1 {
		t.Fatalf("持有者 runtime 应看到待补投: n=%d err=%v", len(mine), err)
	}
	if mine[0].RuntimeID != "rt-1" {
		t.Fatalf("意图应带上租约持有者，供投递过滤: %+v", mine[0])
	}
	other, err := svc.PendingRunControls(ctx, h.agent1, "rt-other")
	if err != nil {
		t.Fatalf("pending(rt-other): %v", err)
	}
	if len(other) != 0 {
		t.Fatalf("非持有者 runtime 不该收到补投意图: %+v", other)
	}
	// 调用方没报 runtime 身份时按名下 run 返回（保留"执行体从未上线"时的签收路径）。
	all, err := svc.PendingRunControls(ctx, h.agent1, "")
	if err != nil || len(all) != 1 {
		t.Fatalf("未指定 runtime 时应照旧返回: n=%d err=%v", len(all), err)
	}
	// 跨 agent 仍不可见。
	asOther, err := svc.PendingRunControls(ctx, h.agent2, "rt-1")
	if err != nil {
		t.Fatalf("pending(agent2): %v", err)
	}
	if len(asOther) != 0 {
		t.Fatalf("跨 agent 不该看到别人的补投意图: %+v", asOther)
	}
}

// TestLateControlAckOnConcludedRunIsAbsorbed 验返修 F3：结论已定的 run 收到迟到的取消/
// 打断回执按吸收处理（幂等 200），不返 409 让 daemon 反复重投——attach 应答会把
// "run 已被收口"的指令带给重连的 daemon，那条 ack 需要一个安静落点。
func TestLateControlAckOnConcludedRunIsAbsorbed(t *testing.T) {
	h, _, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := svc.RunDone(ctx, h.agent1, RunDoneInput{
		RunID: run.ID, Epoch: *epoch, Evidence: *goodEvidence(),
	}); err != nil {
		t.Fatalf("done: %v", err)
	}
	after, err := svc.DaemonRunCancelled(ctx, h.agent1, RunCancelledInput{
		RunID: run.ID, Epoch: *epoch, Source: "user", Escalation: "sigterm", TreeGone: true,
	})
	if err != nil {
		t.Fatalf("结论已定的取消回执应被吸收而不是 409: %v", err)
	}
	if after.State != domain.RunReview {
		t.Fatalf("吸收不得改状态: %s", after.State)
	}
	if _, err := svc.DaemonRunInterrupted(ctx, h.agent1, RunInterruptedInput{
		RunID: run.ID, Epoch: *epoch, Source: "user", Escalation: "sigint", TreeGone: true,
	}); err != nil {
		t.Fatalf("结论已定的打断回执应被吸收: %v", err)
	}
	// 吸收既不留痕也不产生终态迁移。
	if n := countRunEventKind(t, svc, h, run.ID, runEventCancelAcked); n != 0 {
		t.Fatalf("吸收路径不该写 cancel_acked，实际 %d 条", n)
	}
	toCancelled := 0
	for _, ev := range h.readEvents(h.ws) {
		var p struct {
			To string `json:"to"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		if ev.Verb == "run.transition" && p.To == domain.RunCancelled {
			toCancelled++
		}
	}
	if toCancelled != 0 {
		t.Fatalf("吸收不该产生 cancelled 迁移，实际 %d 条", toCancelled)
	}

	// 吸收只针对"结论已定"：还在 working（没有取消意图）时凭空来的回执仍要显式拒绝。
	hB, _, svcB := controlHarness(t)
	projB := hB.project()
	issB := hB.issueWith(hB.user, projB.ID, "none")
	runB, _ := hB.enqueue(hB.user, issB.ID, "agent-1")
	epochB := hB.toWorking(runB.ID)
	if _, err := svcB.DaemonRunCancelled(ctx, hB.agent1, RunCancelledInput{
		RunID: runB.ID, Epoch: *epochB, Source: "user", Escalation: "sigterm", TreeGone: true,
	}); err == nil {
		t.Fatal("working 态凭空来的取消回执应被拒")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "not_cancelling" {
		t.Fatalf("应 409 not_cancelling，实际 %d/%s", se.Status, se.Code)
	}
	if got, _ := svcB.GetRun(ctx, hB.user, runB.ID); got.State != domain.RunWorking {
		t.Fatalf("被拒的回执不该改状态: %s", got.State)
	}
}

// TestRunDoneVerifiesChunkLedger 验返修 F8：超限事件"少送一块"或"正文与自报哈希对不上"
// 时，收尾必须由服务端自己算出缺口并留 chunk_incomplete 痕（不阻断收尾）；
// 齐的场次不多留痕。
// chunkFindings 读回该 run 上的 chunk_incomplete 留痕（服务端核验结果）。
func chunkFindings(t *testing.T, svc *Service, h *harness, runID string) []chunkIntegrityFinding {
	t.Helper()
	evs, err := svc.ListRunEvents(context.Background(), h.user, runID, 200, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var out []chunkIntegrityFinding
	for _, ev := range evs {
		if ev.Kind != runEventChunkIncomplete {
			continue
		}
		var f chunkIntegrityFinding
		if err := json.Unmarshal(ev.Payload, &f); err != nil {
			t.Fatalf("decode finding: %v", err)
		}
		out = append(out, f)
	}
	return out
}

// chunkNodes 取回放里所有 chunk_incomplete 节点（返修 N5：留痕必须在回放里读得出信息）。
func chunkNodes(t *testing.T, svc *Service, h *harness, runID string) ([]ReplayItem, bool) {
	t.Helper()
	replay, err := svc.RunReplay(context.Background(), h.user, runID, 0)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	var out []ReplayItem
	for _, it := range replay.Timeline {
		if it.Marker == MarkerChunkIncomplete {
			out = append(out, it)
		}
	}
	return out, replay.OutputTruncated
}

func TestRunDoneVerifiesChunkLedger(t *testing.T) {
	ctx := context.Background()
	raw := []byte(`{"text":"` + strings.Repeat("<a>", 120*1024) + `"}`)
	chunks := protocol.SplitEventChunks("assistant", raw, protocol.MaxEventPayloadBytes)
	if len(chunks) < 3 {
		t.Fatalf("用例需要多块才能测缺口，实际 %d", len(chunks))
	}
	report := func(t *testing.T, svc *Service, h *harness, runID string, epoch int64, skip int, tamper bool) {
		t.Helper()
		for i, ch := range chunks {
			if i == skip {
				continue
			}
			body := ch
			if tamper && i == 0 {
				// 正文改掉一个字符，自报头不动：逐块受理看不出来（哈希只核形态），
				// 只有收尾时服务端自己算才能发现。
				body.Text = body.Text[:len(body.Text)-1] + "Z"
			}
			payload, perr := body.Payload()
			if perr != nil {
				t.Fatalf("chunk payload: %v", perr)
			}
			if _, err := svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
				RunID: runID, Epoch: epoch, Seq: int64(i + 1), Kind: "assistant", Payload: payload,
			}); err != nil {
				t.Fatalf("第 %d 块应被受理: %v", i, err)
			}
		}
	}

	// 场景 A：最后一块没送出去 → missing_indexes，且缺口位置、原文指纹都能对上。
	hA, _, svcA := controlHarness(t)
	projA := hA.project()
	issA := hA.issueWith(hA.user, projA.ID, "none")
	runA, _ := hA.enqueue(hA.user, issA.ID, "agent-1")
	epochA := hA.toWorking(runA.ID)
	report(t, svcA, hA, runA.ID, *epochA, len(chunks)-1, false)
	if _, err := svcA.RunDone(ctx, hA.agent1, RunDoneInput{
		RunID: runA.ID, Epoch: *epochA, Evidence: *goodEvidence(),
	}); err != nil {
		t.Fatalf("分块缺口只留痕，不该阻断收尾: %v", err)
	}
	fs := chunkFindings(t, svcA, hA, runA.ID)
	if len(fs) != 1 {
		t.Fatalf("应恰好 1 条 chunk_incomplete，实际 %d", len(fs))
	}
	f := fs[0]
	if f.Reason != "missing_indexes" || len(f.MissingIndexes) != 1 || f.MissingIndexes[0] != len(chunks)-1 {
		t.Fatalf("缺口定位不符: %+v", f)
	}
	if f.Count != len(chunks) || f.FullSHA256 != protocol.ChunkSHAOf(raw) {
		t.Fatalf("留痕要能对上原文指纹: %+v", f)
	}
	if f.ActualKeptBytes >= f.KeptBytes {
		t.Fatalf("实际收到的正文应少于自报 kept: %+v", f)
	}
	if got, _ := svcA.GetRun(ctx, hA.user, runA.ID); got.State != domain.RunReview {
		t.Fatalf("留痕不该改变收尾结果: %s", got.State)
	}
	// 返修 N5：留痕必须在回放里读得出信息——有节点、有摘要、并置 output_truncated。
	nodes, outTrunc := chunkNodes(t, svcA, hA, runA.ID)
	if len(nodes) != 1 {
		t.Fatalf("回放应有 1 个 chunk_incomplete 节点，实际 %d", len(nodes))
	}
	if !outTrunc {
		t.Fatal("有分块缺口时回放结果应置 output_truncated")
	}
	if !nodes[0].Truncated {
		t.Fatal("chunk_incomplete 节点自身应标 truncated")
	}
	wantGap := fmt.Sprintf("缺 %d", len(chunks)-1)
	if !strings.Contains(nodes[0].Text, "missing_indexes") || !strings.Contains(nodes[0].Text, wantGap) {
		t.Fatalf("节点摘要要写明缺口的 reason 与块序号: %q", nodes[0].Text)
	}
	if !strings.Contains(nodes[0].Text, fmt.Sprintf("共 %d 块", len(chunks))) {
		t.Fatalf("节点摘要应带台账规模（共几块/收到几块）: %q", nodes[0].Text)
	}

	// 场景 B：块齐、正文与自报一致 → 不多留痕（守卫不会误报）。
	hB, _, svcB := controlHarness(t)
	projB := hB.project()
	issB := hB.issueWith(hB.user, projB.ID, "none")
	runB, _ := hB.enqueue(hB.user, issB.ID, "agent-1")
	epochB := hB.toWorking(runB.ID)
	report(t, svcB, hB, runB.ID, *epochB, -1, false)
	if _, err := svcB.RunDone(ctx, hB.agent1, RunDoneInput{
		RunID: runB.ID, Epoch: *epochB, Evidence: *goodEvidence(),
	}); err != nil {
		t.Fatalf("done: %v", err)
	}
	if fs := chunkFindings(t, svcB, hB, runB.ID); len(fs) != 0 {
		t.Fatalf("完整的分块场次不该留痕: %+v", fs)
	}
	if nodes, _ := chunkNodes(t, svcB, hB, runB.ID); len(nodes) != 0 {
		t.Fatalf("完整场次不该在回放里冒出 chunk_incomplete 节点: %+v", nodes)
	}

	// 场景 C：块齐但正文与自报 kept_sha256 不符 → kept_sha256_mismatch（服务端自己算）。
	hC, _, svcC := controlHarness(t)
	projC := hC.project()
	issC := hC.issueWith(hC.user, projC.ID, "none")
	runC, _ := hC.enqueue(hC.user, issC.ID, "agent-1")
	epochC := hC.toWorking(runC.ID)
	report(t, svcC, hC, runC.ID, *epochC, -1, true)
	if _, err := svcC.RunDone(ctx, hC.agent1, RunDoneInput{
		RunID: runC.ID, Epoch: *epochC, Evidence: *goodEvidence(),
	}); err != nil {
		t.Fatalf("done: %v", err)
	}
	fs = chunkFindings(t, svcC, hC, runC.ID)
	if len(fs) != 1 || fs[0].Reason != "kept_sha256_mismatch" {
		t.Fatalf("自报哈希与送到的正文不符应留 kept_sha256_mismatch: %+v", fs)
	}
	if fs[0].ActualKeptSHA256 == fs[0].KeptSHA256 {
		t.Fatalf("留痕要同时给出自报值与实际值: %+v", fs[0])
	}
	// 摘要里也要能看见"自报与实收哈希不一致"这件事，而不是只有一个 kind 文本。
	if nodes, _ := chunkNodes(t, svcC, hC, runC.ID); len(nodes) != 1 ||
		!strings.Contains(nodes[0].Text, "kept_sha256_mismatch") {
		t.Fatalf("回放节点应写明 kept_sha256_mismatch: %+v", nodes)
	}
}

// TestChunkLedgerGroupsBySequence 验返修 N3：同一 run 里两次内容完全相同的超限输出
// 各自台账都齐时，不能被并成一组误报 duplicate_indexes——分组按 (src, seq) 连续性切，
// 而不是只按 kind + full_sha256。
func TestChunkLedgerGroupsBySequence(t *testing.T) {
	h, _, svc := controlHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	raw := []byte(`{"text":"` + strings.Repeat("<a>", 120*1024) + `"}`)
	chunks := protocol.SplitEventChunks("assistant", raw, protocol.MaxEventPayloadBytes)
	if len(chunks) < 3 {
		t.Fatalf("用例需要多块，实际 %d", len(chunks))
	}
	seq := int64(0)
	send := func(skip int) {
		for i, ch := range chunks {
			if i == skip {
				continue
			}
			payload, perr := ch.Payload()
			if perr != nil {
				t.Fatalf("payload: %v", perr)
			}
			seq++
			if _, err := svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
				RunID: run.ID, Epoch: *epoch, Seq: seq, Kind: "assistant", Payload: payload,
			}); err != nil {
				t.Fatalf("seq=%d: %v", seq, err)
			}
		}
	}
	// 同一场原文连送两遍（第二遍是另一条事件，seq 紧接其后）：两遍都齐 → 无缺口。
	send(-1)
	send(-1)
	if _, err := svc.RunDone(ctx, h.agent1, RunDoneInput{
		RunID: run.ID, Epoch: *epoch, Evidence: *goodEvidence(),
	}); err != nil {
		t.Fatalf("done: %v", err)
	}
	if fs := chunkFindings(t, svc, h, run.ID); len(fs) != 0 {
		t.Fatalf("内容重复不该被误判成同一场的重复块: %+v", fs)
	}

	// 反向对照：新 run 里送两场、最后一场漏掉最后一块，缺口必须仍然报得出来
	// （说明"按连续性切组"不是把核验整个关掉）。
	h2, _, svc2 := controlHarness(t)
	proj2 := h2.project()
	iss2 := h2.issueWith(h2.user, proj2.ID, "none")
	run2, _ := h2.enqueue(h2.user, iss2.ID, "agent-1")
	epoch2 := h2.toWorking(run2.ID)
	seq2 := int64(0)
	sendOne := func(skip int) {
		for i, ch := range chunks {
			if i == skip {
				continue
			}
			payload, perr := ch.Payload()
			if perr != nil {
				t.Fatalf("payload: %v", perr)
			}
			seq2++
			if _, err := svc2.ReportRunEvent(ctx, h2.agent1, RunEventInput{
				RunID: run2.ID, Epoch: *epoch2, Seq: seq2, Kind: "assistant", Payload: payload,
			}); err != nil {
				t.Fatalf("seq=%d: %v", seq2, err)
			}
		}
	}
	sendOne(-1)
	sendOne(len(chunks) - 1)
	if _, err := svc2.RunDone(ctx, h2.agent1, RunDoneInput{
		RunID: run2.ID, Epoch: *epoch2, Evidence: *goodEvidence(),
	}); err != nil {
		t.Fatalf("done: %v", err)
	}
	fs := chunkFindings(t, svc2, h2, run2.ID)
	if len(fs) != 1 || fs[0].Reason != "missing_indexes" || len(fs[0].MissingIndexes) != 1 ||
		fs[0].MissingIndexes[0] != len(chunks)-1 {
		t.Fatalf("漏一块仍要报 missing_indexes，实际 %+v", fs)
	}
}
