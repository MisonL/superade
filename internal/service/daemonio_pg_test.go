package service

// MISON-10 验收的服务端半场（需真实 PostgreSQL）：
//  - 租约过期后双 daemon 并发：旧 epoch 的写入被 fencing 拒；
//  - 断线重放同一 seq 的事件：事件不重复入库、用量不重复计费。

import (
	"context"
	"testing"
	"time"

	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

func TestDaemonFencingRejectsStaleEpoch(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")

	// daemon A 认领并开始跑（epoch=1）。
	claimA, err := h.svc.DaemonClaim(ctx, h.agent1, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("claim A: %v", err)
	}
	if _, err := h.svc.DaemonPrepared(ctx, h.agent1, run.ID, claimA.Lease.Epoch); err != nil {
		t.Fatalf("prepared A: %v", err)
	}

	// 租约过期 → 回收（working → orphaned），另一台 daemon B 重新认领拿到 epoch=2。
	if _, err := h.q.CreateRuntime(ctx, sqlc.CreateRuntimeParams{
		ID: "rt-2", WorkspaceID: h.ws, Name: "rt-2", Status: "online",
	}); err != nil {
		t.Fatalf("create rt-2: %v", err)
	}
	h.clock.Advance(2 * time.Minute)
	if _, err := h.svc.RecoverExpiredLeases(ctx, h.user); err != nil {
		t.Fatalf("recover: %v", err)
	}
	// 回收后 preparing 的 run 已回到 queued（若已进 working 则是 orphaned，需 user 拉回）。
	mid, err := h.svc.GetRun(ctx, h.user, run.ID)
	if err != nil {
		t.Fatalf("get run after recover: %v", err)
	}
	if mid.State == domain.RunOrphaned {
		if _, err := h.svc.TransitionRun(ctx, h.user, run.ID, TransitionInput{To: domain.RunQueued, Reason: "lease_recovered"}); err != nil {
			t.Fatalf("orphaned->queued: %v", err)
		}
	} else if mid.State != domain.RunQueued {
		t.Fatalf("回收后状态应为 queued/orphaned，实际 %s", mid.State)
	}
	claimB, err := h.svc.DaemonClaim(ctx, h.agent1, run.ID, "rt-2", 0)
	if err != nil {
		t.Fatalf("claim B: %v", err)
	}
	if claimB.Lease.Epoch <= claimA.Lease.Epoch {
		t.Fatalf("epoch 必须单调递增: A=%d B=%d", claimA.Lease.Epoch, claimB.Lease.Epoch)
	}

	// 旧 daemon A 还拿着 epoch=1 上报事件 → 必须被 fencing 拒（不是静默写入）。
	_, err = h.svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: claimA.Lease.Epoch, Seq: 1, Kind: "assistant",
		Payload: []byte(`{"text":"stale"}`),
	})
	if err == nil {
		t.Fatal("旧 epoch 的事件应被 fencing 拒")
	}
	if se := mustSvcErr(t, err); se.Code != "fenced" {
		t.Fatalf("期望 code=fenced，实际 %s (%s)", se.Code, se.Message)
	}
	// 旧 daemon 续租同样被拒。
	if _, err := h.svc.RenewLease(ctx, h.agent1, run.ID, RenewLeaseInput{
		Epoch: claimA.Lease.Epoch, RuntimeID: "rt-1",
	}); err == nil {
		t.Fatal("旧 epoch 的续租应被拒")
	}
	// 旧 daemon 上报 run.done 也必须被拒（不能抢走新代次的结论）。
	if _, err := h.svc.RunDone(ctx, h.agent1, RunDoneInput{
		RunID: run.ID, Epoch: claimA.Lease.Epoch,
		Evidence: EvidenceInput{HeadSHA: "stale", TestCmd: "true", TestExit: 0, HasTest: true, LogHash: "sha256:x"},
	}); err == nil {
		t.Fatal("旧 epoch 的 run.done 应被拒")
	}
	// 新 daemon B 的写入正常通过。
	if _, err := h.svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: claimB.Lease.Epoch, Seq: 1, Kind: "assistant",
		Payload: []byte(`{"text":"fresh"}`),
	}); err != nil {
		t.Fatalf("新 epoch 事件应被接受: %v", err)
	}
}

