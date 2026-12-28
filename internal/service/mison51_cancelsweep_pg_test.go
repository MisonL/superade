package service

// MISON-51 取消 ack 超时扫尾的验收（需真实 PostgreSQL）：
//   - 无 live 租约的 cancelling：超窗按原始意图收口 cancelled，审计与 cancel_acked
//     写明 cancel_escalation=ack_timeout、来源取原始意图、tree_gone=false 且行内落
//     last_error_code=cancel_residual_process（没确认收干净就不写收干净）；
//   - 未超窗不动：窗口内迟到的有效 ack 仍拿真结论（租约过期不失效，fenceEpochOnly）；
//   - 有 live 租约的 cancelling 不被扫尾碰（租约回收也不再碰它——cancelling 收口
//     只归扫尾一套机制，不存在两套兜底重复迁移同一个 run）；
//   - 打断确认复用：取消来自 interrupted 且该轮 ack 已报 tree_gone=true → 直接收口
//     （escalation=interrupt_reuse），不多等一个窗口；配对被新轮打断/无 request_id/
//     tree_gone=false 打破时不复用，回落到窗口路径；
//   - REST 直推的 cancelling（无意图事件）同样有锚点（cancel_requested_at 在迁移处
//     统一落列），超窗照样收口，来源如实记 unknown；
//   - 评审返修：任何入 `interrupted` 的路径都有 request_id 界标——通用 transitions
//     直推挂起会让旧轮 `tree_gone=true` 的 ack 配对断裂，不得复用（用例 4b）；
//     from=orphaned 的取消一律不复用（用例 4c）。

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// sweepHarness 建一套小窗口的服务（ack 窗口 10m、租约 TTL 45s），确定性驱动扫尾。
func sweepHarness(t *testing.T) (*harness, *fakeControlRouter, *Service) {
	t.Helper()
	h := newHarness(t)
	router := &fakeControlRouter{}
	svc, err := New(h.pool, h.appender(), Options{
		LeaseTTL: 45 * time.Second, Now: h.clock.Now, RunControl: router,
		CancelAckWindow: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("service with sweep window: %v", err)
	}
	return h, router, svc
}

// lastAckEvent 读回最新一条 cancel_acked 的 payload。
func lastAckEvent(t *testing.T, h *harness, runID string) stopAckEvent {
	t.Helper()
	ev, err := h.q.LatestRunEventByKind(context.Background(), sqlc.LatestRunEventByKindParams{
		RunID: runID, Kind: RunEventCancelAcked,
	})
	if err != nil {
		t.Fatalf("latest cancel_acked: %v", err)
	}
	var ack stopAckEvent
	if err := json.Unmarshal(ev.Payload, &ack); err != nil {
		t.Fatalf("decode cancel_acked: %v", err)
	}
	return ack
}

// cancelledTransition 找最新一条进 cancelled 的 run.transition 审计 payload。
func cancelledTransition(t *testing.T, h *harness, runID string) (map[string]any, int) {
	t.Helper()
	var last map[string]any
	n := 0
	for _, ev := range h.readEvents(h.ws) {
		if ev.Verb != "run.transition" || ev.RunID == nil || *ev.RunID != runID {
			continue
		}
		var p struct {
			To string `json:"to"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		if p.To != domain.RunCancelled {
			continue
		}
		n++
		var full map[string]any
		_ = json.Unmarshal(ev.Payload, &full)
		last = full
	}
	return last, n
}

// --- 用例 1：无 live 租约 + 超窗 → 按原始意图收口，留痕齐全 ---------------------

func TestSweepLeaselessCancellingAckTimeout(t *testing.T) {
	h, router, svc := sweepHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	if _, err := svc.CancelRun(ctx, h.user, run.ID, "用户点取消"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	// 进 cancelling 即落计时锚点。
	cur, err := svc.GetRun(ctx, h.user, run.ID)
	if err != nil || cur.CancelRequestedAt == nil {
		t.Fatalf("进入 cancelling 应落 cancel_requested_at: err=%v at=%v", err, cur.CancelRequestedAt)
	}
	if len(router.cancels) != 1 {
		t.Fatalf("应下发 1 条 run.cancel: %d", len(router.cancels))
	}
	wantReqID := router.cancels[0].RequestID

	// 租约过期（daemon 一去不返），未超窗：不动，也不进 res。
	h.clock.Advance(2 * time.Minute)
	res, err := svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil {
		t.Fatalf("recover(未超窗): %v", err)
	}
	if len(res.Cancelled) != 0 {
		t.Fatalf("未超窗不该被扫尾收口: %+v", res)
	}
	if got, _ := svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunCancelling {
		t.Fatalf("未超窗应仍在 cancelling: %s", got.State)
	}

	// 超窗：按原始意图收口。
	h.clock.Advance(10 * time.Minute)
	res, err = svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil {
		t.Fatalf("recover(超窗): %v", err)
	}
	if len(res.Cancelled) != 1 || res.Cancelled[0] != run.ID {
		t.Fatalf("超窗应扫尾收口: %+v", res)
	}
	done, err := svc.GetRun(ctx, h.user, run.ID)
	if err != nil || done.State != domain.RunCancelled || done.EndedAt == nil {
		t.Fatalf("应为 cancelled 终态: state=%s err=%v", done.State, err)
	}
	// 没收干净要看得见：残留错误码落行内（F2 口径）。
	if done.LastErrorCode == nil || *done.LastErrorCode != "cancel_residual_process" {
		t.Fatalf("ack_timeout 收口应留 cancel_residual_process，实际 %v", done.LastErrorCode)
	}
	// 终态审计：来源取原始意图、escalation=ack_timeout、tree_gone=false。
	p, n := cancelledTransition(t, h, run.ID)
	if n != 1 {
		t.Fatalf("进 cancelled 的迁移审计应恰好 1 条，实际 %d", n)
	}
	if p["cancel_source"] != "user" || p["cancel_escalation"] != EscalationAckTimeout || p["cancel_tree_gone"] != false {
		t.Fatalf("终态审计口径不符: %v", p)
	}
	// cancel_acked 事件沿用原始 request_id，residual 取下界 1。
	ack := lastAckEvent(t, h, run.ID)
	if ack.RequestID != wantReqID || ack.Source != "user" || ack.Reason != "用户点取消" ||
		ack.Escalation != EscalationAckTimeout || ack.TreeGone || ack.ResidualPIDs != 1 {
		t.Fatalf("cancel_acked 留痕不符: %+v", ack)
	}
	// 收口后不再补投、再扫一次也不重复迁移。
	pending, err := svc.PendingRunControls(ctx, h.agent1, "rt-1")
	if err != nil || len(pending) != 0 {
		t.Fatalf("终态后不应再补投: %+v err=%v", pending, err)
	}
	if res2, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil || len(res2.Cancelled) != 0 {
		t.Fatalf("重复扫尾应无操作: %+v err=%v", res2, err)
	}
	// 永远不回来的 daemon 之后补个真 ack：幂等，不产生第二条终态迁移。
	if again, err := svc.DaemonRunCancelled(ctx, h.agent1, RunCancelledInput{
		RunID: run.ID, Epoch: *epoch, RequestID: wantReqID, Source: "user",
		Escalation: "sigterm", TreeGone: true,
	}); err != nil || again.State != domain.RunCancelled {
		t.Fatalf("扫尾后的迟到 ack 应幂等: state=%s err=%v", again.State, err)
	}
	if _, n := cancelledTransition(t, h, run.ID); n != 1 {
		t.Fatalf("迟到 ack 不该产生第二条终态迁移，实际 %d", n)
	}
	h.verifyChain(h.ws)
}

// --- 用例 2：未超窗时迟到的有效 ack 抢先，扫尾不抢有效确认 ---------------------

func TestSweepYieldsToLateValidAck(t *testing.T) {
	h, router, svc := sweepHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := svc.CancelRun(ctx, h.user, run.ID, "取消"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	// 租约已过期但窗口未超：daemon 慢而真，ack 仍有效（fenceEpochOnly 只比代次）。
	h.clock.Advance(2 * time.Minute)
	if res, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil || len(res.Cancelled) != 0 {
		t.Fatalf("未超窗 recover 应无动作: %+v err=%v", res, err)
	}
	acked, err := svc.DaemonRunCancelled(ctx, h.agent1, RunCancelledInput{
		RunID: run.ID, Epoch: *epoch, RequestID: router.cancels[0].RequestID, Source: "user",
		Reason: "取消", Escalation: "sigkill", TreeGone: false, ResidualPIDs: 3,
	})
	if err != nil || acked.State != domain.RunCancelled {
		t.Fatalf("过期租约的有效 ack 应能收口: state=%s err=%v", acked.State, err)
	}
	// 真结论进审计与事件（不是 ack_timeout）。
	p, n := cancelledTransition(t, h, run.ID)
	if n != 1 || p["cancel_escalation"] != "sigkill" || p["cancel_tree_gone"] != false {
		t.Fatalf("ack 真结论应进审计: n=%d p=%v", n, p)
	}
	if ack := lastAckEvent(t, h, run.ID); ack.Escalation != "sigkill" || ack.ResidualPIDs != 3 {
		t.Fatalf("ack 事件应取回执值: %+v", ack)
	}
	// 再扫一次：已 cancelled，无事发生。
	if res, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil || len(res.Cancelled) != 0 {
		t.Fatalf("已收口的 run 不应再动: %+v err=%v", res, err)
	}
	h.verifyChain(h.ws)
}

// --- 用例 3：live 租约的 cancelling 不被扫尾收口，停续租后才收 ------------------

func TestSweepSkipsLiveLease(t *testing.T) {
	h, _, svc := sweepHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := svc.CancelRun(ctx, h.user, run.ID, "取消"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	// 超窗但续租仍 live（daemon 在收尾、按 WindingDown 续租）：不收口。
	h.clock.Advance(40 * time.Second) // 45s TTL 内续租
	if _, err := svc.RenewLease(ctx, h.agent1, run.ID, RenewLeaseInput{
		Epoch: *epoch, RuntimeID: "rt-1", TTLSeconds: 600,
	}); err != nil {
		t.Fatalf("cancelling 期间续租应被允许: %v", err)
	}
	h.clock.Advance(9*time.Minute + 30*time.Second) // 取消累计 10m10s：已超窗，租约到 t0+10m40s 仍 live
	if res, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil || len(res.Cancelled) != 0 {
		t.Fatalf("live 租约的 cancelling 不该被扫尾: %+v err=%v", res, err)
	}
	if got, _ := svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunCancelling {
		t.Fatalf("应仍在 cancelling: %s", got.State)
	}
	// 停止续租、租约到点：下一轮扫尾按超窗收口（同一 run 只被一套兜底迁移一次）。
	h.clock.Advance(60 * time.Second)
	res, err := svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil {
		t.Fatalf("recover(final): %v", err)
	}
	if len(res.Cancelled) != 1 || res.Cancelled[0] != run.ID {
		t.Fatalf("租约失效后应扫尾收口: %+v", res)
	}
	if got, _ := svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunCancelled {
		t.Fatalf("应为 cancelled: %s", got.State)
	}
	h.verifyChain(h.ws)
}

// --- 用例 4：打断确认复用（同轮配对 + tree_gone=true）不多等一个窗口 ------------

func TestSweepReusesInterruptAck(t *testing.T) {
	h, router, svc := sweepHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := svc.InterruptRun(ctx, h.user, run.ID, "先打断"); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	interruptReqID := router.interrupts[0].RequestID
	if _, err := svc.DaemonRunInterrupted(ctx, h.agent1, RunInterruptedInput{
		RunID: run.ID, Epoch: *epoch, RequestID: interruptReqID, Source: "user",
		Escalation: "sigterm", TreeGone: true,
	}); err != nil {
		t.Fatalf("interrupt ack: %v", err)
	}
	if _, err := svc.CancelRun(ctx, h.user, run.ID, "打断后取消"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	// 租约过期、但远未超窗（窗口 10m，这里只走了 1m）：复用确认直接收口。
	h.clock.Advance(1 * time.Minute)
	res, err := svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if len(res.Cancelled) != 1 || res.Cancelled[0] != run.ID {
		t.Fatalf("确认复用应不等窗口直接收口: %+v err=%v", res, err)
	}
	done, _ := svc.GetRun(ctx, h.user, run.ID)
	if done.State != domain.RunCancelled {
		t.Fatalf("应为 cancelled: %s", done.State)
	}
	if done.LastErrorCode != nil && *done.LastErrorCode != "" {
		t.Fatalf("tree_gone 复用确认不该留残留码: %s", *done.LastErrorCode)
	}
	p, n := cancelledTransition(t, h, run.ID)
	if n != 1 || p["cancel_escalation"] != EscalationInterruptReuse || p["cancel_tree_gone"] != true ||
		p["cancel_source"] != "user" {
		t.Fatalf("复用收口的审计口径不符: n=%d p=%v", n, p)
	}
	// cancel_acked 沿用取消意图自己的 request_id（不是打断轮的）。
	cancelReqID := router.cancels[0].RequestID
	if ack := lastAckEvent(t, h, run.ID); ack.RequestID != cancelReqID ||
		ack.Escalation != EscalationInterruptReuse || !ack.TreeGone || ack.ResidualPIDs != 0 {
		t.Fatalf("复用收口的事件留痕不符: %+v", ack)
	}
	// 控制面轮次只落一条 interrupt_requested（InterruptIntentRecorded 抑制补写）。
	if n := countRunEventKind(t, svc, h, run.ID, RunEventInterruptRequested); n != 1 {
		t.Fatalf("控制面打断应恰好 1 条 interrupt_requested，实际 %d", n)
	}
	h.verifyChain(h.ws)
}

// --- 用例 4b：REST 直推 interrupted 会补 request_id 界标，旧确认不得复用 ---------

// 评审返修 P1（Verifier）：`working → interrupted` 不在 UserOnly 里，通用 transitions
// 端点可以不经控制面直推进挂起态——过去这条路径不写任何 interrupt_requested，
// 最新一轮 request_id 仍是上一轮控制面打断，与它的 tree_gone=true ack 配对成立，
// 扫尾就会拿旧确认把**被重启过**的执行体记成"已收干净"（终态不可逆）。界标补写后
// 配对自然断裂：未超窗不收口，超窗按 ack_timeout 记 tree_gone=false。
func TestSweepManualInterruptBreaksReuse(t *testing.T) {
	h, router, svc := sweepHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := svc.InterruptRun(ctx, h.user, run.ID, "控制面打断"); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if _, err := svc.DaemonRunInterrupted(ctx, h.agent1, RunInterruptedInput{
		RunID: run.ID, Epoch: *epoch, RequestID: router.interrupts[0].RequestID,
		Source: "user", Escalation: "sigterm", TreeGone: true,
	}); err != nil {
		t.Fatalf("interrupt ack: %v", err)
	}
	// 同代次 epoch 续跑（F4：ack 不释放租约，窗口内可走）。
	h.clock.Advance(20 * time.Second)
	if _, err := svc.TransitionRun(ctx, h.agent1, run.ID,
		TransitionInput{To: domain.RunWorking, LeaseEpoch: epoch}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	// 人工经通用 transitions 直推 interrupted：不经控制面、没有 run.interrupt 帧。
	if _, err := svc.TransitionRun(ctx, h.user, run.ID,
		TransitionInput{To: domain.RunInterrupted, Reason: "人工挂起"}); err != nil {
		t.Fatalf("manual to interrupted: %v", err)
	}
	// 界标补写：interrupt_requested 变两条（控制面一轮 + 人工一轮）。
	if n := countRunEventKind(t, svc, h, run.ID, RunEventInterruptRequested); n != 2 {
		t.Fatalf("人工直推应补写 request_id 界标，interrupt_requested 应为 2，实际 %d", n)
	}
	if _, err := svc.CancelRun(ctx, h.user, run.ID, "取消"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	// 未超窗：旧轮 ack 的 tree_gone=true 不许复用（配对已断裂）——直接收口即为谎报。
	h.clock.Advance(1 * time.Minute)
	if res, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil || len(res.Cancelled) != 0 {
		t.Fatalf("界标断裂后未超窗不该收口: %+v err=%v", res, err)
	}
	// 超窗：按 ack_timeout 收口，tree_gone=false 留痕。
	h.clock.Advance(10 * time.Minute)
	res, err := svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil || len(res.Cancelled) != 1 {
		t.Fatalf("超窗应收口: %+v err=%v", res, err)
	}
	if ack := lastAckEvent(t, h, run.ID); ack.Escalation != EscalationAckTimeout || ack.TreeGone {
		t.Fatalf("人工直推后应落 ack_timeout 且 tree_gone=false: %+v", ack)
	}
	done, _ := svc.GetRun(ctx, h.user, run.ID)
	if done.LastErrorCode == nil || *done.LastErrorCode != "cancel_residual_process" {
		t.Fatalf("该路径必须留残留码: %v", done.LastErrorCode)
	}
	h.verifyChain(h.ws)
}

// --- 用例 4c：from=orphaned 的取消（续跑后失联）不复用旧确认 -------------------

// 评审返修 P3-1（Verifier）：`From` 判定原来没有正向区分用例守着——摘掉它整套用例
// 仍全绿。本用例钉住：控制面打断 + tree_gone=true ack 之后续跑、working 失联收成
// orphaned、再取消——orphaned 可能来自带活进程的 working，旧 ack 不许复用，必须等满
// 窗口按 ack_timeout 收口（ADR-020「边界」同步按此口径）。
func TestSweepFromOrphanedAfterResumeNotReused(t *testing.T) {
	h, router, svc := sweepHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := svc.InterruptRun(ctx, h.user, run.ID, "打断"); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if _, err := svc.DaemonRunInterrupted(ctx, h.agent1, RunInterruptedInput{
		RunID: run.ID, Epoch: *epoch, RequestID: router.interrupts[0].RequestID,
		Source: "user", Escalation: "sigterm", TreeGone: true,
	}); err != nil {
		t.Fatalf("interrupt ack: %v", err)
	}
	// 续跑回 working 后失联（不 ack 任何新轮次）。
	h.clock.Advance(20 * time.Second)
	if _, err := svc.TransitionRun(ctx, h.agent1, run.ID,
		TransitionInput{To: domain.RunWorking, LeaseEpoch: epoch}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	h.clock.Advance(60 * time.Second) // 租约过期
	if res, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil || len(res.Orphaned) != 1 {
		t.Fatalf("working 过期应收成 orphaned: %+v err=%v", res, err)
	}
	if got, _ := svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunOrphaned {
		t.Fatalf("用例前提：应已 orphaned，实际 %s", got.State)
	}
	if _, err := svc.CancelRun(ctx, h.user, run.ID, "取消孤儿"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	// 未超窗：from=orphaned 不复用，不许提前收口。
	h.clock.Advance(1 * time.Minute)
	if res, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil || len(res.Cancelled) != 0 {
		t.Fatalf("from=orphaned 不该复用旧确认: %+v err=%v", res, err)
	}
	// 超窗：ack_timeout + tree_gone=false + 残留码。
	h.clock.Advance(10 * time.Minute)
	res, err := svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil || len(res.Cancelled) != 1 {
		t.Fatalf("超窗应收口: %+v err=%v", res, err)
	}
	if ack := lastAckEvent(t, h, run.ID); ack.Escalation != EscalationAckTimeout || ack.TreeGone {
		t.Fatalf("orphaned 取消应落 ack_timeout: %+v", ack)
	}
	done, _ := svc.GetRun(ctx, h.user, run.ID)
	if done.LastErrorCode == nil || *done.LastErrorCode != "cancel_residual_process" {
		t.Fatalf("该路径必须留残留码: %v", done.LastErrorCode)
	}
	h.verifyChain(h.ws)
}

// --- 用例 5：配对被打破 / ack 报假 / 无 request_id 都不许复用 -------------------

func TestSweepInterruptReuseGuards(t *testing.T) {
	cases := []struct {
		name string
		// ack 本轮打断的回调（返回给 DaemonRunInterrupted 的入参）
		ack func(reqID string, epoch int64) *RunInterruptedInput
		// resumeThenInterrupt：确认后又续跑并发起新一轮打断（新 request_id、无 ack）。
		resumeThenInterrupt bool
	}{
		{
			name: "新一轮打断未回执（旧确认过期）",
			ack: func(rid string, e int64) *RunInterruptedInput {
				return &RunInterruptedInput{Epoch: e, RequestID: rid, TreeGone: true, Escalation: "sigterm"}
			},
			resumeThenInterrupt: true,
		},
		{
			name: "ack 报 tree_gone=false",
			ack: func(rid string, e int64) *RunInterruptedInput {
				return &RunInterruptedInput{Epoch: e, RequestID: rid, TreeGone: false, ResidualPIDs: 2, Escalation: "sigkill"}
			},
		},
		{
			name: "旧 daemon 的 ack 不带 request_id",
			ack: func(_ string, e int64) *RunInterruptedInput {
				return &RunInterruptedInput{Epoch: e, RequestID: "", TreeGone: true, Escalation: "sigterm"}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, router, svc := sweepHarness(t)
			ctx := context.Background()
			proj := h.project()
			iss := h.issueWith(h.user, proj.ID, "none")
			run, _ := h.enqueue(h.user, iss.ID, "agent-1")
			epoch := h.toWorking(run.ID)
			if _, err := svc.InterruptRun(ctx, h.user, run.ID, "打断"); err != nil {
				t.Fatalf("interrupt: %v", err)
			}
			in := tc.ack(router.interrupts[0].RequestID, *epoch)
			in.RunID = run.ID
			in.Source = "user"
			if _, err := svc.DaemonRunInterrupted(ctx, h.agent1, *in); err != nil {
				t.Fatalf("interrupt ack: %v", err)
			}
			if tc.resumeThenInterrupt {
				// 持有者带同代次 epoch 续跑（F4：ack 不释放租约，窗口内可走）。
				h.clock.Advance(20 * time.Second)
				if _, err := svc.TransitionRun(ctx, h.agent1, run.ID,
					TransitionInput{To: domain.RunWorking, LeaseEpoch: epoch}); err != nil {
					t.Fatalf("resume interrupted->working: %v", err)
				}
				if _, err := svc.InterruptRun(ctx, h.user, run.ID, "再打断"); err != nil {
					t.Fatalf("interrupt round 2: %v", err)
				}
			}
			if _, err := svc.CancelRun(ctx, h.user, run.ID, "取消"); err != nil {
				t.Fatalf("cancel: %v", err)
			}
			// 租约过期、未超窗：不可复用 → 不许提前收口。
			h.clock.Advance(2 * time.Minute)
			if res, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil || len(res.Cancelled) != 0 {
				t.Fatalf("不可复用时未超窗不该收口: %+v err=%v", res, err)
			}
			// 超窗：按 ack_timeout 收口，tree_gone=false（不把过期/无效的确认当事实）。
			h.clock.Advance(10 * time.Minute)
			res, err := svc.RecoverExpiredLeases(ctx, h.admin)
			if err != nil || len(res.Cancelled) != 1 {
				t.Fatalf("超窗应收口: %+v err=%v", res, err)
			}
			if ack := lastAckEvent(t, h, run.ID); ack.Escalation != EscalationAckTimeout || ack.TreeGone {
				t.Fatalf("应落 ack_timeout 且 tree_gone=false: %+v", ack)
			}
			h.verifyChain(h.ws)
		})
	}
}

// --- 用例 6：REST 直推 cancelling（无意图事件）也有锚点、照样收口 ---------------

func TestSweepRestForcedCancelling(t *testing.T) {
	h, _, svc := sweepHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run.ID)
	// 人工走通用 transitions 推进 cancelling：没有 cancel_requested 事件，但列锚点照落。
	if _, err := svc.TransitionRun(ctx, h.user, run.ID,
		TransitionInput{To: domain.RunCancelling, Reason: "人工推进取消"}); err != nil {
		t.Fatalf("manual to cancelling: %v", err)
	}
	cur, _ := svc.GetRun(ctx, h.user, run.ID)
	if cur.CancelRequestedAt == nil {
		t.Fatal("REST 进 cancelling 也应落 cancel_requested_at 锚点")
	}
	h.clock.Advance(11 * time.Minute)
	res, err := svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil || len(res.Cancelled) != 1 {
		t.Fatalf("无意图事件的 cancelling 也应超窗收口: %+v err=%v", res, err)
	}
	p, _ := cancelledTransition(t, h, run.ID)
	if p["cancel_escalation"] != EscalationAckTimeout || p["cancel_source"] != "unknown" {
		t.Fatalf("无原始意图时来源应如实记 unknown: %v", p)
	}
	h.verifyChain(h.ws)
}

// --- 用例 7：与租约回收同入口并行，各收各的、互不重复 ---------------------------

func TestSweepAlongsideLeaseRecovery(t *testing.T) {
	h, _, svc := sweepHarness(t)
	ctx := context.Background()
	proj := h.project()
	// runX：working 租约过期 → 本轮 pass A 收成 orphaned。
	issX := h.issueWith(h.user, proj.ID, "none")
	runX, _ := h.enqueue(h.user, issX.ID, "agent-1")
	h.toWorking(runX.ID)
	// runY：orphaned 被取消、超窗 → 本轮扫尾收口（MISON-51 的类 1 场景）。
	issY := h.issueWith(h.user, proj.ID, "none")
	runY, _ := h.enqueue(h.user, issY.ID, "agent-1")
	h.toWorking(runY.ID)
	h.clock.Advance(60 * time.Second) // 双双过 45s TTL
	if _, err := svc.RecoverExpiredLeases(ctx, h.admin); err != nil {
		t.Fatalf("recover#1: %v", err)
	}
	if got, _ := svc.GetRun(ctx, h.user, runY.ID); got.State != domain.RunOrphaned {
		t.Fatalf("用例前提：runY 应已 orphaned，实际 %s", got.State)
	}
	if _, err := svc.CancelRun(ctx, h.user, runY.ID, "取消孤儿"); err != nil {
		t.Fatalf("cancel orphaned: %v", err)
	}
	// runX 的租约已随 pass A 释放、orphaned 不在扫尾候选里；runY 取消超窗后由扫尾收口，
	// 一次 recover 两条路径互不干扰。
	h.clock.Advance(10 * time.Minute) // runY 取消至此恰好超窗（假时钟，确定性）
	res, err := svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil {
		t.Fatalf("recover#2: %v", err)
	}
	if len(res.Cancelled) != 1 || res.Cancelled[0] != runY.ID {
		t.Fatalf("runY 应被扫尾收口: %+v", res)
	}
	if got, _ := svc.GetRun(ctx, h.user, runY.ID); got.State != domain.RunCancelled {
		t.Fatalf("runY 应为 cancelled: %s", got.State)
	}
	// 同一个 recover 调用对两个 run 各迁移恰好一次（无租约回收/扫尾双重迁移）。
	if _, n := cancelledTransition(t, h, runY.ID); n != 1 {
		t.Fatalf("runY 的终态迁移应恰好 1 条: %d", n)
	}
	h.verifyChain(h.ws)
}
