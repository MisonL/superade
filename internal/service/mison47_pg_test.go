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

	"github.com/superade/superade/internal/authz"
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

// TestMison47ForeignPRRegistrationForbidden 覆盖评审返修 F1：PR 登记（run 的
// 外部记录入口：pr_ref + issue_context 产出工件 + 门分级快照）同样收进归属门。
// 第三方 agent 为他人 run 登记 PR → 403，且台账一行都不落。
func TestMison47ForeignPRRegistrationForbidden(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	r1 := h.seedRepo("repo-m47")
	iss := h.issueWith(h.user, h.project().ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-2")
	if _, err := h.svc.ClaimRun(ctx, h.agent2, run.ID, "rt-1", 0); err != nil {
		t.Fatalf("owner claim: %v", err)
	}
	var ctxBefore, prBefore int
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM issue_context WHERE issue_id=$1`, iss.ID).Scan(&ctxBefore); err != nil {
		t.Fatalf("count context: %v", err)
	}
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM pr_ref`).Scan(&prBefore); err != nil {
		t.Fatalf("count pr_ref: %v", err)
	}
	num := int64(7)
	_, _, err := h.svc.RegisterPR(ctx, h.agent1, run.ID, PRInput{
		URL: "https://gitlab.example.com/grp/repo-m47/-/merge_requests/7", HeadSHA: "sha-forged",
		Number: &num, RepoID: r1.ID, Title: "越权登记",
	})
	if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
		t.Fatalf("跨 agent RegisterPR: %d/%s, want 403/not_your_run", se.Status, se.Code)
	}
	var prAfter, ctxAfter int
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM pr_ref`).Scan(&prAfter); err != nil || prAfter != prBefore {
		t.Fatalf("越权登记不该落 pr_ref: %d->%d err=%v", prBefore, prAfter, err)
	}
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM issue_context WHERE issue_id=$1`, iss.ID).Scan(&ctxAfter); err != nil || ctxAfter != ctxBefore {
		t.Fatalf("越权登记不该动 issue_context: %d->%d err=%v", ctxBefore, ctxAfter, err)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunClaimed {
		t.Fatalf("越权登记不该改 run: %s", got.State)
	}
	// owner 正路：B 登记自己 run 的 PR 照常成功（门没有把登记本身关死）。
	if _, _, err := h.svc.RegisterPR(ctx, h.agent2, run.ID, PRInput{
		URL: "https://gitlab.example.com/grp/repo-m47/-/merge_requests/8", HeadSHA: "sha-real",
		RepoID: r1.ID, Title: "自己的 PR",
	}); err != nil {
		t.Fatalf("owner RegisterPR: %v", err)
	}
	h.verifyChain(h.ws)
}

// TestMison47ForeignNonOccupiedTransitionForbidden 钉住 transitionRunTx 归属门独有
// 的面（评审返修 F2）：非占用态没有租约可围栏（fence 只在 NeedsLease(from) 跑），
// queued 被他人推成 deferred/cancelled 只能靠这道门挡。删门则本用例必红。
func TestMison47ForeignNonOccupiedTransitionForbidden(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	run := mison47HarnessRun(t, h, "agent-2") // queued，无租约
	for _, to := range []string{domain.RunDeferred, domain.RunCancelled} {
		if _, err := h.svc.TransitionRun(ctx, h.agent1, run.ID,
			TransitionInput{To: to, Reason: "越权迁移"}); err == nil {
			t.Fatalf("跨 agent 迁移 queued -> %s 应被拒", to)
		} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_your_run" {
			t.Fatalf("跨 agent 非占用态迁移 %s: %d/%s, want 403/not_your_run", to, se.Status, se.Code)
		}
		if got, _ := h.svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunQueued {
			t.Fatalf("越权迁移后状态必须仍是 queued，实际 %s", got.State)
		}
	}
	// 边本身对 agent 开放：owner 自己推 deferred 必须成功——证明上面的 403 来自归属门，
	// 不是状态机/actor 规则抢先。
	if _, err := h.svc.TransitionRun(ctx, h.agent2, run.ID,
		TransitionInput{To: domain.RunDeferred, Reason: "无空闲 runtime"}); err != nil {
		t.Fatalf("owner queued -> deferred: %v", err)
	}
}

