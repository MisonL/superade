package service

// MISON-47：run 归属与租约 fencing 在服务层收口（REST 侧接管他人 run 的回归）。
// 归属判定统一走 requireAgentOwnsRun（与 WS 数据面同一函数）：
//   - ClaimRun / RenewLease / transitionRunTx / runStop 对 agent 主体核归属；
//   - fence 按持有者身份核（agent + runtime 回执），epoch 单独泄漏不等于取得写入权；
//   - N8 收口：queued/deferred/blocked 的跨 agent 取消同样 403。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

func mison47HarnessRun(t *testing.T, h *harness, agentID string) sqlc.Run {
	t.Helper()
	iss := h.issueWith(h.user, h.project().ID, "ci")
	run, _ := h.enqueue(h.user, iss.ID, agentID)
	return run
}

// TestMison47ClaimForeignRunForbidden 覆盖复现形状第 2 条的前半段：agent A 直接
// claim 他人 queued run 必须 403，且认领不留任何副作用（状态、runtime 绑定、租约）。
func TestMison47ClaimForeignRunForbidden(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	run := mison47HarnessRun(t, h, "agent-2") // B 名下 queued

	_, err := h.svc.ClaimRun(ctx, h.agent1, run.ID, "rt-1", 0)
	if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("跨 agent claim: %d/%s, want 403/not_your_run", se.Status, se.Code)
	}
	got, err := h.svc.GetRun(ctx, h.user, run.ID)
	if err != nil || got.State != domain.RunQueued || got.RuntimeID != nil {
		t.Fatalf("越权 claim 后 run 必须原样: state=%s runtime=%v err=%v", got.State, got.RuntimeID, err)
	}
	if _, lerr := h.svc.LeaseOf(ctx, run.ID); !errors.Is(lerr, pgx.ErrNoRows) {
		t.Fatalf("越权 claim 不该留下租约行: %v", lerr)
	}
	// 归属门没有把正路一起关掉：B 自己认领照常成功。
	res, err := h.svc.ClaimRun(ctx, h.agent2, run.ID, "rt-1", 0)
	if err != nil || res.Lease.Epoch != 1 {
		t.Fatalf("owner claim: %+v err=%v", res, err)
	}
	h.verifyChain(h.ws)
}

// TestMison47RenewForeignLeaseForbidden 覆盖复现形状第 2 条的后半段：即使 epoch 与
// runtime 都泄漏（模拟视图外泄时代），A 也不能替 B 无限续租——过期回收必须照常触发。
func TestMison47RenewForeignLeaseForbidden(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	run := mison47HarnessRun(t, h, "agent-2")
	claimed, err := h.svc.ClaimRun(ctx, h.agent2, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("owner claim: %v", err)
	}
	epoch := claimed.Lease.Epoch
	before := claimed.Lease.ExpiresAt

	// A 带"正确"的 epoch 与 runtime 回执来续 B 的租约 → 403（归属门在 CAS 之前）。
	_, err = h.svc.RenewLease(ctx, h.agent1, run.ID, RenewLeaseInput{Epoch: epoch, RuntimeID: "rt-1"})
	if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("跨 agent 续租: %d/%s, want 403/not_your_run", se.Status, se.Code)
	}
	// 拒绝不产生写：过期时间纹丝不动。
	l, lerr := h.svc.LeaseOf(ctx, run.ID)
	if lerr != nil || !l.ExpiresAt.Equal(before) || l.Epoch != epoch {
		t.Fatalf("越权续租后租约必须原样: %+v err=%v", l, lerr)
	}
	// A 的续租没有把租约续住：过期回收照常被触发（"无限续住"若成立，坏就坏在这里）。
	h.clock.Advance(60 * time.Second) // TTL 45s
	res, err := h.svc.RecoverExpiredLeases(ctx, h.admin)
	if err != nil || len(res.Requeued) != 1 {
		t.Fatalf("过期回收必须生效: %+v err=%v", res, err)
	}
	// owner 正路不变：B 重认领后显式回执或省略 runtime 都能续租。
	again, err := h.svc.ClaimRun(ctx, h.agent2, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if _, err := h.svc.RenewLease(ctx, h.agent2, run.ID,
		RenewLeaseInput{Epoch: again.Lease.Epoch, RuntimeID: "rt-1"}); err != nil {
		t.Fatalf("owner renew（显式回执）: %v", err)
	}
	if _, err := h.svc.RenewLease(ctx, h.agent2, run.ID,
		RenewLeaseInput{Epoch: again.Lease.Epoch}); err != nil {
		t.Fatalf("owner renew（缺省按持有者）: %v", err)
	}
	h.verifyChain(h.ws)
}