func TestDaemonReplayIsIdempotentNoDoubleBilling(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	proj := h.project()
	iss := h.issueWith(h.user, proj.ID, "none")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")

	claim, err := h.svc.DaemonClaim(ctx, h.agent1, run.ID, "rt-1", 0)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	epoch := claim.Lease.Epoch
	if _, err := h.svc.DaemonPrepared(ctx, h.agent1, run.ID, epoch); err != nil {
		t.Fatalf("prepared: %v", err)
	}

	// 第一条事件把 run 从 preparing 推到 working。
	dedup, err := h.svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: epoch, Seq: 1, Kind: "init", Payload: []byte(`{"session_id":"s1"}`),
	})
	if err != nil || dedup {
		t.Fatalf("首次事件应写入: dedup=%v err=%v", dedup, err)
	}
	got, err := h.svc.GetRun(ctx, h.user, run.ID)
	if err != nil || got.State != domain.RunWorking {
		t.Fatalf("首条事件后应为 working: state=%s err=%v", got.State, err)
	}

	// 断线重放：同 seq 再报一次 → deduped=true，不报错。
	dedup, err = h.svc.ReportRunEvent(ctx, h.agent1, RunEventInput{
		RunID: run.ID, Epoch: epoch, Seq: 1, Kind: "init", Payload: []byte(`{"session_id":"s1"}`),
	})
	if err != nil || !dedup {
		t.Fatalf("重放应命中去重: dedup=%v err=%v", dedup, err)
	}

	// 用量：首次 applied=true，重放 applied=false 且不二次累加。
	applied, err := h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: epoch, Seq: 2, Model: "claude-x",
		InputTokens: 120, OutputTokens: 34, CacheRead: 56, CostMicrousd: 1000,
	})
	if err != nil || !applied {
		t.Fatalf("首次用量应入账: applied=%v err=%v", applied, err)
	}
	applied, err = h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: epoch, Seq: 2, Model: "claude-x",
		InputTokens: 120, OutputTokens: 34, CacheRead: 56, CostMicrousd: 1000,
	})
	if err != nil || applied {
		t.Fatalf("重放用量不应二次入账: applied=%v err=%v", applied, err)
	}
	u, err := h.q.GetRunUsage(ctx, run.ID)
	if err != nil {
		t.Fatalf("get run_usage: %v", err)
	}
	if u.InTok != 120 || u.OutTok != 34 || u.CostMicrousd == nil || *u.CostMicrousd != 1000 {
		t.Fatalf("用量被重复计费或字段错: %+v", u)
	}

	// 续跑第二段用量（新 seq）应累加而不是覆盖。
	if _, err := h.svc.ReportRunUsage(ctx, h.agent1, RunUsageInput{
		RunID: run.ID, Epoch: epoch, Seq: 3, Model: "claude-x",
		InputTokens: 10, OutputTokens: 5, CostMicrousd: 200,
	}); err != nil {
		t.Fatalf("第二段用量: %v", err)
	}
	u, _ = h.q.GetRunUsage(ctx, run.ID)
	if u.InTok != 130 || u.OutTok != 39 {
		t.Fatalf("多段用量应累加: %+v", u)
	}

	// run.attach 回读已落库最大 seq（=3），daemon 据此裁剪重放。
	att, err := h.svc.AttachRun(ctx, h.agent1, RunAttachInput{RunID: run.ID, Epoch: epoch})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if att.StoredMaxSeq != 3 || att.RunState != domain.RunWorking {
		t.Fatalf("attach 结果错: %+v", att)
	}

	// run.done 重放幂等：首次进 review，再报一次不报错也不重复迁移。
	done := RunDoneInput{RunID: run.ID, Epoch: epoch, Evidence: EvidenceInput{
		HeadSHA: "sha-1", TestCmd: "go test ./...", TestExit: 0, HasTest: true,
		LogHash: "sha256:abc", Summary: "ok",
	}}
	first, err := h.svc.RunDone(ctx, h.agent1, done)
	if err != nil || first.State != domain.RunReview {
		t.Fatalf("run.done: state=%v err=%v", first, err)
	}
	second, err := h.svc.RunDone(ctx, h.agent1, done)
	if err != nil || second.State != domain.RunReview {
		t.Fatalf("run.done 重放应幂等: state=%v err=%v", second, err)
	}
}
