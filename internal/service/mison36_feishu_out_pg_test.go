package service

// MISON-36（M3-F）飞书回推 PG 集成验收（PG17）：
//   - 触发矩阵：run 进评审 / 评审打回(含 reason) / 阻塞(inquire 问题摘要) / 合并 /
//     issue 状态变更 / 预算告警各自产生预期的 chat 回推行与 user 私聊行；
//   - 未绑定 issue 不受影响（零 chat 行，站内投递如旧）；
//   - pref 生效矩阵（feishu 开/关 × 有/无映射）；无映射静默回落站内；
//   - 合并窗口：窗口内同 (目标,issue) 的多事件并成一条外呼；
//   - 有界重试：持续失败退避至上限落 failed 留痕，不再无限重试；
//   - 回推内容不含密钥/token 断言（app_secret、tenant_access_token 均不得出现在
//     任何外呼载荷；token 只在 Authorization 头）。
// 真实凭据不进测试与 CI：开放平台一律 httptest 假端点。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

const (
	m36AppID     = "cli_m36"
	m36AppSecret = "s-pass-m36test" // 假凭据带 *pass*test* 标记（CONTRIBUTING 密钥扫描口径）
	m36Token     = "t-fake-m36pass" // 假 token，同样只出现在响应，不进消息内容
	m36ChatID    = "oc_m36chat"
	m36ThreadID  = "om_m36thread"
)

type m36Captured struct {
	Path  string
	Query string
	Auth  string
	Body  map[string]any
	// Plain：body 中 content 字段（平台约定是"JSON 的字符串"），断言原文用。
	Plain string
}

type m36Platform struct {
	mu           sync.Mutex
	tokenHits    int
	sends        []m36Captured
	replies      []m36Captured
	tokenFail    bool
	messageFails int // 接下来 N 次 messages/reply 一律业务码失败
}

func (p *m36Platform) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			p.tokenHits++
			if p.tokenFail || body["app_id"] != m36AppID || body["app_secret"] != m36AppSecret {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 10003, "msg": "bad credential"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "ok", "tenant_access_token": m36Token, "expire": 7200,
			})
		case r.URL.Path == "/open-apis/im/v1/messages":
			p.record(w, &p.sends, r, body)
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") &&
			strings.HasSuffix(r.URL.Path, "/reply"):
			p.record(w, &p.replies, r, body)
		default:
			w.WriteHeader(404)
		}
	}
}

// record 记账并应答（调用方持锁）。
func (p *m36Platform) record(w http.ResponseWriter, dst *[]m36Captured, r *http.Request, body map[string]any) {
	if p.messageFails > 0 {
		p.messageFails--
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 230002, "msg": "fake refused"})
		return
	}
	c := m36Captured{Path: r.URL.Path, Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization"), Body: body}
	if raw, ok := c.Body["content"].(string); ok {
		c.Plain = raw
	}
	*dst = append(*dst, c)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": 0, "msg": "ok", "data": map[string]any{"message_id": "om_m36_sent"}})
}

func (p *m36Platform) counts() (sends, replies, tokens int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sends), len(p.replies), p.tokenHits
}

func (p *m36Platform) allTexts() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var sb strings.Builder
	for _, c := range append(append([]m36Captured{}, p.sends...), p.replies...) {
		sb.WriteString(c.Plain)
		sb.WriteString("\n")
	}
	return sb.String()
}

// m36Env 是一次测试的装配产物：接了假开放平台的 Service + 投递循环 + 假平台。
type m36Env struct {
	svc      *Service
	sender   *FeishuSender
	platform *m36Platform
	q        *sqlc.Queries
	env      *crypto.Envelope
}