// TestMison47ForeignEvidenceForgeryForbidden 覆盖验收要求的负向用例：
// 第三方 agent 为他人 run 造证据（working→review 带全套证据）必须 403，
// 证据、评审请求时间、状态都不得落库——验收门的输入从此不可被改写。
func TestMison47ForeignEvidenceForgeryForbidden(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true}) // 证据本身可信：坏在归属
	ctx := context.Background()
	run := mison47HarnessRun(t, h, "agent-2")
	claimed, err := h.svc.ClaimRun(ctx, h.agent2, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("owner claim: %v", err)
	}
	epoch := claimed.Lease.Epoch
	for _, to := range []string{domain.RunPreparing, domain.RunWorking} {
		if _, err := h.svc.TransitionRun(ctx, h.agent2, run.ID,
			TransitionInput{To: to, LeaseEpoch: &epoch}); err != nil {
			t.Fatalf("owner %s: %v", to, err)
		}
	}
	eventsBefore := len(h.readEvents(h.ws))

	ev := goodEvidence()
	_, err = h.svc.TransitionRun(ctx, h.agent1, run.ID,
		TransitionInput{To: domain.RunReview, LeaseEpoch: &epoch, Evidence: ev})
	if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("他人提交证据: %d/%s, want 403/not_your_run", se.Status, se.Code)
	}
	// 403 必须赶在证据核验与副作用之前：run 原样、无 blocked 降级、链无新增。
	got, err := h.svc.GetRun(ctx, h.user, run.ID)
	if err != nil || got.State != domain.RunWorking {
		t.Fatalf("伪造证据被拒后 state=%s err=%v", got.State, err)
	}
	if string(got.Evidence) != "{}" || got.EvidenceVerifiedBy != nil ||
		got.EvidenceHeadSha != nil || got.ReviewRequestedAt != nil || derefStr(got.HeadSha) != "" {
		t.Fatalf("伪造证据不得落库: %+v", got)
	}
	if after := len(h.readEvents(h.ws)); after != eventsBefore {
		t.Fatalf("越权迁移不该写审计: %d -> %d", eventsBefore, after)
	}
	// 报 failed 同样是他人代笔不了的：状态迁移一律先核归属。
	if _, err := h.svc.TransitionRun(ctx, h.agent1, run.ID,
		TransitionInput{To: domain.RunFailed, LeaseEpoch: &epoch, Reason: "替别人报失败"}); err == nil {
		t.Fatal("跨 agent 报 failed 应被拒")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("跨 agent 报 failed: %d/%s", se.Status, se.Code)
	}
	// owner 自己走正路进评审不受影响。
	if _, err := h.svc.TransitionRun(ctx, h.agent2, run.ID,
		TransitionInput{To: domain.RunReview, LeaseEpoch: &epoch, Evidence: ev}); err != nil {
		t.Fatalf("owner done: %v", err)
	}
	h.verifyChain(h.ws)
}

