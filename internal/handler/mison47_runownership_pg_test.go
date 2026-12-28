package handler_test

// MISON-47（REST 面验收）：agent A 用 A 的 token 对 agent B 的 run 调
// claim / lease/renew / transitions / cancel 一律 403，且 B 的 run 与租约在库里
// 原样；run 视图（列表与详情）不再向非归属 agent 外发 lease_epoch/lease_expires_at，
// 归属 agent 与人类 actor 照旧可见。

import (
	"context"
	"net/http"
	"testing"
)

func TestMison47CrossAgentRunControlREST(t *testing.T) {
	f, user, wsID, ownerID := domainFixture(t)
	otherID := f.seedAgent(wsID, "Bob")
	ownerTok := agentToken(t, f, user, wsID, ownerID)
	otherTok := agentToken(t, f, user, wsID, otherID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "B 的执行任务", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)

	// queued：A 对 B 的 queued run 直接 claim → 403（复现形状第 2 条前半段）。
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": ownerID})
	f.mustStatus(r, http.StatusCreated)
	queuedID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs/"+queuedID+"/claim", otherTok, wsID, map[string]any{"runtime_id": "rt-1"})
	if r.Status != http.StatusForbidden || r.Err == nil || r.Err.Code != "not_your_run" {
		t.Fatalf("跨 agent claim queued: status=%d err=%+v, want 403/not_your_run", r.Status, r.Err)
	}
	// A 也能把他人的 queued run 直接取消成终态？N8 收口后同样 403。
	r = f.call("POST", "/api/v1/runs/"+queuedID+"/cancel", otherTok, wsID, map[string]any{"reason": "越权取消"})
	if r.Status != http.StatusForbidden || r.Err == nil || r.Err.Code != "not_your_run" {
		t.Fatalf("跨 agent cancel queued: status=%d err=%+v, want 403/not_your_run", r.Status, r.Err)
	}
	if st := mustRunState(t, f, queuedID); st != "queued" {
		t.Fatalf("越权操作后 queued run 状态 = %s, want queued", st)
	}

	// 占用态：B 正常认领，A 拿"泄漏"的 epoch/runtime 续租与迁移都要被拒。
	// 同 agent 同 issue 串行——占位 run 挂到第二个 issue 上。
	r = f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "B 的执行任务（占用态）", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	iss2 := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": iss2, "agent_id": ownerID})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs/"+runID+"/claim", ownerTok, wsID, map[string]any{"runtime_id": "rt-1"})
	f.mustStatus(r, http.StatusOK)
	epoch := int64(r.Data["lease_epoch"].(float64))

	leaseBefore, err := f.q.GetLease(context.Background(), runID)
	if err != nil {
		t.Fatalf("get lease: %v", err)
	}

	r = f.call("POST", "/api/v1/runs/"+runID+"/lease/renew", otherTok, wsID,
		map[string]any{"epoch": epoch, "runtime_id": "rt-1", "ttl_seconds": 300})
	if r.Status != http.StatusForbidden || r.Err == nil || r.Err.Code != "not_your_run" {
		t.Fatalf("跨 agent 续租: status=%d err=%+v, want 403/not_your_run", r.Status, r.Err)
	}
	r = f.call("POST", "/api/v1/runs/"+runID+"/transitions", otherTok, wsID,
		map[string]any{"to": "review", "lease_epoch": epoch, "evidence": map[string]any{
			"head_sha": "sha-forged", "test_cmd": "go test ./...", "test_exit": 0,
			"has_test": true, "log_hash": "sha256:fake", "verified_by": "ci", "summary": "伪造证据",
		}})
	if r.Status != http.StatusForbidden || r.Err == nil || r.Err.Code != "not_your_run" {
		t.Fatalf("跨 agent 伪造证据迁移: status=%d err=%+v, want 403/not_your_run", r.Status, r.Err)
	}

	// 拒绝必须无痕：租约到期时间与代次原样，run 仍 claimed、证据为空。
	leaseAfter, err := f.q.GetLease(context.Background(), runID)
	if err != nil {
		t.Fatalf("get lease after: %v", err)
	}
	if !leaseAfter.ExpiresAt.Equal(leaseBefore.ExpiresAt) || leaseAfter.Epoch != leaseBefore.Epoch {
		t.Fatalf("越权续租改变了租约: %+v -> %+v", leaseBefore, leaseAfter)
	}
	run, err := f.q.GetRun(context.Background(), sqlcGetRunParams(wsID, runID))
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if run.State != "claimed" || string(run.Evidence) != "{}" || run.EvidenceVerifiedBy != nil {
		t.Fatalf("越权迁移改变了 run: %+v", run)
	}

	// owner 正路不受影响：B 仍能推进自己名下的 run。
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/transitions", ownerTok, wsID,
		map[string]any{"to": "preparing", "lease_epoch": epoch}), http.StatusOK)
}