func mison36Harness(t *testing.T, coalesce time.Duration) (*harness, *m36Env) {
	t.Helper()
	h := newHarness(t)
	p := &m36Platform{}
	srv := httptest.NewServer(p.handler())
	t.Cleanup(srv.Close)
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("D", 32)), 1)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(h.pool, h.appender(), Options{
		Verifier:             ciVerifier{accept: true},
		LeaseTTL:             45 * time.Second,
		Now:                  h.clock.Now,
		Secrets:              &EnvelopeSecrets{Env: env},
		FeishuBaseURL:        srv.URL,
		FeishuCoalesceWindow: coalesce,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.svc = svc
	return h, &m36Env{svc: svc, sender: NewFeishuSender(svc, SenderOptions{}), platform: p, q: h.q, env: env}
}

func (e *m36Env) seedIntegration(t *testing.T, h *harness, status string) {
	t.Helper()
	ctx := context.Background()
	secrets := &EnvelopeSecrets{Env: e.env}
	sid, err := secrets.SealScoped(ctx, e.q, h.ws, "integration:feishu", []byte(m36AppSecret), "integration")
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	cfg, _ := json.Marshal(map[string]any{"app_id": m36AppID})
	if _, err := e.q.UpsertIntegrationConfig(ctx, sqlc.UpsertIntegrationConfigParams{
		ID: ids.New(), WorkspaceID: h.ws, Provider: "feishu", Config: cfg,
		SecretRef: &sid, SignAlgo: "hmac-sha256", HeaderName: "x-signature", Status: status,
	}); err != nil {
		t.Fatalf("integration seed: %v", err)
	}
}

func (e *m36Env) bindIdentity(t *testing.T, h *harness, userID, externalID string) {
	t.Helper()
	// external_identity 有 (workspace,user) → membership 外键：先保证成员行（幂等）。
	if _, err := e.q.CreateMembership(context.Background(), sqlc.CreateMembershipParams{
		ID: ids.New(), WorkspaceID: h.ws, UserID: userID, Role: "member",
	}); err != nil && !isUniqueViolation(err) {
		t.Fatalf("membership %s: %v", userID, err)
	}
	if _, err := e.q.UpsertExternalIdentity(context.Background(), sqlc.UpsertExternalIdentityParams{
		ID: ids.New(), WorkspaceID: h.ws, Provider: "feishu",
		ExternalUserID: externalID, UserID: &userID,
	}); err != nil {
		t.Fatalf("identity: %v", err)
	}
}

func (e *m36Env) setPref(t *testing.T, h *harness, channel, kind string, enabled bool, userIDs ...string) {
	t.Helper()
	for _, uid := range userIDs {
		if _, err := e.q.UpsertUserNotifyPref(context.Background(), sqlc.UpsertUserNotifyPrefParams{
			WorkspaceID: h.ws, UserID: uid, Channel: channel, Kind: kind, Enabled: enabled,
		}); err != nil {
			t.Fatalf("pref: %v", err)
		}
	}
}

func (e *m36Env) bindIssue(t *testing.T, h *harness, issueID string) {
	t.Helper()
	thread := m36ThreadID
	if _, err := e.q.InsertChannelBinding(context.Background(), sqlc.InsertChannelBindingParams{
		ID: ids.New(), WorkspaceID: h.ws, Provider: "feishu", IssueID: issueID,
		ChatID: m36ChatID, ThreadID: &thread, Direction: "in",
	}); err != nil {
		t.Fatalf("binding: %v", err)
	}
}

// rows 读某 issue 的出站行（kind/target/state/thread）。
func m36Rows(t *testing.T, h *harness, issueID string) []map[string]any {
	t.Helper()
	rows, err := h.pool.Query(context.Background(),
		`SELECT kind, target_kind, state, thread_id, chat_id, user_id, snippet, attempts
		   FROM feishu_outbound WHERE ($1 = '' OR issue_id = $1) ORDER BY created_at, id`, issueID)
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var kind, target, state, thread, chat, uid, snippet string
		var attempts int
		if err := rows.Scan(&kind, &target, &state, &thread, &chat, &uid, &snippet, &attempts); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, map[string]any{"kind": kind, "target": target, "state": state,
			"thread": thread, "chat": chat, "user": uid, "snippet": snippet, "attempts": attempts})
	}
	return out
}