// TestMison47FenceHolderIdentity 覆盖 fencing 的 runtime 维度：占用态写入携带与
// 租约持有者不符的 runtime 回执时，即便 epoch 正确也按围栏拒绝（持有者身份核）。
func TestMison47FenceHolderIdentity(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.q.CreateRuntime(ctx, sqlc.CreateRuntimeParams{
		ID: "rt-2", WorkspaceID: h.ws, Name: "rt-2", Status: "online",
	}); err != nil {
		t.Fatalf("seed rt-2: %v", err)
	}
	run := mison47HarnessRun(t, h, "agent-1")
	claimed, err := h.svc.ClaimRun(ctx, h.agent1, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	epoch := claimed.Lease.Epoch
	// 自己的 run + 正确 epoch + 不符的 runtime 声称 → fenced（不是放行后改绑）。
	if _, err := h.svc.TransitionRun(ctx, h.agent1, run.ID, TransitionInput{
		To: domain.RunPreparing, LeaseEpoch: &epoch, RuntimeID: "rt-2",
	}); err == nil {
		t.Fatal("占用态写入的 runtime 声称必须与租约持有者一致")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "fenced" {
		t.Fatalf("runtime 不符应 409/fenced，实际 %d/%s", se.Status, se.Code)
	}
	// 回执一致才放行。
	if _, err := h.svc.TransitionRun(ctx, h.agent1, run.ID, TransitionInput{
		To: domain.RunPreparing, LeaseEpoch: &epoch, RuntimeID: "rt-1",
	}); err != nil {
		t.Fatalf("runtime 回执一致应放行: %v", err)
	}
}

// TestMison47QueuedCancelOwnershipGate 单列 N8 的 deferred/blocked 侧补角：
// 占用门收口后，agent 对他人在途/等待 run 的取消在一切状态都 403。
func TestMison47QueuedCancelOwnershipGate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	run := mison47HarnessRun(t, h, "agent-2") // queued
	if _, err := h.svc.CancelRun(ctx, h.agent1, run.ID, "越权取消 queued"); err == nil {
		t.Fatal("他人 queued run 取消必须被拒")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("queued 越权取消: %d/%s", se.Status, se.Code)
	}
	// B 自己取消自己的 queued run 照常直接落终态（无执行体的口径本身没变）。
	if out, err := h.svc.CancelRun(ctx, h.agent2, run.ID, "自己撤"); err != nil || out.State != domain.RunCancelled {
		t.Fatalf("owner cancel queued: state=%s err=%v", out.State, err)
	}
}

// TestMison47BlockedRunForeignCancelForbidden 补 blocked 侧：B 被证据门挡下进
// blocked 后，A 依旧不能把它打成终态（N8 收口对三个无执行体状态一致生效）。
func TestMison47BlockedRunForeignCancelForbidden(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	run := mison47HarnessRun(t, h, "agent-2")
	claimed, err := h.svc.ClaimRun(ctx, h.agent2, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("owner claim: %v", err)
	}
	epoch := claimed.Lease.Epoch
	for _, to := range []string{domain.RunPreparing, domain.RunWorking} {
		if _, err := h.svc.TransitionRun(ctx, h.agent2, run.ID,
			TransitionInput{To: to, LeaseEpoch: &epoch}); err != nil {
			t.Fatalf("owner %s: %v", to, err)
		}
	}
	// 缺证据进 review → 被拒并落 blocked（SPEC §3 的既有口径）。
	if _, err := h.svc.TransitionRun(ctx, h.agent2, run.ID,
		TransitionInput{To: domain.RunReview, LeaseEpoch: &epoch}); err == nil {
		t.Fatal("缺证据进 review 应被拒")
	}
	if got, _ := h.svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunBlocked {
		t.Fatalf("用例前提：缺证据应落 blocked，实际 %s", got.State)
	}
	if _, err := h.svc.CancelRun(ctx, h.agent1, run.ID, "越权取消 blocked"); err == nil {
		t.Fatal("他人 blocked run 取消必须被拒")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("blocked 越权取消: %d/%s", se.Status, se.Code)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunBlocked {
		t.Fatalf("越权取消不该改状态，实际 %s", got.State)
	}
}
