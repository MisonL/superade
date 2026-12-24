package handler_test

// MISON-32（M3-C）：外部身份待认领队列的集成验收（真实 PG17）。
// 钉死的核心语义：
//   - 未绑定来件挂起 -> 队列可见（payload 原文绝不出现在响应里）；
//   - claim：写 external_identity（同键不重复行）、认领行 bound + claimed_by/at、
//     事件脊柱留痕（actor=user）；随后同身份来件按三要件正常放行；
//   - dismiss：dropped 且不放行——后续来件仍挂起；已忽略/已绑定件的状态互斥拒绝；
//   - 权限：普通成员只能认领给自己；代认领与忽略仅管理员；agent token 一律 403；
//   - 可见性：非管理员看不到"别人绑定他人"的历史记录。

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/superade/superade/internal/store/sqlc"
)

// claimStatusBy 按认领行 id 读状态（验证"拒绝的认领不落状态"）。
func claimStatusBy(t *testing.T, f *fixture12, id string) (string, *string) {
	t.Helper()
	var status string
	var cb *string
	err := f.pool.QueryRow(context.Background(),
		`SELECT status, claimed_by FROM pending_claim WHERE id=$1`, id).Scan(&status, &cb)
	if err != nil {
		t.Fatalf("claim row %s: %v", id, err)
	}
	return status, cb
}

// claimItem 从列表响应里按外部身份取一条（返回浅拷贝的 map 便于断言）。
func claimItem(t *testing.T, r envResp, extID string) map[string]any {
	t.Helper()
	items, _ := r.Data["items"].([]any)
	for _, it := range items {
		m, _ := it.(map[string]any)
		if m["external_user_id"] == extID {
			return m
		}
	}
	t.Fatalf("item %s not in %+v", extID, items)
	return nil
}

func claimStatus(t *testing.T, f *fixture12, wsID, extID string) (status string, claimedBy *string) {
	t.Helper()
	var cb *string
	err := f.pool.QueryRow(context.Background(),
		`SELECT status, claimed_by FROM pending_claim WHERE workspace_id=$1 AND external_user_id=$2
		 ORDER BY created_at DESC LIMIT 1`, wsID, extID).Scan(&status, &cb)
	if err != nil {
		t.Fatalf("claim row %s: %v", extID, err)
	}
	return status, cb
}