func countRows(rows []map[string]any, kind, target string) int {
	n := 0
	for _, r := range rows {
		if r["kind"] == kind && r["target"] == target {
			n++
		}
	}
	return n
}

func TestMison36TriggerMatrixAndDelivery(t *testing.T) {
	h, e := mison36Harness(t, time.Millisecond)
	e.seedIntegration(t, h, "active")
	e.bindIdentity(t, h, "user-1", "on_u1")
	e.setPref(t, h, "feishu", "*", true, "user-1")
	iss := h.issue(h.user, "")
	e.bindIssue(t, h, iss.ID)
	ctx := context.Background()

	// 事件一：进待评审（agent done 触发；受众含发起人 user-1）。
	run := h.reviewLoop(iss)
	rows := m36Rows(t, h, iss.ID)
	if countRows(rows, domain.NotifyReview, "chat") != 1 || countRows(rows, domain.NotifyReview, "user") != 1 {
		t.Fatalf("review rows = %+v, want 1 chat + 1 user", rows)
	}
	if settled, err := e.sender.PumpOnce(ctx); err != nil || settled != 2 {
		t.Fatalf("pump: settled=%d err=%v", settled, err)
	}
	sends, replies, _ := e.platform.counts()
	if sends != 1 || replies != 1 {
		t.Fatalf("外呼次数 sends=%d replies=%d, want 1/1（群回原话题 + 私聊各一条）", sends, replies)
	}
	if e.platform.replies[0].Path != "/open-apis/im/v1/messages/"+m36ThreadID+"/reply" {
		t.Fatalf("回推未落在原话题: %s", e.platform.replies[0].Path)
	}
	if e.platform.sends[0].Query != "receive_id_type=union_id" ||
		e.platform.sends[0].Body["receive_id"] != "on_u1" {
		t.Fatalf("私聊投递目标 = %+v %q", e.platform.sends[0].Body, e.platform.sends[0].Query)
	}
	body := e.platform.allTexts()
	if !strings.Contains(body, "待评审") || !strings.Contains(body, fmt.Sprintf("#%d", iss.Number)) {
		t.Fatalf("消息缺关键内容: %s", body)
	}
	if !strings.Contains(body, "待你处理") {
		t.Fatalf("待评审应发卡片: %s", body)
	}
	assertNoCredentials(t, e)

	// 事件二：评审打回（打回人 = 发起人 user-1 → 不给自己 DM，但群里必回推）。
	if _, err := e.svc.ReviewRun(ctx, h.user, run.ID, ReviewInput{
		Decision: "reject", Reason: "空表导出要给出友好提示",
	}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	rows = m36Rows(t, h, iss.ID)
	if countRows(rows, domain.NotifyRejected, "chat") != 1 {
		t.Fatalf("打回后应有一条 chat 回推: %+v", rows)
	}
	if countRows(rows, domain.NotifyRejected, "user") != 0 {
		t.Fatal("打回人不该有私聊行（受众不含 actor）")
	}
	if _, err := e.sender.PumpOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.platform.allTexts(), "空表导出要给出友好提示") {
		t.Fatal("打回 reason 必须进回推")
	}
	assertNoCredentials(t, e)

	// 事件三：inquire 阻塞 + 待确认问题摘要。
	epoch := h.toWorking(run.ID)
	if _, err := e.svc.TransitionRun(ctx, h.admin, run.ID,
		TransitionInput{To: domain.RunBlocked, Reason: "inquire_awaiting_human", CollabDriven: true}); err != nil {
		t.Fatalf("inquire block: %v", err)
	}
	// 问题原文进 issue_context（模拟 comment 路径 recordQuestionTx 的落库形状）。
	if _, err := h.pool.Exec(ctx, `UPDATE issue_context SET state =
		'{"v":1,"open_questions":[{"id":"q1","question":"金额换算取哪个口径？","status":"open","run_id":"`+run.ID+`"}]}'::jsonb
		WHERE workspace_id=$1 AND issue_id=$2`, h.ws, iss.ID); err != nil {
		t.Fatalf("seed question: %v", err)
	}
	rows = m36Rows(t, h, iss.ID)
	if countRows(rows, domain.NotifyBlocked, "chat") != 1 || countRows(rows, domain.NotifyBlocked, "user") != 1 {
		t.Fatalf("inquire 阻塞行: %+v", rows)
	}
	if _, err := e.sender.PumpOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.platform.allTexts(), "金额换算取哪个口径？") {
		t.Fatal("inquire 问题摘要必须进回推")
	}
	assertNoCredentials(t, e)

	// 事件四：合并完成（blocked -> queued -> working -> review -> approve 无 PR 直合）。
	if _, err := e.svc.TransitionRun(ctx, h.user, run.ID,
		TransitionInput{To: domain.RunQueued, Reason: "取门店挂牌价", Retryable: true}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	epoch = h.toWorking(run.ID)
	if _, err := h.done(h.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done: %v", err)
	}
	if _, err := e.svc.ReviewRun(ctx, h.admin, run.ID, ReviewInput{
		Decision: "approve", Reason: "口径已统一",
	}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	rows = m36Rows(t, h, iss.ID)
	if countRows(rows, domain.NotifyMerged, "chat") != 1 {
		t.Fatalf("merged 回推行: %+v", rows)
	}
	if _, err := e.sender.PumpOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.platform.allTexts(), "已合并完成") {
		t.Fatal("merged 文案缺失")
	}

	// 事件五：issue 状态变更（仅回推，无站内通知渠道）。
	// 取一个当前状态之外的默认状态 key。
	var nextStatus string
	if err := h.pool.QueryRow(ctx,
		`SELECT key FROM issue_status WHERE workspace_id=$1 AND key <> $2 AND category='unstarted' LIMIT 1`,
		h.ws, iss.Status).Scan(&nextStatus); err != nil {
		t.Fatalf("pick status: %v", err)
	}
	if _, err := e.svc.SetIssueStatus(ctx, h.user, iss.ID, nextStatus, "重排优先级"); err != nil {
		t.Fatalf("status: %v", err)
	}
	rows = m36Rows(t, h, iss.ID)
	if countRows(rows, "status", "chat") != 1 {
		t.Fatalf("状态变更回推行: %+v", rows)
	}
	if _, err := e.sender.PumpOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.platform.allTexts(), "状态变更") {
		t.Fatal("状态变更文案缺失")
	}
	assertNoCredentials(t, e)

	// 全部行终态 sent；重投不会再次外呼。
	for _, r := range m36Rows(t, h, iss.ID) {
		if r["state"] != "sent" {
			t.Fatalf("行未全部 sent: %+v", r)
		}
	}
	beforeSends, beforeReplies, beforeTokens := e.platform.counts()
	if settled, err := e.sender.PumpOnce(ctx); err != nil || settled != 0 {
		t.Fatalf("空队列再泵: settled=%d err=%v", settled, err)
	}
	if s, r, tk := e.platform.counts(); s != beforeSends || r != beforeReplies || tk != beforeTokens {
		t.Fatal("已结算行不得重复外呼")
	}
}

