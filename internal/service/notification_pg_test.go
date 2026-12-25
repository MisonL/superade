package service

// MISON-17（M5-B）验收：事件→通知逐类型 PG 集成测试。
// 钉死：run 进评审 / 打回 / 阻塞 / 合并完成四类事件各自产生通知；受众=issue 发起人+
// 项目人成员（agent 成员不收、真人 actor 不给自己发、发起人兼成员只收一份）；
// user_notify_pref 按 kind 与 '*' 静音只在投递侧生效（历史行不删）；被证据门拒绝的
// 迁移仍同事务提交 blocked 通知；跨 workspace 读不到（收件箱按 (ws,user) 双限定）。
// 收件箱 HTTP 语义（404/幂等/agent 403）在 handler 层 mison17_inbox_pg_test.go 另钉。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// inboxRows 读某人在本空间的站内通知（走生产同一条 sqlc 查询）。
func (h *harness) inboxRows(userID string, unread *bool) []sqlc.Notification {
	h.t.Helper()
	rows, err := h.q.ListNotifications(context.Background(), sqlc.ListNotificationsParams{
		WorkspaceID: h.ws, UserID: userID, OnlyUnread: unread, Limit: 200, Offset: 0,
	})
	if err != nil {
		h.t.Fatalf("list notifications for %s: %v", userID, err)
	}
	return rows
}

func countKind(rows []sqlc.Notification, kind string) int {
	n := 0
	for _, r := range rows {
		if r.Kind == kind {
			n++
		}
	}
	return n
}

// notifyRef 是落库 ref 快照的解码视图。
type notifyRef struct {
	IssueID     string `json:"issue_id"`
	IssueNumber int64  `json:"issue_number"`
	IssueTitle  string `json:"issue_title"`
	RunID       string `json:"run_id"`
	Reason      string `json:"reason"`
}

func decodeRef(t *testing.T, raw []byte) notifyRef {
	t.Helper()
	var r notifyRef
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("decode ref %q: %v", string(raw), err)
	}
	return r
}

// firstKind 取某人第一条指定 kind 的通知（缺省 fatal）。
func (h *harness) firstKind(userID, kind string) sqlc.Notification {
	h.t.Helper()
	for _, n := range h.inboxRows(userID, nil) {
		if n.Kind == kind {
			return n
		}
	}
	h.t.Fatalf("%s 没有 kind=%s 的通知: %+v", userID, kind, h.inboxRows(userID, nil))
	return sqlc.Notification{}
}

