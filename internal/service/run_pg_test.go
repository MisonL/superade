package service

import (
	"context"
	"testing"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// ciVerifier 是测试替身：模拟 MISON-11 接入 VCS 后"该 SHA 的流水线是绿的"这一结论。
// 生产默认用的是 DefaultVerifier（不放行自证证据）。
type ciVerifier struct{ accept bool }

func (v ciVerifier) Verify(_ context.Context, _ *sqlc.Queries, _ sqlc.Run, _ authz.Subject, ev EvidenceInput) (Verdict, error) {
	if !ev.complete() {
		return Verdict{ReasonCode: "incomplete_evidence"}, nil
	}
	if !v.accept {
		return Verdict{ReasonCode: "ci_red", Detail: "流水线未通过"}, nil
	}
	return Verdict{Accepted: true, VerifiedBy: domain.VerifiedByCI}, nil
}

// TestRunHappyPathWithCI 覆盖正路：入队→认领→准备→运行→带证据进评审→人批准→合并，
// 并逐步校验审计链。
func TestRunHappyPathWithCI(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	iss := h.issue(h.user, h.project().ID) // ci_mode=ci

	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	if run.State != domain.RunQueued {
		t.Fatalf("state = %s", run.State)
	}
	epoch := h.toWorking(run.ID)

	got, err := h.done(h.agent1, run.ID, epoch, goodEvidence())
	if err != nil {
		t.Fatalf("done: %v", err)
	}
	if got.State != domain.RunReview {
		t.Fatalf("state = %s, want review", got.State)
	}
	if derefStr(got.EvidenceVerifiedBy) != domain.VerifiedByCI {
		t.Fatalf("verified_by = %s", derefStr(got.EvidenceVerifiedBy))
	}
	if got.ReviewRequestedAt == nil {
		t.Fatal("进 review 应记录 review_requested_at")
	}

	// 事件脊柱：每次写都留痕，且链可校验。
	evs := h.events(h.ws)
	want := []string{
		// MISON-14：建项目时创建者自动进 project_member（owner），同事务留痕。
		"workspace.create", "project.create", "project_member.add", "issue.create",
		"run.enqueue", "run.claim", "unit.create", "run.transition", "run.transition", "run.transition",
	}
	if len(evs) < len(want) {
		t.Fatalf("events too few: %v", verbs(evs))
	}
	for i, w := range want {
		if evs[i].Verb != w {
			t.Fatalf("event[%d] = %s, want %s (all: %v)", i, evs[i].Verb, w, verbs(evs))
		}
	}
	for i, e := range evs {
		if e.Seq != int64(i+1) {
			t.Fatalf("seq gap at %d: %d", i, e.Seq)
		}
	}

	// 只有 user 能批准合并。
	merged, err := h.svc.ReviewRun(context.Background(), h.user, run.ID, ReviewInput{Decision: "approve"})
	if err != nil {
		t.Fatalf("review approve: %v", err)
	}
	if merged.State != domain.RunMerged {
		t.Fatalf("state = %s", merged.State)
	}
	if merged.EndedAt == nil {
		t.Fatal("merged 应记 ended_at")
	}
	dims, err := h.svc.ListReviewDecisions(context.Background(), h.user, run.ID)
	if err != nil || len(dims) != 1 || dims[0].Decision != "approve" {
		t.Fatalf("review decisions = %+v err=%v", dims, err)
	}
	h.events(h.ws) // 再校验一次链
}

// TestIllegalTransitionsRejected 覆盖"非法迁移/跳步 409"。
func TestIllegalTransitionsRejected(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")

	bad := []string{
		domain.RunReview, domain.RunWorking, domain.RunMerged, domain.RunPreparing,
		domain.RunBlocked, domain.RunInterrupted, domain.RunOrphaned, domain.RunFailed,
	}
	for _, to := range bad {
		_, err := h.svc.TransitionRun(context.Background(), h.user, run.ID, TransitionInput{To: to})
		se := mustSvcErr(t, err)
		if se.Status != 409 || se.Code != "illegal_transition" {
			t.Errorf("queued -> %s: got %d/%s, want 409/illegal_transition", to, se.Status, se.Code)
		}
	}
	// 未知状态是 400（参数问题），不是 409。
	if se := mustSvcErr(t, h.mustToErr(run, "whatever")); se.Status != 400 {
		t.Errorf("unknown state status = %d", se.Status)
	}
	// 非法迁移不能改库。
	got, err := h.svc.GetRun(context.Background(), h.user, run.ID)
	if err != nil || got.State != domain.RunQueued {
		t.Fatalf("run changed by rejected transition: %+v err=%v", got, err)
	}
}

func (h *harness) mustToErr(run sqlc.Run, to string) error {
	h.t.Helper()
	_, err := h.svc.TransitionRun(context.Background(), h.user, run.ID, TransitionInput{To: to})
	return err
}

// TestOccupiedStepSkipRejected 覆盖占用态里的跳步：claimed 不能直接进 review。
func TestOccupiedStepSkipRejected(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.claim(run.ID)

	_, err := h.done(h.agent1, run.ID, epoch, goodEvidence())
	se := mustSvcErr(t, err)
	if se.Status != 409 || se.Code != "illegal_transition" {
		t.Fatalf("claimed -> review: got %d/%s", se.Status, se.Code)
	}
	// 跳过 preparing 直接 working 也应被拒。
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunWorking, LeaseEpoch: epoch}); err == nil {
		t.Fatal("claimed -> working should be rejected")
	}
}