// TestMison36UnboundIssueUnaffected 钉死：无 direction='in' 绑定的 issue 不产生
// chat 回推行；其站内通知与私聊提醒路径不受影响。
func TestMison36UnboundIssueUnaffected(t *testing.T) {
	h, e := mison36Harness(t, time.Millisecond)
	e.seedIntegration(t, h, "active")
	e.bindIdentity(t, h, "user-1", "on_u1")
	e.setPref(t, h, "feishu", "*", true, "user-1")
	iss := h.issue(h.user, "") // 未绑群
	h.reviewLoop(iss)
	rows := m36Rows(t, h, iss.ID)
	if countRows(rows, domain.NotifyReview, "chat") != 0 {
		t.Fatalf("未绑定 issue 不应有 chat 行: %+v", rows)
	}
	if countRows(rows, domain.NotifyReview, "user") != 1 {
		t.Fatalf("私聊提醒与绑定无关，应仍有一行: %+v", rows)
	}
	if _, err := e.sender.PumpOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	sends, replies, _ := e.platform.counts()
	if sends != 1 || replies != 0 {
		t.Fatalf("只应发一条私聊: sends=%d replies=%d", sends, replies)
	}
}

// TestMison36PrefMatrix 钉死投递判定矩阵：feishu 开/关 × 有/无映射 × 精确 kind/通配。
func TestMison36PrefMatrix(t *testing.T) {
	h, e := mison36Harness(t, time.Millisecond)
	e.seedIntegration(t, h, "active")
	proj := h.project()
	// 三个收件人（发起人 user-1 + 项目成员们）。
	onMapped := h.seedUser("u-on-mapped")
	onUnmapped := h.seedUser("u-on-unmapped")
	offMapped := h.seedUser("u-off-mapped")
	for _, uid := range []string{onMapped.ActorID, onUnmapped.ActorID, offMapped.ActorID} {
		if _, _, err := e.svc.AddProjectMember(context.Background(), h.user, proj.ID, "user", uid, "member"); err != nil {
			t.Fatalf("member: %v", err)
		}
	}
	e.setPref(t, h, "feishu", "*", true, onMapped.ActorID, onUnmapped.ActorID) // offMapped 不开
	e.bindIdentity(t, h, onMapped.ActorID, "on_b")
	e.bindIdentity(t, h, offMapped.ActorID, "on_c")

	iss := h.issue(h.user, proj.ID) // 发起人 user-1 无 pref 无映射
	h.reviewLoop(iss)
	rows := m36Rows(t, h, iss.ID)
	if countRows(rows, domain.NotifyReview, "user") != 1 {
		t.Fatalf("只应给『开启且有映射』的 u-on-mapped 投一行: %+v", rows)
	}
	for _, r := range rows {
		if r["target"] == "user" && r["user"] != onMapped.ActorID {
			t.Fatalf("私聊行投给了错误的收件人: %+v", r)
		}
	}
}

