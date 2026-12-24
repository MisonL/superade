package handler_test

// MISON-17（M5-B）收件箱 REST 端到端验收：GET /notifications（unread 过滤 +
// unread_count）、POST /notifications/{id}/read、POST /notifications/read-all、
// prefs 读写，以及 blocked 事件的 HTTP 全链路（transition 被证据门拒 → run 落
// blocked → 受众站内通知可见）。
// 钉死：无 token 401；agent token 403；他人/跨空间的行一律 404（不泄露存在性）；
// read 与 read-all 幂等；按 kind 静音只在服务端投递侧生效（同一事件下静音者没有、
// 未静音的项目成员有）；受众=发起人+项目成员，非项目成员的 workspace 成员不收。
// 事件逐类型正确性与受众/排除/去重口径在 service 层 notification_pg_test.go 钉死，
// 这里覆盖 HTTP 语义与真事件链路。

import (
	"context"
	"net/http"
	"testing"
)

// triggerBlocked 由 bearer 发起 working -> review（自证证据），生产默认 verifier
// 无 VCS 不放行 → run 落 blocked、响应 409，但同事务已投递 blocked 通知。
func (f *fixture) triggerBlocked(bearer, wsID, runID, sha string) {
	f.t.Helper()
	r := f.call("POST", "/api/v1/runs/"+runID+"/transitions", bearer, wsID, map[string]any{
		"to": "review", "reason": "daemon 报完成",
		"evidence": map[string]any{"head_sha": sha, "test_cmd": "go test ./...",
			"test_exit": 0, "has_test": true, "log_hash": "sha256:" + sha},
	})
	f.mustStatus(r, http.StatusConflict)
}