// TestDoneWithoutEvidenceGoesBlocked 覆盖"缺证据不得进评审"：409 + run 落 blocked。
func TestDoneWithoutEvidenceGoesBlocked(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	_, err := h.done(h.agent1, run.ID, epoch, nil)
	se := mustSvcErr(t, err)
	if se.Status != 409 || se.Code != "missing_evidence" {
		t.Fatalf("got %d/%s", se.Status, se.Code)
	}
	if se.Details["state"] != domain.RunBlocked {
		t.Fatalf("details = %v", se.Details)
	}
	got, _ := h.svc.GetRun(context.Background(), h.user, run.ID)
	if got.State != domain.RunBlocked {
		t.Fatalf("state = %s, want blocked", got.State)
	}
	// 答复后可续跑：blocked -> queued -> ... -> working
	if _, err := h.svc.TransitionRun(context.Background(), h.user, run.ID, TransitionInput{To: domain.RunQueued}); err != nil {
		t.Fatalf("blocked -> queued: %v", err)
	}
	h.events(h.ws)
}

// TestEvidenceCannotSelfAttest 覆盖"证据不可自证"：ci_mode=ci 时自称 ci/daemon 都不放行。
func TestEvidenceCannotSelfAttest(t *testing.T) {
	h := newHarness(t) // 生产默认 verifier
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	for _, claim := range []string{domain.VerifiedByCI, domain.VerifiedByDaemon, ""} {
		ev := goodEvidence()
		ev.ClaimedVerifiedBy = claim
		_, err := h.done(h.agent1, run.ID, epoch, ev)
		se := mustSvcErr(t, err)
		if se.Code != "evidence_unverified" {
			t.Fatalf("claim=%q got %d/%s", claim, se.Status, se.Code)
		}
		// 被拒的 done 不是空转：run 落到 blocked，等人来答复（SPEC §3）
		if r, _ := h.svc.GetRun(context.Background(), h.user, run.ID); r.State != domain.RunBlocked {
			t.Fatalf("claim=%q state=%s, want blocked", claim, r.State)
		}
		epoch = h.resumeWorking(run.ID)
	}
	// 字段不全同样被拒
	bad := goodEvidence()
	bad.LogHash = ""
	if _, err := h.done(h.agent1, run.ID, epoch, bad); err == nil {
		t.Fatal("incomplete evidence must be rejected")
	}
	h.events(h.ws)
}