// TestMison47RunViewHidesLeaseFromForeignAgent 覆盖证据链里的泄漏点：
// run 列表/详情视图对非归属 agent 不再带 lease_epoch/lease_expires_at；
// 归属 agent 与人类 actor 仍能看到（fencing 正路与运维需要）。
func TestMison47RunViewHidesLeaseFromForeignAgent(t *testing.T) {
	f, user, wsID, ownerID := domainFixture(t)
	otherID := f.seedAgent(wsID, "Bob")
	ownerTok := agentToken(t, f, user, wsID, ownerID)
	otherTok := agentToken(t, f, user, wsID, otherID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "视图泄漏回归", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": ownerID})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs/"+runID+"/claim", ownerTok, wsID, map[string]any{"runtime_id": "rt-1"})
	f.mustStatus(r, http.StatusOK)
	epoch := int64(r.Data["lease_epoch"].(float64))

	// 详情：非归属 agent 读得到 run（公开可见性没变），但拿不到围栏凭据。
	r = f.call("GET", "/api/v1/runs/"+runID, otherTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if _, ok := r.Data["lease_epoch"]; ok {
		t.Fatalf("非归属 agent 的 run 详情不该带 lease_epoch: %v", r.Data["lease_epoch"])
	}
	if _, ok := r.Data["lease_expires_at"]; ok {
		t.Fatalf("非归属 agent 的 run 详情不该带 lease_expires_at: %v", r.Data["lease_expires_at"])
	}
	if r.Data["state"] != "claimed" || r.Data["agent_id"] != ownerID {
		t.Fatalf("可见性本身不该收紧: %+v", r.Data)
	}

	// 列表（复现形状第 1 条的输入来源）同样收口。
	r = f.call("GET", "/api/v1/runs", otherTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	var found bool
	for _, it := range items {
		m, _ := it.(map[string]any)
		if m["id"] != runID {
			continue
		}
		found = true
		if _, ok := m["lease_epoch"]; ok {
			t.Fatalf("非归属 agent 的 run 列表项不该带 lease_epoch: %v", m["lease_epoch"])
		}
	}
	if !found {
		t.Fatal("前提：workspace 可见项目下他人 run 在列表可见（可见性口径没变）")
	}

	// 归属 agent 与人类 actor 照旧可见租约信息。
	r = f.call("GET", "/api/v1/runs/"+runID, ownerTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if int64(r.Data["lease_epoch"].(float64)) != epoch {
		t.Fatalf("归属 agent 应看到 lease_epoch=%d，实际 %v", epoch, r.Data["lease_epoch"])
	}
	r = f.call("GET", "/api/v1/runs/"+runID, user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if int64(r.Data["lease_epoch"].(float64)) != epoch {
		t.Fatalf("人类 actor 应看到 lease_epoch=%d，实际 %v", epoch, r.Data["lease_epoch"])
	}
}

// TestMison47ForeignPRRegisterREST 覆盖评审返修 F1 的 HTTP 面：agent A 对 B 的
// run 调 POST /runs/{id}/pr → 403 not_your_run，pr_ref 不落库；owner 自己登记放行
// （项目无仓库绑定时走 legacy 自动建仓路径，门只收归属、不改登记能力本身）。
func TestMison47ForeignPRRegisterREST(t *testing.T) {
	f, user, wsID, ownerID := domainFixture(t)
	otherID := f.seedAgent(wsID, "Bob")
	ownerTok := agentToken(t, f, user, wsID, ownerID)
	otherTok := agentToken(t, f, user, wsID, otherID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "PR 登记越权", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": ownerID})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs/"+runID+"/claim", ownerTok, wsID, map[string]any{"runtime_id": "rt-1"})
	f.mustStatus(r, http.StatusOK)

	prBody := map[string]any{
		"url": "https://gitlab.example.com/grp/pawn/-/merge_requests/9", "head_sha": "sha-forged",
		"title": "替别人登 PR",
	}
	r = f.call("POST", "/api/v1/runs/"+runID+"/pr", otherTok, wsID, prBody)
	if r.Status != http.StatusForbidden || r.Err == nil || r.Err.Code != "not_your_run" {
		t.Fatalf("跨 agent 登记 PR: status=%d err=%+v, want 403/not_your_run", r.Status, r.Err)
	}
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM pr_ref WHERE run_id=$1`, runID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("越权登记不该落 pr_ref: n=%d err=%v", n, err)
	}
	// owner 正路：自己登记成功（201）。
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runID+"/pr", ownerTok, wsID, map[string]any{
		"url": "https://gitlab.example.com/grp/mine/-/merge_requests/10", "head_sha": "sha-real",
		"title": "自己的 PR",
	}), http.StatusCreated)
}