// mison47DriveToBlocked 把 B 名下的 run 沿正路推到 blocked（缺证据被拒落 blocked），
// 返回租约代次；给非占用态但有租约行的用例做铺垫。
func mison47DriveToBlocked(t *testing.T, h *harness, agent authz.Subject, runID string) int64 {
	t.Helper()
	ctx := context.Background()
	claimed, err := h.svc.ClaimRun(ctx, agent, runID, "rt-1", 0)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	epoch := claimed.Lease.Epoch
	for _, to := range []string{domain.RunPreparing, domain.RunWorking} {
		if _, err := h.svc.TransitionRun(ctx, agent, runID,
			TransitionInput{To: to, LeaseEpoch: &epoch}); err != nil {
			t.Fatalf("owner -> %s: %v", to, err)
		}
	}
	if _, err := h.svc.TransitionRun(ctx, agent, runID,
		TransitionInput{To: domain.RunReview, LeaseEpoch: &epoch}); err == nil {
		t.Fatal("缺证据进 review 应被拒")
	}
	if got, _ := h.svc.GetRun(ctx, h.user, runID); got.State != domain.RunBlocked {
		t.Fatalf("铺垫失败：应落 blocked，实际 %s", got.State)
	}
	return epoch
}

// TestMison47RuntimeEchoLeaseRowSource 钉住 runtime 回执判定的比对口径与 fence
// 同源（评审返修 F3）：有租约行时按租约上记的持有者比，不按 run 行——历史上
// user 改绑造成两行漂移的 run，agent 拿 run 行的新值来迁移同样要被判 403。
func TestMison47RuntimeEchoLeaseRowSource(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.q.CreateRuntime(ctx, sqlc.CreateRuntimeParams{
		ID: "rt-drift", WorkspaceID: h.ws, Name: "rt-drift", Status: "online",
	}); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	run := mison47HarnessRun(t, h, "agent-2")
	mison47DriveToBlocked(t, h, h.agent2, run.ID)
	// 模拟两行漂移：只改 run 行（旧口径下 agent 拿这个值回执会被放行/拒错对象）。
	if _, err := h.pool.Exec(ctx, `UPDATE run SET runtime_id='rt-drift' WHERE id=$1`, run.ID); err != nil {
		t.Fatalf("force drift: %v", err)
	}
	_, err := h.svc.TransitionRun(ctx, h.agent2, run.ID, TransitionInput{
		To: domain.RunQueued, Reason: "答复后续跑", RuntimeID: "rt-drift",
	})
	if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "runtime_mismatch" {
		t.Fatalf("run 行漂移后按 run 行回执应 403 runtime_mismatch，实际 %d/%s", se.Status, se.Code)
	}
	// 按租约行值回执则放行（blocked -> queued 对执行 agent 开放）。
	if _, err := h.svc.TransitionRun(ctx, h.agent2, run.ID, TransitionInput{
		To: domain.RunQueued, Reason: "答复后续跑", RuntimeID: "rt-1",
	}); err != nil {
		t.Fatalf("按租约行回执应放行: %v", err)
	}
}

// TestMison47UserRebindSyncsLeaseRow 钉住 user/system 改绑时租约行同步刷新
// （评审返修 F3 的另一半）：否则 daemon 按原 runtime 上报会被 fence 误杀到 TTL 过期。
func TestMison47UserRebindSyncsLeaseRow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.q.CreateRuntime(ctx, sqlc.CreateRuntimeParams{
		ID: "rt-2", WorkspaceID: h.ws, Name: "rt-2", Status: "online",
	}); err != nil {
		t.Fatalf("seed rt-2: %v", err)
	}
	run := mison47HarnessRun(t, h, "agent-2")
	mison47DriveToBlocked(t, h, h.agent2, run.ID)
	// user 带新 runtime 迁移：允许（运维语义），且两行一起走。
	if _, err := h.svc.TransitionRun(ctx, h.user, run.ID, TransitionInput{
		To: domain.RunQueued, Reason: "换 runtime 重排", RuntimeID: "rt-2",
	}); err != nil {
		t.Fatalf("user rebind transition: %v", err)
	}
	got, err := h.svc.GetRun(ctx, h.user, run.ID)
	if err != nil || got.RuntimeID == nil || *got.RuntimeID != "rt-2" {
		t.Fatalf("run 行应绑到 rt-2: %+v err=%v", got, err)
	}
	lease, lerr := h.svc.LeaseOf(ctx, run.ID)
	if lerr != nil || lease.RuntimeID == nil || *lease.RuntimeID != "rt-2" {
		t.Fatalf("租约行持有者必须同步为 rt-2（同源），实际 %+v err=%v", lease, lerr)
	}
}