// TestCiModeNoneDegradation 覆盖无流水线仓库的降级：隔离测试通过可进评审，但合并仍需人。
func TestCiModeNoneDegradation(t *testing.T) {
	h := newHarness(t)
	iss := h.issueWith(h.user, h.project().ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	if run.CiMode != "none" {
		t.Fatalf("run should inherit issue ci_mode, got %s", run.CiMode)
	}
	epoch := h.toWorking(run.ID)

	ev := goodEvidence()
	ev.TestExit = 1
	if _, err := h.done(h.agent1, run.ID, epoch, ev); err == nil {
		t.Fatal("隔离测试失败不得进评审")
	}
	epoch = h.resumeWorking(run.ID)
	ev.TestExit = 0
	got, err := h.done(h.agent1, run.ID, epoch, ev)
	if err != nil {
		t.Fatalf("none-mode done: %v", err)
	}
	if got.State != domain.RunReview || derefStr(got.EvidenceVerifiedBy) != domain.VerifiedByDaemon {
		t.Fatalf("state=%s verified_by=%s", got.State, derefStr(got.EvidenceVerifiedBy))
	}
	// 降级不等于自证合并：agent 仍不能批准。
	if _, err := h.svc.ReviewRun(context.Background(), h.agent1, run.ID, ReviewInput{Decision: "approve"}); err == nil {
		t.Fatal("agent must not approve review")
	}
}

// TestReviewDoneMergeRequiresUser 覆盖 done/merge 仅 user 的负向用例。
func TestReviewDoneMergeRequiresUser(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := h.done(h.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done: %v", err)
	}

	// agent 批准合并 → 403（授权门先拦）
	se := mustSvcErr(t, runErr(h.svc.ReviewRun(context.Background(), h.agent1, run.ID, ReviewInput{Decision: "approve"})))
	if se.Status != 403 || se.Code != "permission_denied" {
		t.Fatalf("agent approve: %d/%s", se.Status, se.Code)
	}
	// 即便授权门放宽，状态机守卫也拒绝非人类推进 review 之后的迁移
	loose := h.service(ciVerifier{accept: true})
	loose.gate = allowAllGate{}
	if se := mustSvcErr(t, runErr(loose.ReviewRun(context.Background(), h.agent1, run.ID,
		ReviewInput{Decision: "approve"}))); se.Status != 403 || se.Code != "actor_not_allowed" {
		t.Fatalf("guard-level agent approve: %d/%s", se.Status, se.Code)
	}
	// 直接走通用迁移端点想跳过评审门合并，同样被守卫拒
	if se := mustSvcErr(t, runErr(loose.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunMerged, LeaseEpoch: epoch}))); se.Status != 403 {
		t.Fatalf("agent merged via transitions: %d/%s", se.Status, se.Code)
	}
	// system 也算非人类 → 403
	sys := authz.Subject{ActorType: string(domain.ActorSys), ActorID: "svc", WorkspaceID: h.ws}
	if se := mustSvcErr(t, runErr(h.svc.ReviewRun(context.Background(), sys, run.ID, ReviewInput{Decision: "approve"}))); se.Status != 403 {
		t.Fatalf("system approve: %d", se.Status)
	}
	// 打回必须带原因，且也只能由人做
	if se := mustSvcErr(t, runErr(h.svc.ReviewRun(context.Background(), h.user, run.ID, ReviewInput{Decision: "reject"}))); se.Status != 400 {
		t.Fatalf("reject without reason: %d", se.Status)
	}
	// expected_head_sha 不一致 → 409，防"看的不是最终 head"
	if se := mustSvcErr(t, runErr(h.svc.ReviewRun(context.Background(), h.user, run.ID,
		ReviewInput{Decision: "approve", ExpectedHeadSHA: "sha-other"}))); se.Status != 409 || se.Code != "head_sha_mismatch" {
		t.Fatalf("head mismatch: %d/%s", se.Status, se.Code)
	}
	// 人打回 → 回 queued，attempt+1
	back, err := h.svc.ReviewRun(context.Background(), h.user, run.ID, ReviewInput{Decision: "reject", Reason: "金额对不平"})
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if back.State != domain.RunQueued || back.Attempt != 1 {
		t.Fatalf("after reject state=%s attempt=%d", back.State, back.Attempt)
	}
	h.events(h.ws)
}