func identityCount(t *testing.T, f *fixture12, wsID, extID string) (n int, userID string) {
	t.Helper()
	var uid *string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*), max(user_id) FROM external_identity WHERE workspace_id=$1 AND external_user_id=$2`,
		wsID, extID).Scan(&n, &uid); err != nil {
		t.Fatal(err)
	}
	if uid != nil {
		userID = *uid
	}
	return n, userID
}

func TestPendingClaimQueueEndToEnd(t *testing.T) {
	f := newFixture12(t, "http://server.local")
	owner, _, wsID := f.bootstrap("claim-owner@corp.cn", "claimws")
	ownerID := mapOf(f.call("GET", "/api/v1/auth/me", owner, wsID, nil).Data["user"])["id"].(string)
	memberB := f.inviteAndLogin(owner, wsID, "member-b@corp.cn", "member")
	bID := mapOf(f.call("GET", "/api/v1/auth/me", memberB, wsID, nil).Data["user"])["id"].(string)
	// outsider 曾入过空间、成员关系已移除——用户存在但非成员，用作"非成员目标"。
	outsider := f.inviteAndLogin(owner, wsID, "outsider@corp.cn", "member")
	outsiderID := mapOf(f.call("GET", "/api/v1/auth/me", outsider, wsID, nil).Data["user"])["id"].(string)
	if _, err := f.pool.Exec(context.Background(),
		`DELETE FROM membership WHERE workspace_id=$1 AND user_id=$2`, wsID, outsiderID); err != nil {
		t.Fatal(err)
	}

	f.seedRepo(wsID, "repo32")
	f.mustStatus(f.call("POST", "/api/v1/repos/repo32/verify", owner, wsID, nil), http.StatusOK)
	secret := f.fake.hookSecret
	now := func() string { return strconv.FormatInt(time.Now().Unix(), 10) }
	hook := func(ext, evID string) envResp {
		return f.webhookCall("repo32", secret, evID, now(),
			map[string]any{"event": "merge_request", "external_user_id": ext}, nil)
	}

	// —— 挂起入队 ——
	if got := hook("ext-alice", "c-ev-1"); got.Status != 202 || got.Data["status"] != "pending_claim" {
		t.Fatalf("unbound inbound = %+v", got)
	}
	lr := f.call("GET", "/api/v1/pending-claims", owner, wsID, nil)
	f.mustStatus(lr, http.StatusOK)
	item := claimItem(t, lr, "ext-alice")
	if _, leaked := item["payload"]; leaked {
		t.Fatal("list response must not carry payload")
	}
	if item["status"] != "pending" || item["inbound_count"].(float64) < 1 || item["provider"] != "gitlab" {
		t.Fatalf("item = %v", item)
	}
	if item["first_seen_at"] == nil || item["last_seen_at"] == nil {
		t.Fatalf("summary times missing: %v", item)
	}

	// agent token 三个端点全 403（队列是人类治理面）。
	agentID := f.seedAgent(wsID, "claimspy")
	ar := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, wsID, map[string]any{"ttl_seconds": 600})
	f.mustStatus(ar, http.StatusOK)
	agentTok, _ := ar.Data["access_token"].(string)
	if agentTok == "" {
		t.Fatal("no agent token")
	}
	if r := f.call("GET", "/api/v1/pending-claims", agentTok, wsID, nil); r.Status != http.StatusForbidden {
		t.Fatalf("agent list = %d, want 403", r.Status)
	}
	if r := f.call("POST", "/api/v1/pending-claims/"+item["id"].(string)+"/claim", agentTok, wsID,
		map[string]any{"user_id": bID}); r.Status != http.StatusForbidden {
		t.Fatalf("agent claim = %d, want 403", r.Status)
	}

	// —— 管理员代认领：alice -> 成员 B ——
	cr := f.call("POST", "/api/v1/pending-claims/"+item["id"].(string)+"/claim", owner, wsID,
		map[string]any{"user_id": bID, "reason": "与本人核对过飞书账号"})
	f.mustStatus(cr, http.StatusOK)
	if cr.Data["bound_user_id"] != bID {
		t.Fatalf("claim resp = %v", cr.Data)
	}
	if n, uid := identityCount(t, f, wsID, "ext-alice"); n != 1 || uid != bID {
		t.Fatalf("external_identity rows=%d uid=%s, want 1/%s", n, uid, bID)
	}
	if st, cb := claimStatus(t, f, wsID, "ext-alice"); st != "bound" || cb == nil || *cb != ownerID {
		t.Fatalf("claim row after bind: status=%s claimed_by=%v", st, cb)
	}

	// 幂等重试：不再新增 identity 行。
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/"+item["id"].(string)+"/claim", owner, wsID,
		map[string]any{"user_id": bID, "reason": "重试"}), http.StatusOK)
	if n, _ := identityCount(t, f, wsID, "ext-alice"); n != 1 {
		t.Fatalf("idempotent re-claim created duplicate identity rows: %d", n)
	}

	// 改绑他人显式拒绝（不静默覆盖）。
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/"+item["id"].(string)+"/claim", owner, wsID,
		map[string]any{"user_id": ownerID}), http.StatusConflict)

	// —— 正向放行：claim 后同 external_user_id 来件按三要件走通 ——
	if got := hook("ext-alice", "c-ev-2"); got.Status != 200 || got.Data["status"] != "accepted" {
		t.Fatalf("post-claim inbound = %+v, want accepted", got)
	}
	if f.countPending(wsID, "ext-alice") != 1 {
		t.Fatal("released identity must not queue new pending rows")
	}

	// —— 本人认领与越权 ——
	if got := hook("ext-bob", "c-ev-3"); got.Status != 202 {
		t.Fatalf("bob pending = %+v", got)
	}
	lr = f.call("GET", "/api/v1/pending-claims", memberB, wsID, nil)
	f.mustStatus(lr, http.StatusOK)
	bobItem := claimItem(t, lr, "ext-bob")
	if r := f.call("POST", "/api/v1/pending-claims/"+bobItem["id"].(string)+"/claim", memberB, wsID,
		map[string]any{"user_id": ownerID}); r.Status != http.StatusForbidden {
		t.Fatalf("member bind-others = %d, want 403", r.Status)
	}
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/"+bobItem["id"].(string)+"/claim", memberB, wsID,
		map[string]any{"user_id": bID, "reason": "认领给自己"}), http.StatusOK)

	// —— dismiss 不放行 ——
	if got := hook("ext-carol", "c-ev-4"); got.Status != 202 {
		t.Fatalf("carol pending = %+v", got)
	}
	lr = f.call("GET", "/api/v1/pending-claims?status=pending", owner, wsID, nil)
	f.mustStatus(lr, http.StatusOK)
	carol := claimItem(t, lr, "ext-carol")
	if r := f.call("POST", "/api/v1/pending-claims/"+carol["id"].(string)+"/dismiss", memberB, wsID,
		map[string]any{"reason": "普通人无权"}); r.Status != http.StatusForbidden {
		t.Fatalf("member dismiss = %d, want 403", r.Status)
	}
	dr := f.call("POST", "/api/v1/pending-claims/"+carol["id"].(string)+"/dismiss", owner, wsID,
		map[string]any{"reason": "确认非团队成员"})
	f.mustStatus(dr, http.StatusOK)
	if st, _ := claimStatus(t, f, wsID, "ext-carol"); st != "dropped" {
		t.Fatalf("carol status = %s", st)
	}
	// 忽略后再来件：仍然挂起、进入新行，绝不放行。
	if got := hook("ext-carol", "c-ev-5"); got.Status != 202 || got.Data["status"] != "pending_claim" {
		t.Fatalf("post-dismiss inbound = %+v, want pending_claim again", got)
	}
	if f.countPending(wsID, "ext-carol") != 2 {
		t.Fatal("dismissed identity follow-up event must queue a fresh pending row")
	}
	// 已忽略的旧行不能再认领；重复忽略幂等成功。
	if r := f.call("POST", "/api/v1/pending-claims/"+carol["id"].(string)+"/claim", owner, wsID,
		map[string]any{"user_id": bID}); r.Status != http.StatusConflict {
		t.Fatalf("claim dismissed row = %d, want 409", r.Status)
	}
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/"+carol["id"].(string)+"/dismiss", owner, wsID,
		map[string]any{}), http.StatusOK)
	// 已绑定的件不能靠忽略抹线。
	if r := f.call("POST", "/api/v1/pending-claims/"+item["id"].(string)+"/dismiss", owner, wsID,
		map[string]any{}); r.Status != http.StatusConflict {
		t.Fatalf("dismiss bound row = %d, want 409", r.Status)
	}

	// —— 目标非成员：显式 422，且不落身份映射 ——
	if got := hook("ext-nomember", "c-ev-6"); got.Status != 202 {
		t.Fatalf("nomember pending = %+v", got)
	}
	lr = f.call("GET", "/api/v1/pending-claims", owner, wsID, nil)
	nm := claimItem(t, lr, "ext-nomember")
	r := f.call("POST", "/api/v1/pending-claims/"+nm["id"].(string)+"/claim", owner, wsID,
		map[string]any{"user_id": outsiderID, "reason": "外空间用户"})
	if r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("non-member claim = %+v, want 422", r)
	}
	if n, _ := identityCount(t, f, wsID, "ext-nomember"); n != 0 {
		t.Fatal("rejected claim must not write external_identity")
	}

	// —— 未知 id 与非法过滤参数 ——
	if r := f.call("POST", "/api/v1/pending-claims/pc_missing/claim", owner, wsID,
		map[string]any{"user_id": bID}); r.Status != http.StatusNotFound {
		t.Fatalf("missing claim = %d, want 404", r.Status)
	}
	if r := f.call("GET", "/api/v1/pending-claims?status=all", owner, wsID, nil); r.Status != http.StatusBadRequest {
		t.Fatalf("bad status filter = %d, want 400", r.Status)
	}
	if r := f.call("GET", "/api/v1/pending-claims?provider=feishu", owner, wsID, nil); r.Status == http.StatusOK {
		if items, _ := r.Data["items"].([]any); len(items) != 0 {
			t.Fatalf("provider filter leaked other-provider rows: %v", items)
		}
	} else {
		t.Fatalf("provider filter = %d, want 200", r.Status)
	}

	// —— 非管理员可见性：B 看不到"他人之间"的绑定历史（owner 自绑 dave）——
	if got := hook("ext-dave", "c-ev-7"); got.Status != 202 {
		t.Fatalf("dave pending = %+v", got)
	}
	lr = f.call("GET", "/api/v1/pending-claims", owner, wsID, nil)
	dave := claimItem(t, lr, "ext-dave")
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/"+dave["id"].(string)+"/claim", owner, wsID,
		map[string]any{"user_id": ownerID, "reason": "是本人的 gitlab 账号"}), http.StatusOK)
	lrB := f.call("GET", "/api/v1/pending-claims?status=", memberB, wsID, nil)
	f.mustStatus(lrB, http.StatusOK)
	bSees := func(ext string) bool {
		items, _ := lrB.Data["items"].([]any)
		for _, it := range items {
			if m, _ := it.(map[string]any); m["external_user_id"] == ext {
				return true
			}
		}
		return false
	}
	if !bSees("ext-alice") { // 绑定给自己 -> 相关
		t.Fatal("member should see own-bound record")
	}
	if bSees("ext-dave") { // 绑定给他人且非本人认领 -> 不可见
		t.Fatal("member must not see others' bind history")
	}
	if !bSees("ext-nomember") { // 待认领件对成员可见（自认领入口）
		t.Fatalf("pending records should stay visible for self-claim; got %+v", lrB.Data)
	}

	// —— 事件脊柱留痕与链自洽 ——
	events, err := f.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	type ev struct{ verb, actorType, reason string }
	var binds, dismisses []ev
	for _, e := range events {
		reason := ""
		if e.Reason != nil {
			reason = *e.Reason
		}
		if e.Verb == "external_identity.bind" {
			binds = append(binds, ev{e.Verb, e.ActorType, reason})
		}
		if e.Verb == "pending_claim.dismiss" {
			dismisses = append(dismisses, ev{e.Verb, e.ActorType, reason})
		}
	}
	if len(binds) < 3 { // alice/bob/dave（含幂等重试不计数……重试路径不写审计，见下）
		t.Fatalf("bind audit events = %d, want >=3", len(binds))
	}
	for _, b := range binds {
		if b.actorType != "user" || b.reason == "" {
			t.Fatalf("bind audit = %+v, want actor=user with reason", b)
		}
	}
	if len(dismisses) < 1 || dismisses[0].actorType != "user" {
		t.Fatalf("dismiss audit events = %v", dismisses)
	}
	if _, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain verify after claims: %v", err)
	}
}

// TestPendingClaimIdentityConflictNoOverwrite 钉死：同键外部身份已绑定他人时，
// 认领显式拒绝、绝不覆盖映射（identity_bound_other）。
func TestPendingClaimIdentityConflictNoOverwrite(t *testing.T) {
	f := newFixture12(t, "http://server.local")
	owner, _, wsID := f.bootstrap("conflict-owner@corp.cn", "confws")
	memberB := f.inviteAndLogin(owner, wsID, "conf-b@corp.cn", "member")
	bID := mapOf(f.call("GET", "/api/v1/auth/me", memberB, wsID, nil).Data["user"])["id"].(string)
	memberE := f.inviteAndLogin(owner, wsID, "conf-e@corp.cn", "member")
	eID := mapOf(f.call("GET", "/api/v1/auth/me", memberE, wsID, nil).Data["user"])["id"].(string)

	f.seedRepo(wsID, "repo33")
	f.mustStatus(f.call("POST", "/api/v1/repos/repo33/verify", owner, wsID, nil), http.StatusOK)
	secret := f.fake.hookSecret
	now := func() string { return strconv.FormatInt(time.Now().Unix(), 10) }
	if got := f.webhookCall("repo33", secret, "k-ev-1", now(),
		map[string]any{"event": "merge_request", "external_user_id": "ext-frank"}, nil); got.Status != 202 {
		t.Fatalf("frank pending = %+v", got)
	}
	lr := f.call("GET", "/api/v1/pending-claims", owner, wsID, nil)
	frank := claimItem(t, lr, "ext-frank")
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/"+frank["id"].(string)+"/claim", owner, wsID,
		map[string]any{"user_id": bID, "reason": "先绑 B"}), http.StatusOK)

	// 并发场景：绑定后同键又出现一条 pending（如绑定前入站的另一波），
	// 认领到 E 必须被拒且不覆盖 B 的映射。
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO pending_claim (id, workspace_id, provider, external_user_id, payload, status)
		 VALUES ('pc-second',$1,'gitlab','ext-frank','{}','pending')`, wsID); err != nil {
		t.Fatal(err)
	}
	r := f.call("POST", "/api/v1/pending-claims/pc-second/claim", owner, wsID,
		map[string]any{"user_id": eID, "reason": "试图换绑"})
	if r.Status != http.StatusConflict || r.Err == nil || r.Err.Code != "identity_bound_other" {
		t.Fatalf("rebind attempt = %+v, want 409 identity_bound_other", r)
	}
	if n, uid := identityCount(t, f, wsID, "ext-frank"); n != 1 || uid != bID {
		t.Fatalf("mapping overwritten: rows=%d uid=%s", n, uid)
	}
	if st, _ := claimStatusBy(t, f, "pc-second"); st != "pending" {
		t.Fatalf("rejected claim row should stay pending, got %s", st)
	}
	// 普通成员即便对"与自己相关"的挂起件也只能绑给自己：代绑 E 被拒。
	if r := f.call("POST", "/api/v1/pending-claims/pc-second/claim", memberB, wsID,
		map[string]any{"user_id": eID}); r.Status != http.StatusForbidden {
		t.Fatalf("member bind-to-E = %d, want 403", r.Status)
	}
	// 同键同目标的重放认领幂等成功（不新增 identity 行）。
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/pc-second/claim", owner, wsID,
		map[string]any{"user_id": bID, "reason": "同一人的重复来件"}), http.StatusOK)
	if n, _ := identityCount(t, f, wsID, "ext-frank"); n != 1 {
		t.Fatalf("identity rows = %d, want 1", n)
	}
}