// TestMison36MergeWindow 钉死：合并窗口内同 (目标,issue) 的多事件并成一条外呼。
func TestMison36MergeWindow(t *testing.T) {
	h, e := mison36Harness(t, 2*time.Second)
	e.seedIntegration(t, h, "active")
	e.setPref(t, h, "feishu", "*", true, "user-1")
	iss := h.issue(h.user, "")
	e.bindIssue(t, h, iss.ID)
	ctx := context.Background()
	h.reviewLoop(iss)
	var nextStatus string
	if err := h.pool.QueryRow(ctx,
		`SELECT key FROM issue_status WHERE workspace_id=$1 AND key <> $2 AND category='unstarted' LIMIT 1`,
		h.ws, iss.Status).Scan(&nextStatus); err != nil {
		t.Fatalf("pick status: %v", err)
	}
	if _, err := e.svc.SetIssueStatus(ctx, h.user, iss.ID, nextStatus, ""); err != nil {
		t.Fatal(err)
	}
	// 窗口未到期：泵不动。
	if settled, err := e.sender.PumpOnce(ctx); err != nil || settled != 0 {
		t.Fatalf("窗口内不应投递: settled=%d err=%v", settled, err)
	}
	time.Sleep(2500 * time.Millisecond)
	// 结算行数 = 2 条 chat 行（review+status 并成一条群消息）。
	if settled, err := e.sender.PumpOnce(ctx); err != nil || settled != 2 {
		t.Fatalf("到点应一次结算两行: settled=%d err=%v", settled, err)
	}
	sends, replies, _ := e.platform.counts()
	if replies != 1 || sends != 0 {
		t.Fatalf("两事件应并为一条群消息, replies=%d sends=%d", replies, sends)
	}
	if !strings.Contains(e.platform.allTexts(), "2 条更新合并") {
		t.Fatalf("合并提示缺失: %s", e.platform.allTexts())
	}
}