// TestIssueDoneByAgentForbidden 覆盖"置为已完成"仅限人类。
func TestIssueDoneByAgentForbidden(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	if _, err := h.svc.SetIssueStatus(context.Background(), h.agent1, iss.ID, "done", "自认为完成"); err == nil {
		t.Fatal("agent must not mark issue done")
	} else if se := mustSvcErr(t, err); se.Status != 403 {
		t.Fatalf("status = %d", se.Status)
	}
	if _, err := h.svc.SetIssueStatus(context.Background(), h.user, iss.ID, "done", "验收通过"); err != nil {
		t.Fatalf("user done: %v", err)
	}
	// 未知状态 key 直接 400
	if se := mustSvcErr(t, runErr(h.svc.SetIssueStatus(context.Background(), h.user, iss.ID, "shipped", ""))); se.Status != 400 {
		t.Fatalf("unknown status: %d", se.Status)
	}
}

func runErr[T any](v T, err error) error { return err }

// TestLeaseEpochFencing 覆盖双 daemon 并发：旧 epoch 的写入必须被拒。
func TestLeaseEpochFencing(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.claim(run.ID)
	if *epoch != 1 {
		t.Fatalf("first epoch = %d", *epoch)
	}
	// 重复认领：租约未过期 → 409
	if _, err := h.svc.ClaimRun(context.Background(), h.agent2, run.ID, "rt-1", 0); err == nil {
		t.Fatal("second claim must be rejected")
	}
	// 占用态写必须带 epoch
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunPreparing}); err == nil {
		t.Fatal("missing lease_epoch must be rejected")
	}
	// 旧 epoch 被 fencing 拒
	stale := int64(99)
	_, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunPreparing, LeaseEpoch: &stale})
	if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "fenced" {
		t.Fatalf("stale epoch: %d/%s", se.Status, se.Code)
	}
	// 续租：错代次失败，对代次成功
	if _, err := h.svc.RenewLease(context.Background(), h.agent1, run.ID, RenewLeaseInput{Epoch: 42}); err == nil {
		t.Fatal("renew with stale epoch must fail")
	}
	lease, err := h.svc.RenewLease(context.Background(), h.agent1, run.ID, RenewLeaseInput{Epoch: *epoch, RuntimeID: "rt-1"})
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if !lease.ExpiresAt.After(h.clock.Now()) {
		t.Fatal("renewed lease should be in the future")
	}
	// 正代次写入放行
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunPreparing, LeaseEpoch: epoch}); err != nil {
		t.Fatalf("valid epoch transition: %v", err)
	}
}

// TestLeaseExpiryRecovery 覆盖租约过期回收与 cancel 优先。
func TestLeaseExpiryRecovery(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.claim(run.ID)
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunPreparing, LeaseEpoch: epoch}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunWorking, LeaseEpoch: epoch}); err != nil {
		t.Fatal(err)
	}
	// 另一个 run 停在 claimed，用于验证 claimed->queued
	run2, _ := h.enqueue(h.user, iss.ID, "agent-2")
	if _, err := h.svc.ClaimRun(context.Background(), h.agent2, run2.ID, "rt-1", 0); err != nil {
		t.Fatal(err)
	}

	h.clock.Advance(60 * time.Second) // 超过 45s TTL
	res, err := h.svc.RecoverExpiredLeases(context.Background(), h.admin)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if len(res.Orphaned) != 1 || len(res.Requeued) != 1 {
		t.Fatalf("recover = %+v", res)
	}
	if r, _ := h.svc.GetRun(context.Background(), h.user, run.ID); r.State != domain.RunOrphaned {
		t.Fatalf("working run = %s, want orphaned", r.State)
	}
	if r, _ := h.svc.GetRun(context.Background(), h.user, run2.ID); r.State != domain.RunQueued {
		t.Fatalf("claimed run = %s, want queued", r.State)
	}
	// 回收后租约已释放：orphaned 要先回到 queued 才能被重新认领（SPEC §3 没有 orphaned→claimed 的边）
	if _, err := h.svc.TransitionRun(context.Background(), h.user, run.ID,
		TransitionInput{To: domain.RunQueued, Reason: "retry_after_orphan"}); err != nil {
		t.Fatalf("orphaned -> queued: %v", err)
	}
	again, err := h.svc.ClaimRun(context.Background(), h.agent1, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("re-claim after orphan: %v", err)
	}
	if again.Lease.Epoch <= *epoch {
		t.Fatalf("epoch must be monotonic: got %d after %d", again.Lease.Epoch, *epoch)
	}
	// 过期后旧 daemon 的写入仍被拒
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunPreparing, LeaseEpoch: epoch}); err == nil {
		t.Fatal("stale epoch must stay fenced")
	}
	h.events(h.ws)
}