func TestNotificationReviewRejectedMergedEvents(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	proj := h.project()
	// 发起人 user-1 建项目（MISON-14：创建者自动进 project_member owner）；再拉入成员。
	reviewer := h.seedUser("user-reviewer")
	if _, _, err := h.svc.AddProjectMember(context.Background(), h.user, proj.ID,
		"user", "user-reviewer", "member"); err != nil {
		t.Fatalf("add project member: %v", err)
	}
	iss := h.issue(h.user, proj.ID)

	// 事件一：run 进评审（actor=agent，无排除）。发起人与项目成员各收一份，
	// 发起人兼 owner 成员只收一份（受众去重）。
	run := h.reviewLoop(iss)
	originatorRows := h.inboxRows("user-1", nil)
	memberRows := h.inboxRows("user-reviewer", nil)
	if countKind(originatorRows, domain.NotifyReview) != 1 {
		t.Fatalf("发起人 review 通知数 = %d, want 1（受众去重）", countKind(originatorRows, domain.NotifyReview))
	}
	if countKind(memberRows, domain.NotifyReview) != 1 {
		t.Fatalf("项目成员 review 通知数 = %d, want 1", countKind(memberRows, domain.NotifyReview))
	}
	ref := decodeRef(t, originatorRows[0].Ref)
	if ref.IssueID != iss.ID || ref.RunID != run.ID || ref.IssueTitle != iss.Title || ref.IssueNumber != iss.Number {
		t.Fatalf("ref 快照不对: %+v (issue=%s run=%s)", ref, iss.ID, run.ID)
	}
	if originatorRows[0].Channel != "inapp" || originatorRows[0].Read {
		t.Fatalf("站内通知默认未读且 channel=inapp: %+v", originatorRows[0])
	}

	// 事件二：评审打回（actor=reviewer）。打回人不给自己发；发起人收到并带 reason。
	if _, err := h.svc.ReviewRun(context.Background(), reviewer, run.ID, ReviewInput{
		Decision: "reject", Reason: "缺金额换算的边界处理",
	}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if countKind(h.inboxRows("user-reviewer", nil), domain.NotifyRejected) != 0 {
		t.Fatal("打回人不该给自己发通知")
	}
	rej := h.firstKind("user-1", domain.NotifyRejected)
	if r := decodeRef(t, rej.Ref); r.Reason != "缺金额换算的边界处理" || r.RunID != run.ID {
		t.Fatalf("rejected ref = %+v", r)
	}

	// 事件三：返工后再次进评审（第二条 review，attempt=2）。
	epoch := h.toWorking(run.ID)
	if _, err := h.done(h.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done again: %v", err)
	}
	if countKind(h.inboxRows("user-1", nil), domain.NotifyReview) != 2 {
		t.Fatal("返工后的二次评审应再投一条 review")
	}

	// 事件四：批准合并（无 PR 直合路径）。合并执行者不收，其余受众收 merged。
	if _, err := h.svc.ReviewRun(context.Background(), reviewer, run.ID, ReviewInput{
		Decision: "approve", Reason: "边界处理补上了",
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if countKind(h.inboxRows("user-1", nil), domain.NotifyMerged) != 1 {
		t.Fatal("merged 应通知发起人")
	}
	if countKind(h.inboxRows("user-reviewer", nil), domain.NotifyMerged) != 0 {
		t.Fatal("合并执行者不该收到自己的合并通知")
	}
	h.verifyChain(h.ws)
}

// reviewLoop 把一条新 run 沿正路推到 review。
func (h *harness) reviewLoop(iss sqlc.Issue) sqlc.Run {
	h.t.Helper()
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	got, err := h.done(h.agent1, run.ID, epoch, goodEvidence())
	if err != nil {
		h.t.Fatalf("done: %v", err)
	}
	if got.State != domain.RunReview {
		h.t.Fatalf("state = %s, want review", got.State)
	}
	return run
}

func TestNotificationBlockedEvents(t *testing.T) {
	// 路径一：证据核验不放行。done 被拒（409）但 blocked 已落库——同事务必须投递。
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: false})
	iss := h.issue(h.user, "") // 无项目：受众只有发起人
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)
	if _, err := h.done(h.agent1, run.ID, epoch, goodEvidence()); err == nil {
		t.Fatal("done 应被证据门拒绝")
	}
	rows := h.inboxRows("user-1", nil)
	if countKind(rows, domain.NotifyBlocked) != 1 {
		t.Fatalf("blocked 通知数 = %d, want 1（被拒迁移也要投）", countKind(rows, domain.NotifyBlocked))
	}
	if r := decodeRef(t, rows[0].Ref); r.Reason != "ci_red" || r.IssueID != iss.ID {
		t.Fatalf("blocked ref = %+v, want reason=ci_red", r)
	}

	// 路径二：inquire 协作阻塞（working -> blocked，collab-driven，人发起）。
	h2 := newHarness(t)
	h2.svc = h2.service(ciVerifier{accept: true})
	iss2 := h2.issue(h2.user, "")
	run2, _ := h2.enqueue(h2.user, iss2.ID, "agent-1")
	h2.toWorking(run2.ID)
	if _, err := h2.svc.TransitionRun(context.Background(), h2.admin, run2.ID,
		TransitionInput{To: domain.RunBlocked, Reason: "inquire_awaiting_human", CollabDriven: true}); err != nil {
		t.Fatalf("collab block: %v", err)
	}
	if countKind(h2.inboxRows("user-1", nil), domain.NotifyBlocked) != 1 {
		t.Fatal("协作阻塞（非 actor 本人）应投 blocked")
	}
}

