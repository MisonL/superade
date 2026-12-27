package service

// MISON-41 服务端控制面验收（需真实 PostgreSQL）：
//  - cancel：意图落 cancelling → 投递控制帧（来源/request_id/epoch）→ daemon ack 落
//    cancelled 终态、收租约、写明来源与信号链；重放 ack 不产生二次终态；
//  - 竞态：done 先到则取消 409；取消先到则迟到的 run.done 被吸收；
//  - interrupt：落 interrupted（非终态）→ ack 释放租约、留痕；之后可取消收口；
//  - 掉线补投：PendingRunControls 按意图事件还原同一 request_id / source / epoch；
//  - 超限事件：分块头校验（合法收、非法拒），超限直发拒收；
//  - 进程树残留：ack TreeGone=false 时终态落 cancelled 且 last_error_code 留痕。

import (
	"context"
	"encoding/json"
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
	lease, _ := h.q.GetLease(ctx, run.ID)
	if lease.ExpiresAt.After(h.clock.Now()) {
		t.Fatalf("打断回执后应释放租约（无执行体）: expires=%s", lease.ExpiresAt)
	}
	// 再次 ack 幂等，不重复写审计。
	if _, err := svc.DaemonRunInterrupted(ctx, h.agent1, RunInterruptedInput{
		RunID: run.ID, Epoch: *epoch, Source: "user", Escalation: "sigint", TreeGone: true,
	}); err != nil {
		t.Fatalf("重复 ack 应幂等: %v", err)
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
	bad := protocol.ChunkEvent{Chunked: true, Chunk: protocol.ChunkMeta{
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