// TestCancelIsIdempotent 覆盖 cancel 幂等与占用态走 cancelling。
func TestCancelIsIdempotent(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	q1, _ := h.enqueue(h.user, iss.ID, "agent-1")

	first, err := h.svc.CancelRun(context.Background(), h.user, q1.ID, "指派变更")
	if err != nil {
		t.Fatalf("cancel queued: %v", err)
	}
	if first.State != domain.RunCancelled {
		t.Fatalf("state = %s", first.State)
	}
	before := len(h.readEvents(h.ws))
	again, err := h.svc.CancelRun(context.Background(), h.user, q1.ID, "再点一次")
	if err != nil {
		t.Fatalf("cancel again: %v", err)
	}
	if again.State != domain.RunCancelled {
		t.Fatalf("state = %s", again.State)
	}
	if after := len(h.readEvents(h.ws)); after != before {
		t.Fatalf("幂等 cancel 不应新增审计事件: %d -> %d", before, after)
	}

	w, _ := h.enqueue(h.user, iss.ID, "agent-2")
	// MISON-47：占用态必须由归属 agent 推进——原来借 agent-1 的 toWorking 认领
	// agent-2 的 run，正是本单收口掉的越权面，这里改回 owner 驱动。
	claimedW, err := h.svc.ClaimRun(context.Background(), h.agent2, w.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("claim as owner: %v", err)
	}
	epochVal := claimedW.Lease.Epoch
	epoch := &epochVal
	for _, to := range []string{domain.RunPreparing, domain.RunWorking} {
		if _, err := h.svc.TransitionRun(context.Background(), h.agent2, w.ID,
			TransitionInput{To: to, LeaseEpoch: epoch}); err != nil {
			t.Fatalf("owner -> %s: %v", to, err)
		}
	}
	c, err := h.svc.CancelRun(context.Background(), h.user, w.ID, "取消")
	if err != nil {
		t.Fatalf("cancel working: %v", err)
	}
	if c.State != domain.RunCancelling {
		t.Fatalf("占用态取消应进 cancelling, got %s", c.State)
	}
	// daemon ack 后落终态（同 epoch 仍有效，因为 cancelling 还没释放租约）
	done, err := h.svc.TransitionRun(context.Background(), h.agent2, w.ID,
		TransitionInput{To: domain.RunCancelled, LeaseEpoch: epoch})
	if err != nil {
		t.Fatalf("cancelling -> cancelled: %v", err)
	}
	if done.State != domain.RunCancelled || done.EndedAt == nil {
		t.Fatalf("state=%s ended=%v", done.State, done.EndedAt)
	}
}