// firstNoteID 取某人当前第一条通知的 id（缺省 fatal）。
func (f *fixture) firstNoteID(bearer, wsID string) string {
	f.t.Helper()
	r := f.call("GET", "/api/v1/notifications", bearer, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, ok := r.Data["items"].([]any)
	if !ok || len(items) == 0 {
		f.t.Fatalf("收件箱为空: %v", r.Data)
	}
	return items[0].(map[string]any)["id"].(string)
}

func TestMison17InboxHTTP(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("inbox@m17.cn", "m17")
	memberTok := f.inviteAndLogin(owner, wsID, "mate@m17.cn", "member")
	memberID := f.userIDByEmail("m17", "mate@m17.cn")

	proj := f.createProjectViaAPI(owner, wsID, "库存同步", "inv17", "private")
	issueID := f.createIssueViaAPI(owner, wsID, proj, "每日库存快照")
	// 成员先进项目再触发事件：受众快照含他。
	r := f.call("POST", "/api/v1/projects/"+proj+"/members", owner, wsID, map[string]any{
		"member_type": "user", "member_id": memberID, "role": "member",
	})
	f.mustStatus(r, http.StatusCreated)
	agentID := f.seedAgent(wsID, "m17-bot")
	f.seedRunM29("run-m17-a", wsID, issueID, agentID, "working")

	// 无 token 一律 401。
	r = f.call("GET", "/api/v1/notifications", "", wsID, nil)
	f.mustStatus(r, http.StatusUnauthorized)

	// agent token 读/写人类收件箱：403（actorsFor 只放 user）。
	r = f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(r, http.StatusOK)
	agentTok := r.Data["access_token"].(string)
	r = f.call("GET", "/api/v1/notifications", agentTok, wsID, nil)
	f.mustStatus(r, http.StatusForbidden)
	r = f.call("POST", "/api/v1/notifications/read-all", agentTok, wsID, map[string]any{})
	f.mustStatus(r, http.StatusForbidden)

	// 事件链路：成员发起 transition（真人 actor 不给自己发 → 发起人收、发起人不收）。
	f.triggerBlocked(memberTok, wsID, "run-m17-a", "sha-m17a")
	r = f.call("GET", "/api/v1/notifications?unread=true", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, ok := r.Data["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("发起人收件箱 items = %v, want 1 条 blocked", r.Data["items"])
	}
	n := items[0].(map[string]any)
	if n["kind"] != "blocked" || n["read"].(bool) {
		t.Fatalf("通知形态 = %v", n)
	}
	ref, ok := n["ref"].(map[string]any)
	if !ok || ref["issue_id"] != issueID || ref["run_id"] != "run-m17-a" {
		t.Fatalf("ref 快照 = %v", n["ref"])
	}
	if r.Data["unread_count"].(float64) != 1 {
		t.Fatalf("unread_count = %v", r.Data["unread_count"])
	}
	r = f.call("GET", "/api/v1/notifications", memberTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 0 {
		t.Fatalf("发起事件的成员不该给自己发: %v", r.Data["items"])
	}

	// 顶栏角标 summary 与列表口径一致。
	r = f.call("GET", "/api/v1/notifications/summary", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["unread_count"].(float64) != 1 {
		t.Fatalf("summary unread_count = %v", r.Data["unread_count"])
	}
	ownerNoteID := items[0].(map[string]any)["id"].(string)

	// 跨人不可见：成员拿发起人的行 id 标已读 → 404（与不存在同形，不泄露）。
	r = f.call("POST", "/api/v1/notifications/"+ownerNoteID+"/read", memberTok, wsID, map[string]any{})
	f.mustStatus(r, http.StatusNotFound)

	// 本人 read 幂等：首次后 unread 归零，重复调用仍 200。
	r = f.call("POST", "/api/v1/notifications/"+ownerNoteID+"/read", owner, wsID, map[string]any{})
	f.mustStatus(r, http.StatusOK)
	r = f.call("POST", "/api/v1/notifications/"+ownerNoteID+"/read", owner, wsID, map[string]any{})
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/notifications?unread=true", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 0 || r.Data["unread_count"].(float64) != 0 {
		t.Fatalf("read 后仍有未读: %v", r.Data)
	}
	// unread=false 与不传同义（列全部历史）。
	r = f.call("GET", "/api/v1/notifications?unread=false", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 1 {
		t.Fatalf("unread=false 应列全部历史: %v", r.Data["items"])
	}
	// 非法值显式 400，不静默忽略。
	r = f.call("GET", "/api/v1/notifications?unread=maybe", owner, wsID, nil)
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err == nil || r.Err.Code != "invalid_unread" {
		t.Fatalf("非法 unread code = %+v", r.Err)
	}

	// 发起人再触发一条：这次轮到成员收（actor 排除是逐事件的）。
	f.seedRunM29("run-m17-b", wsID, issueID, agentID, "working")
	f.triggerBlocked(owner, wsID, "run-m17-b", "sha-m17b")
	r = f.call("GET", "/api/v1/notifications?unread=true", memberTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["unread_count"].(float64) != 1 {
		t.Fatalf("成员应收到第二条: %v", r.Data)
	}
	r = f.call("GET", "/api/v1/notifications?unread=true", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["unread_count"].(float64) != 0 {
		t.Fatalf("发起人自己发起的事件不该再收: %v", r.Data)
	}
	// read-all 幂等。
	r = f.call("POST", "/api/v1/notifications/read-all", memberTok, wsID, map[string]any{})
	f.mustStatus(r, http.StatusOK)
	if r.Data["updated"].(float64) != 1 {
		t.Fatalf("read-all updated = %v, want 1", r.Data["updated"])
	}
	r = f.call("POST", "/api/v1/notifications/read-all", memberTok, wsID, map[string]any{})
	f.mustStatus(r, http.StatusOK)
	if r.Data["updated"].(float64) != 0 {
		t.Fatalf("read-all 重复应 0 行: %v", r.Data)
	}

	// 偏好静音按 kind 生效（同事件对照）：成员把 blocked 静音后，再拉一名项目成员，
	// 第三条 blocked 事件只有未静音的新成员收得到。
	r = f.call("PUT", "/api/v1/notifications/prefs", memberTok, wsID, map[string]any{
		"kind": "blocked", "enabled": false,
	})
	f.mustStatus(r, http.StatusOK)
	if r.Data["kind"] != "blocked" || r.Data["enabled"].(bool) {
		t.Fatalf("pref 回显 = %v", r.Data)
	}
	r = f.call("GET", "/api/v1/notifications/prefs", memberTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	prefs := r.Data["prefs"].([]any)
	if len(prefs) != 1 || prefs[0].(map[string]any)["kind"] != "blocked" {
		t.Fatalf("prefs 列表 = %v", r.Data["prefs"])
	}
	// 未知 kind 显式 400。
	r = f.call("PUT", "/api/v1/notifications/prefs", memberTok, wsID, map[string]any{
		"kind": "whatever", "enabled": false,
	})
	f.mustStatus(r, http.StatusBadRequest)

	otherTok := f.inviteAndLogin(owner, wsID, "pal@m17.cn", "member")
	otherID := f.userIDByEmail("m17", "pal@m17.cn")
	r = f.call("POST", "/api/v1/projects/"+proj+"/members", owner, wsID, map[string]any{
		"member_type": "user", "member_id": otherID, "role": "member",
	})
	f.mustStatus(r, http.StatusCreated)
	f.seedRunM29("run-m17-c", wsID, issueID, agentID, "working")
	f.triggerBlocked(memberTok, wsID, "run-m17-c", "sha-m17c")
	r = f.call("GET", "/api/v1/notifications?unread=true", otherTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["unread_count"].(float64) != 1 {
		t.Fatalf("未静音的项目成员应收到: %v", r.Data)
	}
	r = f.call("GET", "/api/v1/notifications", memberTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 1 {
		t.Fatalf("静音成员不该收到新 blocked: %v", r.Data["items"])
	}

	// 非项目成员的 workspace 成员：事件与他无关，收件箱保持空。
	outsider := f.inviteAndLogin(owner, wsID, "out@m17.cn", "member")
	r = f.call("GET", "/api/v1/notifications", outsider, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 0 {
		t.Fatalf("非受众可见通知: %v", r.Data["items"])
	}

	// 审计链自洽（通知投递在同事务内，不得引入断链）。
	if _, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain verify: %v", err)
	}
}

// 多空间用户的收件箱按 workspace 分箱：同一 user id 在 wsA 有通知、切到 wsB 必须为空。
func TestMison17InboxPerWorkspace(t *testing.T) {
	f := newFixture(t)
	owner, _, wsA := f.bootstrap("dual@m17.cn", "m17-dual-a")
	r := f.call("POST", "/api/v1/workspaces", owner, "", map[string]any{"slug": "m17-dual-b", "name": "B"})
	f.mustStatus(r, http.StatusCreated)
	wsB := r.Data["workspace_id"].(string)

	issueID := f.createIssueViaAPI(owner, wsA, "", "双空间提醒")
	agentID := f.seedAgent(wsA, "dual-bot")
	f.seedRunM29("run-dual-1", wsA, issueID, agentID, "working")
	// 由同空间的 helper 发起（owner 是发起人，helper 不是 actor 才轮得到 owner 收）。
	helper := f.inviteAndLogin(owner, wsA, "help@m17.cn", "member")
	f.triggerBlocked(helper, wsA, "run-dual-1", "sha-d")

	r = f.call("GET", "/api/v1/notifications", owner, wsA, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 1 {
		t.Fatalf("wsA 应有 1 条: %v", r.Data["items"])
	}
	noteID := r.Data["items"].([]any)[0].(map[string]any)["id"].(string)

	// 同一人切到 wsB：列表与未读数都是空箱；拿 wsA 的行 id 到 wsB 标已读 → 404。
	r = f.call("GET", "/api/v1/notifications", owner, wsB, nil)
	f.mustStatus(r, http.StatusOK)
	if len(r.Data["items"].([]any)) != 0 || r.Data["unread_count"].(float64) != 0 {
		t.Fatalf("wsB 收件箱应为空: %v", r.Data)
	}
	r = f.call("POST", "/api/v1/notifications/"+noteID+"/read", owner, wsB, map[string]any{})
	f.mustStatus(r, http.StatusNotFound)
	// read-all 只清当前空间（不得跨箱误伤）。
	r = f.call("POST", "/api/v1/notifications/read-all", owner, wsB, map[string]any{})
	f.mustStatus(r, http.StatusOK)
	if r.Data["updated"].(float64) != 0 {
		t.Fatalf("wsB read-all 不该动到 wsA 的行: %v", r.Data)
	}
	r = f.call("GET", "/api/v1/notifications", owner, wsA, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["unread_count"].(float64) != 1 {
		t.Fatalf("wsA 未读不该被 wsB 清掉: %v", r.Data)
	}
}