func TestNotifyPrefsMuting(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	proj := h.project()
	reviewer := h.seedUser("user-reviewer")
	if _, _, err := h.svc.AddProjectMember(context.Background(), h.user, proj.ID,
		"user", "user-reviewer", "member"); err != nil {
		t.Fatalf("add project member: %v", err)
	}
	// reviewer 把 review 静音（只此一种 kind）。
	if _, err := h.svc.SetNotifyPref(context.Background(), reviewer, NotifyPrefInput{
		Kind: domain.NotifyReview, Enabled: false,
	}); err != nil {
		t.Fatalf("set pref: %v", err)
	}
	iss := h.issue(h.user, proj.ID)
	run := h.reviewLoop(iss)
	if countKind(h.inboxRows("user-1", nil), domain.NotifyReview) != 1 {
		t.Fatal("未静音的发起人应收到 review")
	}
	if countKind(h.inboxRows("user-reviewer", nil), domain.NotifyReview) != 0 {
		t.Fatal("按 kind 静音必须生效")
	}
	// 先让 run1 终态（无 PR 直合），同一 agent+issue 才能再起新 run。
	if _, err := h.svc.ReviewRun(context.Background(), h.admin, run.ID, ReviewInput{
		Decision: "approve", Reason: "补个批准",
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// 静音只影响该 kind：blocked 事件照常投递给 reviewer。
	run2, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run2.ID)
	if _, err := h.svc.TransitionRun(context.Background(), h.admin, run2.ID,
		TransitionInput{To: domain.RunBlocked, Reason: "inquire_awaiting_human", CollabDriven: true}); err != nil {
		t.Fatalf("collab block: %v", err)
	}
	if countKind(h.inboxRows("user-reviewer", nil), domain.NotifyBlocked) != 1 {
		t.Fatal("静音 review 不该影响 blocked 投递")
	}

	// '*' 通配：整渠道静音，且只影响后续投递（历史行仍在）。
	// 让 run2 终态（blocked -> cancelled），再演示 '*' 通配。
	if _, err := h.svc.CancelRun(context.Background(), h.user, run2.ID, "清理演示"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	before := len(h.inboxRows("user-1", nil))
	if _, err := h.svc.SetNotifyPref(context.Background(), h.user, NotifyPrefInput{
		Kind: domain.NotifyKindAll, Enabled: false,
	}); err != nil {
		t.Fatalf("wildcard pref: %v", err)
	}
	run3, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run3.ID)
	if _, err := h.done(h.agent1, run3.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done: %v", err)
	}
	if len(h.inboxRows("user-1", nil)) != before {
		t.Fatal("'*' 静音后不应再有新通知投递")
	}
	if countKind(h.inboxRows("user-reviewer", nil), domain.NotifyReview) != 0 {
		// reviewer 的 review 静音过，merged 也没发生，这里应仍无 review 行。
		t.Fatal("reviewer 的 review 静音不该被他人偏好影响")
	}
	h.verifyChain(h.ws)
}

func TestNotifyPrefValidation(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.SetNotifyPref(context.Background(), h.user, NotifyPrefInput{
		Kind: "nonsense", Enabled: false,
	}); err == nil {
		t.Fatal("未知 kind 必须显式拒绝")
	}
	// MISON-36 起 feishu 渠道已接通：开关可写（投递侧再按映射判定）；
	// email 仍未接通，保持"显式拒绝，不装样子"。
	if _, err := h.svc.SetNotifyPref(context.Background(), h.user, NotifyPrefInput{
		Channel: "feishu", Kind: domain.NotifyReview, Enabled: false,
	}); err != nil {
		t.Fatalf("飞书渠道已接通，开关必须可写: %v", err)
	}
	if _, err := h.svc.SetNotifyPref(context.Background(), h.user, NotifyPrefInput{
		Channel: "email", Kind: domain.NotifyKindAll, Enabled: true,
	}); err == nil {
		t.Fatal("未接通的 email 渠道开关必须显式拒绝，不装样子")
	}
	if _, err := h.svc.SetNotifyPref(context.Background(), h.user, NotifyPrefInput{
		Channel: "slack", Kind: domain.NotifyKindAll, Enabled: true,
	}); err == nil {
		t.Fatal("未知渠道必须拒绝")
	}
	// agent 调偏好：服务层再兜一道（Gate 层 actorsFor 已收口）。
	if _, err := h.svc.SetNotifyPref(context.Background(), h.agent1, NotifyPrefInput{
		Kind: domain.NotifyReview, Enabled: false,
	}); err == nil {
		t.Fatal("agent 不得读写人类收件箱偏好")
	}
	// ListInbox 对 agent 同样拒绝。
	if _, _, err := h.svc.ListInbox(context.Background(), h.agent1, nil, 50, 0); err == nil {
		t.Fatal("agent 不得读人类收件箱")
	}
}

func TestInboxCrossWorkspaceInvisible(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	iss := h.issue(h.user, "")
	h.reviewLoop(iss)
	// 同一 user id、另一 workspace：收件箱为空（行按 (workspace_id,user_id) 双限定）。
	rows, unread, err := h.svc.ListInbox(context.Background(), h.unknown, nil, 50, 0)
	if err != nil {
		t.Fatalf("list inbox (other ws): %v", err)
	}
	if len(rows) != 0 || unread != 0 {
		t.Fatalf("跨空间不可见被破坏: rows=%d unread=%d", len(rows), unread)
	}
	if err := h.svc.MarkInboxRead(context.Background(), h.unknown, h.firstKind("user-1", domain.NotifyReview).ID); err == nil {
		t.Fatal("跨空间的 read 必须按不存在处理")
	}
	// 本人本空间可见、可读。
	rows, unread, err = h.svc.ListInbox(context.Background(), h.user, nil, 50, 0)
	if err != nil {
		t.Fatalf("list inbox: %v", err)
	}
	if len(rows) == 0 || unread == 0 {
		t.Fatalf("本人应看到自己的通知: rows=%d unread=%d", len(rows), unread)
	}
	// read 幂等 + unread 过滤。
	id := rows[0].ID
	if err := h.svc.MarkInboxRead(context.Background(), h.user, id); err != nil {
		t.Fatalf("mark read: %v", err)
	}
	if err := h.svc.MarkInboxRead(context.Background(), h.user, id); err != nil {
		t.Fatalf("重复 mark read 应幂等: %v", err)
	}
	unreadOnly := &[]bool{true}[0]
	rowsU, countU, err := h.svc.ListInbox(context.Background(), h.user, unreadOnly, 50, 0)
	if err != nil {
		t.Fatalf("list unread: %v", err)
	}
	for _, n := range rowsU {
		if n.Read {
			t.Fatal("unread 过滤混进已读行")
		}
	}
	if countU != int64(len(rowsU)) {
		t.Fatalf("unread_count=%d 与过滤列表 %d 不一致", countU, len(rowsU))
	}
	updated, err := h.svc.MarkAllInboxRead(context.Background(), h.user)
	if err != nil {
		t.Fatalf("read-all: %v", err)
	}
	if updated != int64(len(rowsU)) {
		t.Fatalf("read-all 影响行数 = %d, want %d", updated, len(rowsU))
	}
	if again, err := h.svc.MarkAllInboxRead(context.Background(), h.user); err != nil || again != 0 {
		t.Fatalf("read-all 幂等: updated=%d err=%v", again, err)
	}
	if _, unread2, err := h.svc.ListInbox(context.Background(), h.user, nil, 50, 0); err != nil || unread2 != 0 {
		t.Fatalf("read-all 后仍有未读: unread=%d err=%v", unread2, err)
	}
	// 不存在/越权的 id 一律 404 语义（service 层错误码）。
	if err := h.svc.MarkInboxRead(context.Background(), h.user, "01NOTAREALID"); err == nil {
		t.Fatal("不存在 id 必须 404")
	}
}