// TestEnqueueIdempotentAndSerial 覆盖入队幂等与"同 agent 同 issue 串行"。
func TestEnqueueIdempotentAndSerial(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	first, err := h.svc.EnqueueRun(context.Background(), h.user, EnqueueInput{
		IssueID: iss.ID, AgentID: "agent-1", IdempotencyKey: "key-1",
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	before := len(h.readEvents(h.ws))
	second, err := h.svc.EnqueueRun(context.Background(), h.user, EnqueueInput{
		IssueID: iss.ID, AgentID: "agent-1", IdempotencyKey: "key-1",
	})
	if err != nil {
		t.Fatalf("replay enqueue: %v", err)
	}
	if !second.Replayed || second.Run.ID != first.Run.ID {
		t.Fatalf("replay mismatch: %+v", second)
	}
	if after := len(h.readEvents(h.ws)); after != before {
		t.Fatalf("重放入队不该写审计: %d -> %d", before, after)
	}
	// 换个键但同 agent+issue 且前一个未终态 → 串行冲突
	if se := mustSvcErr(t, runErr(h.svc.EnqueueRun(context.Background(), h.user, EnqueueInput{
		IssueID: iss.ID, AgentID: "agent-1", IdempotencyKey: "key-2",
	}))); se.Status != 409 || se.Code != "agent_issue_busy" {
		t.Fatalf("serial invariant: %d/%s", se.Status, se.Code)
	}
	// 允许去重时落到 coalesced（SPEC §3 的 Queued→Coalesced）
	co, err := h.svc.EnqueueRun(context.Background(), h.user, EnqueueInput{
		IssueID: iss.ID, AgentID: "agent-1", IdempotencyKey: "key-3", AllowCoalesce: true,
	})
	if err != nil {
		t.Fatalf("coalesce enqueue: %v", err)
	}
	if co.Run.State != domain.RunCoalesced {
		t.Fatalf("state = %s, want coalesced", co.Run.State)
	}
	if !domain.Terminal(domain.RunCoalesced) {
		t.Fatal("coalesced 应为终态")
	}
	// 不同 agent 可以并行
	if _, err := h.svc.EnqueueRun(context.Background(), h.user, EnqueueInput{
		IssueID: iss.ID, AgentID: "agent-2", IdempotencyKey: "key-4",
	}); err != nil {
		t.Fatalf("other agent: %v", err)
	}
	h.events(h.ws)
}

// TestRetryNotRetryableAndAttemptLimit 覆盖 failed 的两条守卫：
// 未标 retryable 不得重派；attempt 到上限即终态化，不再无限重跑。
func TestRetryNotRetryableAndAttemptLimit(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID,
		TransitionInput{To: domain.RunFailed, LeaseEpoch: epoch, Reason: "timeout"}); err != nil {
		t.Fatalf("fail: %v", err)
	}
	// 不带 retryable 不得重派
	if se := mustSvcErr(t, runErr(h.svc.TransitionRun(context.Background(), h.user, run.ID,
		TransitionInput{To: domain.RunQueued}))); se.Code != "not_retryable" {
		t.Fatalf("code = %s", se.Code)
	}
	// 带 retryable 且未超上限：回 queued，attempt+1
	got, err := h.svc.TransitionRun(context.Background(), h.user, run.ID,
		TransitionInput{To: domain.RunQueued, Retryable: true})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got.Attempt != 1 || got.State != domain.RunQueued {
		t.Fatalf("after retry state=%s attempt=%d", got.State, got.Attempt)
	}
	// 把剩余次数用掉后（max_attempts=3）超限即拒：直接构造 failed 终态且 attempt 打满
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE run SET state = 'failed', attempt = max_attempts WHERE workspace_id = $1 AND id = $2`,
		h.ws, run.ID); err != nil {
		t.Fatal(err)
	}
	if se := mustSvcErr(t, runErr(h.svc.TransitionRun(context.Background(), h.user, run.ID,
		TransitionInput{To: domain.RunQueued, Retryable: true}))); se.Code != "attempts_exhausted" {
		t.Fatalf("exhaustion: %s", se.Code)
	}
	h.events(h.ws)
}

// TestRejectConsumesAttempt 覆盖打回返工也受 max_attempts 约束。
func TestRejectConsumesAttempt(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	// attempt 打满（不改动状态/租约），此时带证据进 review 仍应放行
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE run SET attempt = 1, max_attempts = 1 WHERE workspace_id = $1 AND id = $2`,
		h.ws, run.ID); err != nil {
		t.Fatal(err)
	}
	rev, err := h.svc.TransitionRun(context.Background(), h.agent1, run.ID, TransitionInput{
		To: domain.RunReview, Evidence: goodEvidence(), LeaseEpoch: epoch,
	})
	if err != nil {
		t.Fatalf("to review: %v", err)
	}
	if rev.State != domain.RunReview {
		t.Fatalf("state = %s", rev.State)
	}
	if se := mustSvcErr(t, runErr(h.svc.ReviewRun(context.Background(), h.user, run.ID,
		ReviewInput{Decision: "reject", Reason: "还是不对"}))); se.Code != "attempts_exhausted" {
		t.Fatalf("reject at limit: %s", se.Code)
	}
}