// TestMison36RetryCap 钉死：持续失败按上限退避重试后落 failed 留痕，绝不无限重试。
func TestMison36RetryCap(t *testing.T) {
	h, e := mison36Harness(t, time.Millisecond)
	e.seedIntegration(t, h, "active")
	e.platform.tokenFail = true // 每轮取 token 即失败
	iss := h.issue(h.user, "")
	e.bindIssue(t, h, iss.ID)
	h.reviewLoop(iss)
	ctx := context.Background()
	for round := 1; round <= 10; round++ {
		if _, err := h.pool.Exec(ctx, `UPDATE feishu_outbound SET available_at = now() - interval '1 second'
			WHERE state = 'pending'`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.sender.PumpOnce(ctx); err != nil {
			t.Fatal(err)
		}
		rows := m36Rows(t, h, iss.ID)
		if rows[0]["state"] == "failed" {
			if rows[0]["attempts"].(int) < 5 {
				t.Fatalf("过早 failed: %+v", rows[0])
			}
			// failed 后不再被认领、不再取 token。
			_, _, tokensBefore := e.platform.counts()
			if settled, err := e.sender.PumpOnce(ctx); err != nil || settled != 0 {
				t.Fatalf("failed 后仍被泵: %d %v", settled, err)
			}
			if _, _, tk := e.platform.counts(); tk != tokensBefore {
				t.Fatal("failed 行不得再触发外呼")
			}
			return
		}
	}
	t.Fatal("10 轮内未落 failed，重试没有上限？")
}

// TestMison36BudgetFeishuDM 钉死预算告警走同一条 pref 判定并投出。
func TestMison36BudgetFeishuDM(t *testing.T) {
	h, e := mison36Harness(t, time.Millisecond)
	e.seedIntegration(t, h, "active")
	// 预算受众 = workspace owner/admin：先按角色入册，再补身份映射。
	for _, m := range []struct{ id, role string }{{"user-1", "owner"}, {"user-admin", "admin"}} {
		if _, err := e.q.CreateMembership(context.Background(), sqlc.CreateMembershipParams{
			ID: ids.New(), WorkspaceID: h.ws, UserID: m.id, Role: m.role,
		}); err != nil && !isUniqueViolation(err) {
			t.Fatalf("membership %s: %v", m.id, err)
		}
	}
	e.bindIdentity(t, h, "user-1", "on_u1")
	e.setPref(t, h, "feishu", "*", true, "user-1")
	ctx := context.Background()
	if _, err := e.svc.SetBudget(ctx, h.user, BudgetInput{
		Scope: "workspace", LimitMicrousd: 1000, WarnPct: 80,
	}); err != nil {
		t.Fatalf("budget: %v", err)
	}
	iss := h.issue(h.user, "")
	run, epoch := h.startWorkingRun(iss.ID, "agent-1")
	if !h.reportUsage(run, epoch, 2, 900) {
		t.Fatal("usage not applied")
	}
	// 预算行不带 issue 归属：按全表读。
	rows := m36Rows(t, h, "")
	found := 0
	for _, r := range rows {
		if r["kind"] == domain.NotifyBudgetWarn && r["target"] == "user" && r["user"] == "user-1" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("预算飞书私聊行 = %d, want 1: %+v", found, rows)
	}
	if _, err := e.sender.PumpOnce(ctx); err != nil {
		t.Fatal(err)
	}
	text := e.platform.allTexts()
	if !strings.Contains(text, "预算预警") || !strings.Contains(text, "900") {
		t.Fatalf("预算文案: %s", text)
	}
	assertNoCredentials(t, e)
}

// TestMison36NotifyPrefChannelGuard 钉死 SetNotifyPref 的真实渠道判定：
// inapp/feishu 可写，email 诚实拒绝，未知渠道拒绝；旧守卫文案不再存在。
func TestMison36NotifyPrefChannelGuard(t *testing.T) {
	h, _ := mison36Harness(t, time.Millisecond)
	ctx := context.Background()
	if _, err := h.svc.SetNotifyPref(ctx, h.user, NotifyPrefInput{
		Channel: "feishu", Kind: domain.NotifyReview, Enabled: true,
	}); err != nil {
		t.Fatalf("feishu 渠道必须可开: %v", err)
	}
	if _, err := h.svc.SetNotifyPref(ctx, h.user, NotifyPrefInput{
		Channel: "feishu", Kind: domain.NotifyReview, Enabled: false,
	}); err != nil {
		t.Fatalf("feishu 渠道必须可关: %v", err)
	}
	if _, err := h.svc.SetNotifyPref(ctx, h.user, NotifyPrefInput{
		Channel: "email", Kind: "*", Enabled: true,
	}); err == nil {
		t.Fatal("email 未接通必须显式拒绝")
	} else if e, ok := err.(*Error); !ok || e.Code != "channel_not_available" {
		t.Fatalf("email 拒绝码 = %v", err)
	}
	if _, err := h.svc.SetNotifyPref(ctx, h.user, NotifyPrefInput{
		Channel: "telegram", Kind: "*", Enabled: true,
	}); err == nil {
		t.Fatal("未知渠道必须拒绝")
	} else if e, ok := err.(*Error); !ok || e.Code != "unknown_channel" {
		t.Fatalf("未知渠道码 = %v", err)
	}
}

// TestMison36InactiveIntegrationHoldsQueue 集成非 active 时不认领不发送：
// 行保持 pending（不误烧重试预算），配置恢复后自然投出。
func TestMison36InactiveIntegrationHoldsQueue(t *testing.T) {
	h, e := mison36Harness(t, time.Millisecond)
	e.seedIntegration(t, h, "unverified")
	e.bindIdentity(t, h, "user-1", "on_u1")
	e.setPref(t, h, "feishu", "*", true, "user-1")
	iss := h.issue(h.user, "")
	h.reviewLoop(iss)
	ctx := context.Background()
	if settled, err := e.sender.PumpOnce(ctx); err != nil || settled != 0 {
		t.Fatalf("未激活集成不得泵出: %d %v", settled, err)
	}
	rows := m36Rows(t, h, iss.ID)
	for _, r := range rows {
		if r["state"] != "pending" {
			t.Fatalf("未激活时应保持 pending: %+v", r)
		}
	}
	if _, err := h.pool.Exec(ctx, `UPDATE integration SET status='active' WHERE workspace_id=$1 AND provider='feishu'`,
		h.ws); err != nil {
		t.Fatal(err)
	}
	if settled, err := e.sender.PumpOnce(ctx); err != nil || settled != 1 {
		t.Fatalf("恢复后应投出: %d %v", settled, err)
	}
}

// assertNoCredentials 断言所有已捕获外呼载荷都不含应用密钥与 token（内容不含密钥/敏感字段）。
func assertNoCredentials(t *testing.T, e *m36Env) {
	t.Helper()
	all := e.platform.allTexts()
	if strings.Contains(all, m36AppSecret) || strings.Contains(all, m36Token) {
		t.Fatalf("出站内容含凭据: %s", all)
	}
	e.platform.mu.Lock()
	defer e.platform.mu.Unlock()
	for _, c := range append(append([]m36Captured{}, e.platform.sends...), e.platform.replies...) {
		if !strings.HasPrefix(c.Auth, "Bearer ") {
			t.Fatalf("token 未走 Authorization 头: %q", c.Auth)
		}
		if strings.Contains(c.Path, m36Token) || strings.Contains(c.Query, m36Token) ||
			strings.Contains(c.Path, m36AppSecret) {
			t.Fatal("凭据不得进 URL")
		}
	}
}
