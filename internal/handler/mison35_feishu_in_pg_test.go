package handler_test

// MISON-35（M3-E）飞书入站的集成验收（PG17）：
//   - 集成配置端点：PUT/GET 脱敏（app_secret 任何出口不回显）、仅 admin（member 403）、
//     轮换后清验证态、密钥以 scope=integration 落 secret 信封（轮换保行身份）；
//   - 连通性自检：假开放平台三连（tenant token 用到解密后的 secret / bot 信息回写
//     bot_open_id / 长连接 endpoint 可达）后置 active + verified_at；失败步骤 422；
//   - WS 规范化事件进同一条三要件管道：未绑定 → pending_claim；认领闭环（MISON-32
//     API）后 → 建 issue（source=im、originator=映射用户、标题取首行、挂绑定项目）
//     并落 channel_binding(in, thread_id=message_id)；
//   - 幂等双保险：同 event_id 重放 duplicate；不同 event_id 同 message_id 也 duplicate
//     且不重复建单（0015 部分唯一索引 + 先查后插）；
//   - 三条拒绝路径各 1 用例并断言事件脊柱：伪造签名(HTTP 401)/未知类型(丢弃)/
//     未绑定身份(挂起)；机器人自发消息防自激；未绑定群丢弃；
//   - HTTP 端点路径与长连接共享去重（同一 dedup 表，跨模式重放可见）；
//   - 指标：superade_inbound_callbacks_total{provider="feishu"} 分判定入账；
//     事件脊柱链自洽。
// 真实凭据不进测试与 CI：开放平台一律 httptest 假端点。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/handler"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/integration/feishu"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/migrations"
)

type fixtureFeishu struct {
	*fixture
	domain   *service.Service
	platform *fakeOpenPlatform
}

// fakeOpenPlatform 扮演飞书开放平台三个端点（入站半边用到的全部外呼）。
type fakeOpenPlatform struct {
	t            *testing.T
	appID        string
	expectSecret string
	tokenChecks  int
	botChecks    int
	endpointHits int
}

func (p *fakeOpenPlatform) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			var in struct {
				AppID     string `json:"app_id"`
				AppSecret string `json:"app_secret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.AppID != p.appID || in.AppSecret != p.expectSecret {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 10003, "msg": "invalid app credential"})
				return
			}
			p.tokenChecks++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok", "tenant_access_token": "t-fake-pass", "expire": 7200})
		case "/open-apis/bot/v3/info":
			if !strings.Contains(r.Header.Get("Authorization"), "t-fake-pass") {
				p.t.Errorf("bot info called without bearer token")
			}
			p.botChecks++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "bot": map[string]any{
				"open_id": "ou_bot_verified", "app_name": "SuperADE助手", "activate_status": 2,
			}})
		case "/callback/ws/endpoint":
			var in struct {
				AppID     string `json:"AppID"`
				AppSecret string `json:"AppSecret"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.AppID != p.appID || in.AppSecret != p.expectSecret {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 514, "msg": "auth failed"})
				return
			}
			p.endpointHits++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"URL": "wss://msg-fake.example/ws?service_id=1&access_key=fake",
			}})
		default:
			w.WriteHeader(404)
		}
	}
}

func newFixtureFeishu(t *testing.T) *fixtureFeishu {
	t.Helper()
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	schema := fmt.Sprintf("m35test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool, migrations.Dir(), ".", true); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		c2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel2()
		_, _ = admin.Exec(c2, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		admin.Close(c2)
	})

	iss, err := identity.NewTokenIssuer([]byte(strings.Repeat("J", 32)))
	if err != nil {
		t.Fatal(err)
	}
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("D", 32)), 1)
	if err != nil {
		t.Fatal(err)
	}
	m := observability.NewMetrics()
	chain := &audit.Appender{Key: []byte(strings.Repeat("C", 32)), OnAppend: m.ObserveAuditAppend}
	idsvc, err := identity.NewService(identity.Deps{Pool: pool, Issuer: iss, Envelope: env, Chain: chain})
	if err != nil {
		t.Fatal(err)
	}
	gate := authz.RBAC{}
	ov, err := service.NewOverride(pool, gate, chain)
	if err != nil {
		t.Fatal(err)
	}
	platform := &fakeOpenPlatform{t: t, appID: "cli_m35"}
	apiSrv := httptest.NewServer(platform.handler())
	t.Cleanup(apiSrv.Close)
	domain, err := service.New(pool, chain, service.Options{
		Steer:         handler.NewDaemonHub(nil),
		Secrets:       &service.EnvelopeSecrets{Env: env},
		Metrics:       m,
		FeishuBaseURL: apiSrv.URL, // 假开放平台域名（部署形态经 SUPERADE_FEISHU_BASE_URL 注入）
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := handler.New(handler.Deps{Identity: idsvc, Issuer: iss, Gate: gate, Override: ov, Domain: domain, Metrics: m})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(observability.Wrap(mux, m))
	t.Cleanup(srv.Close)
	base := &fixture{t: t, srv: srv, pool: pool, iss: iss, chain: chain, q: sqlc.New(pool), h: h, metrics: m}
	return &fixtureFeishu{fixture: base, domain: domain, platform: platform}
}

func (f *fixtureFeishu) integrationID(wsID string) string {
	f.t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT id FROM integration WHERE workspace_id=$1 AND provider='feishu'`, wsID).Scan(&id); err != nil {
		f.t.Fatalf("integration id: %v", err)
	}
	return id
}

// feishuMessageEvent 构造一条已规范化的长连接消息事件（feishu 客户端出口形状）。
func feishuMessageEvent(eventID, messageID, unionID, openID, senderType, chatID, chatType, text string, mentionBot bool) feishu.Event {
	ev := feishu.Event{
		EventID: eventID, EventType: "im.message.receive_v1", AppID: "cli_m35",
		Sender: feishu.Sender{UnionID: unionID, OpenID: openID, SenderType: senderType},
	}
	ev.Message = feishu.Message{
		MessageID: messageID, ChatID: chatID, ChatType: chatType, Type: "text", Text: text,
	}
	if mentionBot {
		ev.Message.MentionOpenIDs = []string{"ou_bot_verified"}
		ev.Message.MentionsNonEmployee = true
	}
	return ev
}

func httpFeishuSign(secret, ts, body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "." + body))
	return hex.EncodeToString(m.Sum(nil))
}

func (f *fixtureFeishu) rawInbound(body string, headers map[string]string) envResp {
	f.t.Helper()
	req, err := http.NewRequest("POST", f.srv.URL+"/api/v1/integrations/feishu/events", strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var flat map[string]any
	if json.Unmarshal(raw, &flat) != nil {
		flat = map[string]any{}
	}
	if d, ok := flat["data"].(map[string]any); ok && d != nil {
		return envResp{Status: resp.StatusCode, Data: d}
	}
	return envResp{Status: resp.StatusCode, Data: flat}
}

func (f *fixtureFeishu) auditVerbs(wsID string) map[string]int {
	f.t.Helper()
	events, err := f.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 500})
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]int{}
	for _, e := range events {
		out[e.Verb]++
	}
	return out
}

// spineReasons 按事件脊柱统计某动词下 payload.reason 的出现次数（评审要求：
// 拒绝路径不只断言判定，还要断言"为什么被拒"落进了链上记录）。
func (f *fixtureFeishu) spineReasons(wsID, verb string) map[string]int {
	f.t.Helper()
	events, err := f.q.ListAuditEvents(context.Background(), sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 500})
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]int{}
	for _, e := range events {
		if e.Verb != verb {
			continue
		}
		var p struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		r := p.Reason
		if r == "" && e.Reason != nil {
			r = *e.Reason
		}
		if r != "" {
			out[r]++
		}
	}
	return out
}

func (f *fixtureFeishu) mustSpineReason(wsID, verb, reason string) {
	f.t.Helper()
	if f.spineReasons(wsID, verb)[reason] == 0 {
		f.t.Fatalf("spine %s missing reason=%q: %v", verb, reason, f.spineReasons(wsID, verb))
	}
}

// inboundFeishuLabels 汇总 provider=feishu 的入站指标标签计数。
func inboundFeishuLabels(t *testing.T, m *observability.Metrics) map[string]int {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, mf := range mfs {
		if mf.GetName() != "superade_inbound_callbacks_total" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			var provider, verdict string
			for _, l := range metric.GetLabel() {
				switch l.GetName() {
				case "provider":
					provider = l.GetValue()
				case "verdict":
					verdict = l.GetValue()
				}
			}
			if provider == "feishu" {
				out[verdict] += int(metric.GetCounter().GetValue())
			}
		}
	}
	return out
}

func derefStrS(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func jsonFor35(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestMison35FeishuInbound(t *testing.T) {
	f := newFixtureFeishu(t)
	ctx := context.Background()
	owner, _, wsID := f.bootstrap("owner@m35.cn", "m35-ws")

	// 空间成员（建单身份映射目标）。
	memberTok := f.inviteAndLogin(owner, wsID, "carol@m35.cn", "member")
	var carolID string
	r := f.call("GET", "/api/v1/auth/me", memberTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if u, ok := r.Data["user"].(map[string]any); ok {
		carolID, _ = u["id"].(string)
	}
	if carolID == "" {
		t.Fatal("carol user id missing")
	}

	// 绑定项目。
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO project (id, workspace_id, name, slug) VALUES ('prj_m35',$1,'门店系统','m35-store')`, wsID); err != nil {
		t.Fatal(err)
	}

	// (1) 鉴权面：未配置 GET -> 404；member PUT -> 403（仅 workspace admin，issue 口径）。
	f.mustStatus(f.call("GET", "/api/v1/integrations/feishu", owner, wsID, nil), http.StatusNotFound)
	if st := f.call("PUT", "/api/v1/integrations/feishu", memberTok, wsID, map[string]any{"app_id": "cli_x"}).Status; st != http.StatusForbidden {
		t.Fatalf("member PUT = %d, want 403", st)
	}

	// (2) PUT 配置：密钥信封落库、状态 unverified、GET 全程脱敏。
	const secret1 = "fs-secret1-test-pass"
	put := f.call("PUT", "/api/v1/integrations/feishu", owner, wsID, map[string]any{
		"app_id": "cli_m35", "app_secret": secret1,
		"chat_bindings": []map[string]any{{"chat_id": "oc_dev", "project_id": "prj_m35"}},
	})
	f.mustStatus(put, http.StatusOK)
	if put.Data["status"] != "unverified" || put.Data["secret_configured"] != true {
		t.Fatalf("put view = %+v", put.Data)
	}
	if strings.Contains(jsonFor35(t, put.Data), secret1) {
		t.Fatal("app_secret leaked in PUT view")
	}
	got := f.call("GET", "/api/v1/integrations/feishu", owner, wsID, nil)
	f.mustStatus(got, http.StatusOK)
	if strings.Contains(jsonFor35(t, got.Data), secret1) {
		t.Fatal("app_secret leaked in GET view")
	}
	if got.Data["app_id"] != "cli_m35" {
		t.Fatalf("view = %+v", got.Data)
	}
	var scope string
	if err := f.pool.QueryRow(ctx,
		`SELECT scope FROM secret WHERE workspace_id=$1 AND name='integration:feishu'`, wsID).Scan(&scope); err != nil {
		t.Fatalf("secret row: %v", err)
	}
	if scope != "integration" {
		t.Fatalf("secret scope = %q, want integration", scope)
	}

	// (3) 自检失败：假平台拒绝凭据 -> 422 带失败步骤，仍 unverified。
	f.platform.expectSecret = "wrong-pass-test"
	bad := f.call("POST", "/api/v1/integrations/feishu/verify", owner, wsID, nil)
	if bad.Status != http.StatusUnprocessableEntity {
		t.Fatalf("verify with bad platform = %d (err=%+v)", bad.Status, bad.Err)
	}
	if st := f.call("GET", "/api/v1/integrations/feishu", owner, wsID, nil).Data["status"]; st != "unverified" {
		t.Fatalf("status after failed verify = %v", st)
	}

	// (4) 自检成功 -> active + verified_at + bot_open_id 回写（三步都真实外呼）。
	f.platform.expectSecret = secret1
	okRes := f.call("POST", "/api/v1/integrations/feishu/verify", owner, wsID, nil)
	f.mustStatus(okRes, http.StatusOK)
	if okRes.Data["status"] != "active" || okRes.Data["longconn"] != true || okRes.Data["bot_open_id"] != "ou_bot_verified" {
		t.Fatalf("verify = %+v", okRes.Data)
	}
	view := f.call("GET", "/api/v1/integrations/feishu", owner, wsID, nil)
	if view.Data["status"] != "active" || view.Data["verified_at"] == nil || view.Data["verified_at"] == "" {
		t.Fatalf("get after verify = %+v", view.Data)
	}
	if view.Data["bot_open_id"] != "ou_bot_verified" {
		t.Fatalf("bot_open_id not persisted: %+v", view.Data)
	}
	if f.platform.tokenChecks == 0 || f.platform.botChecks == 0 || f.platform.endpointHits == 0 {
		t.Fatalf("verify must call all three endpoints: tokens=%d bots=%d endpoints=%d",
			f.platform.tokenChecks, f.platform.botChecks, f.platform.endpointHits)
	}

	integrationID := f.integrationID(wsID)

	// (5) 未绑定身份 -> pending_claim，不建单（拒绝路径三）。
	evUnbound := feishuMessageEvent("se_evt_unbound", "om_msg_100", "on_carol", "ou_carol", "user", "oc_dev", "group", "帮我修下收银机", true)
	res, err := f.domain.IngestFeishuEvent(ctx, integrationID, evUnbound)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "pending_claim" || res.IssueID != "" {
		t.Fatalf("unbound ingest = %+v", res)
	}
	var claimID string
	if err := f.pool.QueryRow(ctx,
		`SELECT id FROM pending_claim WHERE workspace_id=$1 AND provider='feishu' AND external_user_id='on_carol'`, wsID).Scan(&claimID); err != nil {
		t.Fatalf("pending_claim row: %v", err)
	}

	// (6) 走 MISON-32 API 认领闭环，再以新 event 投同消息 -> 建 issue。
	cl := f.call("POST", "/api/v1/pending-claims/"+claimID+"/claim", owner, wsID, map[string]any{"user_id": carolID})
	f.mustStatus(cl, http.StatusOK)

	evBound := feishuMessageEvent("se_evt_bound", "om_msg_100", "on_carol", "ou_carol", "user", "oc_dev", "group", "帮我修下收银机\n补充：秤也打不出小票", true)
	res, err = f.domain.IngestFeishuEvent(ctx, integrationID, evBound)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != "accept" || res.IssueID == "" {
		t.Fatalf("bound ingest = %+v", res)
	}
	iss, err := f.q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: res.IssueID})
	if err != nil {
		t.Fatal(err)
	}
	if iss.Source != "im" || derefStrS(iss.OriginatorUserID) != carolID || derefStrS(iss.ProjectID) != "prj_m35" {
		t.Fatalf("issue = %+v", iss)
	}
	if iss.Title != "帮我修下收银机" {
		t.Fatalf("title = %q", iss.Title)
	}
	if !strings.Contains(iss.Description, "收银机") || !strings.Contains(iss.Description, "om_msg_100") {
		t.Fatalf("description = %q", iss.Description)
	}
	var bindThread, bindDir string
	if err := f.pool.QueryRow(ctx,
		`SELECT thread_id, direction FROM channel_binding WHERE workspace_id=$1 AND issue_id=$2 AND provider='feishu'`,
		wsID, iss.ID).Scan(&bindThread, &bindDir); err != nil {
		t.Fatalf("channel_binding row: %v", err)
	}
	if bindThread != "om_msg_100" || bindDir != "in" {
		t.Fatalf("binding = (%q,%q)", bindThread, bindDir)
	}

	// (7) 幂等一：同 event_id 重放 -> duplicate。
	replaySame, err := f.domain.IngestFeishuEvent(ctx, integrationID, evBound)
	if err != nil {
		t.Fatal(err)
	}
	if replaySame.Verdict != "duplicate" {
		t.Fatalf("same-event replay = %+v", replaySame)
	}

	// (8) 幂等二：不同 event_id、同 message_id -> duplicate 且不新建 issue。
	replayMsg := feishuMessageEvent("se_evt_newid", "om_msg_100", "on_carol", "ou_carol", "user", "oc_dev", "group", "帮我修下收银机", true)
	again, err := f.domain.IngestFeishuEvent(ctx, integrationID, replayMsg)
	if err != nil {
		t.Fatal(err)
	}
	if again.Verdict != "duplicate" {
		t.Fatalf("same-message replay = %+v", again)
	}
	var issueCount int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM issue WHERE workspace_id=$1 AND source='im'`, wsID).Scan(&issueCount); err != nil {
		t.Fatal(err)
	}
	if issueCount != 1 {
		t.Fatalf("im issues after replays = %d, want 1", issueCount)
	}

	// (9) 未绑定群 -> dropped + 脊柱。
	if _, err := f.domain.IngestFeishuEvent(ctx, integrationID,
		feishuMessageEvent("se_evt_otherchat", "om_msg_101", "on_carol", "ou_carol", "user", "oc_other", "group", "闲聊", true)); err != nil {
		t.Fatal(err)
	}
	verbs := f.auditVerbs(wsID)
	if verbs["inbound.dropped"] == 0 {
		t.Fatalf("audit spine missing inbound.dropped: %v", verbs)
	}
	f.mustSpineReason(wsID, "inbound.dropped", "chat_not_bound")

	// (10) 未知事件类型 -> 丢弃并记脊柱（拒绝路径二）。
	unknown := feishu.Event{EventID: "se_evt_unknown", EventType: "application.bot.menu_v6"}
	ur, err := f.domain.IngestFeishuEvent(ctx, integrationID, unknown)
	if err != nil {
		t.Fatal(err)
	}
	if ur.Verdict != "dropped" {
		t.Fatalf("unknown event verdict = %+v", ur)
	}
	f.mustSpineReason(wsID, "inbound.dropped", "event_not_allowlisted")

	// (11) 机器人自发消息 -> dropped（防回推链路自激）。
	botSelf := feishuMessageEvent("se_evt_botself", "om_msg_102", "", "ou_bot_verified", "app", "oc_dev", "group", "已完成：收银机", false)
	br, err := f.domain.IngestFeishuEvent(ctx, integrationID, botSelf)
	if err != nil {
		t.Fatal(err)
	}
	if br.Verdict != "dropped" {
		t.Fatalf("bot self verdict = %+v", br)
	}
	f.mustSpineReason(wsID, "inbound.dropped", "sender_is_bot")

	// (11b) 已绑定群但未 @机器人 -> dropped(bot_not_mentioned)（防把群闲聊灌成 issue）。
	if nm, err := f.domain.IngestFeishuEvent(ctx, integrationID,
		feishuMessageEvent("se_evt_noment", "om_msg_109", "on_carol", "ou_carol", "user", "oc_dev", "group", "今天中午吃什么", false)); err != nil || nm.Verdict != "dropped" {
		t.Fatalf("no-mention ingest = %+v err=%v", nm, err)
	}
	f.mustSpineReason(wsID, "inbound.dropped", "bot_not_mentioned")

	// (11c) 真人 sender 但无任何外部 id（machine 态过了 allowlist）-> identity_unbound：
	// 建单必须落在可回溯的 bound 身份上，匿名来源绝不产单。
	if au, err := f.domain.IngestFeishuEvent(ctx, integrationID,
		feishuMessageEvent("se_evt_anon", "om_msg_110", "", "", "visitor", "oc_dev", "group", "匿名求助", true)); err != nil || au.Verdict != "dropped" {
		t.Fatalf("identity_unbound ingest = %+v err=%v", au, err)
	}
	f.mustSpineReason(wsID, "inbound.dropped", "identity_unbound")

	// (11d) 帧内 app_id 与集成配置不符 -> reject + inbound.reject 留痕。
	appMismatch := feishuMessageEvent("se_evt_appid", "om_msg_111", "on_carol", "ou_carol", "user", "oc_dev", "group", "换壳攻击", true)
	appMismatch.AppID = "cli_evil"
	am, err := f.domain.IngestFeishuEvent(ctx, integrationID, appMismatch)
	if err != nil || am.Verdict != "reject" {
		t.Fatalf("app_id mismatch = %+v err=%v", am, err)
	}
	f.mustSpineReason(wsID, "inbound.reject", "app_id_mismatch")

	// (11e) 无 event_id 的事件按 message_id 回落去重：同一消息两次投递只消费一次。
	noID1 := feishuMessageEvent("", "om_msg_112", "on_carol", "ou_carol", "user", "oc_dev", "group", "没有 event_id 的消息", true)
	ni, err := f.domain.IngestFeishuEvent(ctx, integrationID, noID1)
	if err != nil || ni.Verdict != "accept" || ni.IssueID == "" {
		t.Fatalf("empty event_id ingest = %+v err=%v", ni, err)
	}
	var dedupHit int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM external_event_dedup WHERE workspace_id=$1 AND provider='feishu' AND external_event_id='msg:om_msg_112'`, wsID).Scan(&dedupHit); err != nil {
		t.Fatal(err)
	}
	if dedupHit != 1 {
		t.Fatalf("msg: fallback dedup row = %d, want 1", dedupHit)
	}
	noID2 := feishuMessageEvent("", "om_msg_112", "on_carol", "ou_carol", "user", "oc_dev", "group", "没有 event_id 的消息", true)
	if nr, err := f.domain.IngestFeishuEvent(ctx, integrationID, noID2); err != nil || nr.Verdict != "duplicate" {
		t.Fatalf("empty event_id replay = %+v err=%v", nr, err)
	}

	// (12) 凭据轮换：PUT 新 secret 清验证态；GET 两个 secret 都不回显；secret 行连续。
	const secret2 = "fs-secret2-test-pass"
	f.mustStatus(f.call("PUT", "/api/v1/integrations/feishu", owner, wsID, map[string]any{
		"app_id": "cli_m35", "app_secret": secret2,
		"chat_bindings": []map[string]any{{"chat_id": "oc_dev", "project_id": "prj_m35"}},
	}), http.StatusOK)
	view = f.call("GET", "/api/v1/integrations/feishu", owner, wsID, nil)
	f.mustStatus(view, http.StatusOK)
	if view.Data["status"] != "unverified" {
		t.Fatalf("status after rotate = %v, want unverified", view.Data["status"])
	}
	j := jsonFor35(t, view.Data)
	if strings.Contains(j, secret1) || strings.Contains(j, secret2) {
		t.Fatal("secret leaked after rotation")
	}
	var secCount int
	if err := f.pool.QueryRow(ctx,
		`SELECT count(*) FROM secret WHERE workspace_id=$1 AND name='integration:feishu'`, wsID).Scan(&secCount); err != nil {
		t.Fatal(err)
	}
	if secCount != 1 {
		t.Fatalf("secret rows after rotate = %d, want 1（Rotate 保行身份连续）", secCount)
	}

	// (13) 重验后 active；HTTP 入站端点与长连接共享管道（拒绝路径一：伪造签名 401）。
	f.platform.expectSecret = secret2
	f.mustStatus(f.call("POST", "/api/v1/integrations/feishu/verify", owner, wsID, nil), http.StatusOK)

	ts := strconv.FormatInt(time.Now().Unix(), 10)
	body := `{"event":"im.message.receive_v1","external_user_id":"on_carol"}`
	forged := f.rawInbound(body, map[string]string{
		"X-Signature": "sha256=" + strings.Repeat("f", 64), "X-Event-Timestamp": ts, "X-Event-Id": "http_ev_1",
	})
	if forged.Status != http.StatusUnauthorized || forged.Data["error"] != "signature_invalid" {
		t.Fatalf("forged http inbound = %+v", forged.Data)
	}
	httpEv := f.rawInbound(body, map[string]string{
		"X-Signature": "sha256=" + httpFeishuSign(secret2, ts, body), "X-Event-Timestamp": ts, "X-Event-Id": "http_ev_2",
	})
	if httpEv.Status != http.StatusOK || httpEv.Data["status"] != "accepted" {
		t.Fatalf("http inbound = %+v", httpEv.Data)
	}
	dup := f.rawInbound(body, map[string]string{
		"X-Signature": "sha256=" + httpFeishuSign(secret2, ts, body), "X-Event-Timestamp": ts, "X-Event-Id": "http_ev_2",
	})
	if dup.Status != http.StatusOK || dup.Data["status"] != "duplicate" {
		t.Fatalf("http replay = %+v", dup.Data)
	}

	// (13b) readonly 成员的映射身份不得经群消息建单（建单权限按本人角色真实判定）。
	roTok := f.inviteAndLogin(owner, wsID, "vince@m35.cn", "readonly")
	_ = roTok
	var vinceID string
	rv := f.call("GET", "/api/v1/auth/me", roTok, wsID, nil)
	if u, ok := rv.Data["user"].(map[string]any); ok {
		vinceID, _ = u["id"].(string)
	}
	if vinceID == "" {
		t.Fatal("vince user id missing")
	}
	roEvent := feishuMessageEvent("se_evt_ro", "om_msg_103", "on_vince", "ou_vince", "user", "oc_dev", "group", "只读也要报修", true)
	if rr, err := f.domain.IngestFeishuEvent(ctx, integrationID, roEvent); err != nil || rr.Verdict != "pending_claim" {
		t.Fatalf("readonly first ingest = %+v err=%v", rr, err)
	}
	var vinceClaim string
	if err := f.pool.QueryRow(ctx,
		`SELECT id FROM pending_claim WHERE workspace_id=$1 AND provider='feishu' AND external_user_id='on_vince'`, wsID).Scan(&vinceClaim); err != nil {
		t.Fatal(err)
	}
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/"+vinceClaim+"/claim", owner, wsID, map[string]any{"user_id": vinceID}), http.StatusOK)
	rr2, err := f.domain.IngestFeishuEvent(ctx, integrationID,
		feishuMessageEvent("se_evt_ro2", "om_msg_104", "on_vince", "ou_vince", "user", "oc_dev", "group", "只读也要报修", true))
	if err != nil {
		t.Fatal(err)
	}
	if rr2.Verdict != "dropped" || rr2.IssueID != "" {
		t.Fatalf("readonly mapped ingest = %+v, want dropped(creator_not_allowed)", rr2)
	}
	f.mustSpineReason(wsID, "inbound.dropped", "creator_not_allowed")

	// (13c) 绑定项目被删后再投新消息：可见性失败是业务性拒绝 -> dropped(project_not_visible)
	// 终态消费（不无限重投），且不会留下半个 issue。
	if _, err := f.pool.Exec(ctx, `UPDATE project SET deleted_at = now() WHERE id='prj_m35'`); err != nil {
		t.Fatal(err)
	}
	pv, err := f.domain.IngestFeishuEvent(ctx, integrationID,
		feishuMessageEvent("se_evt_delproj", "om_msg_113", "on_carol", "ou_carol", "user", "oc_dev", "group", "项目没了还发", true))
	if err != nil || pv.Verdict != "dropped" || pv.IssueID != "" {
		t.Fatalf("deleted-project ingest = %+v err=%v", pv, err)
	}
	f.mustSpineReason(wsID, "inbound.dropped", "project_not_visible")

	// (14) 事件脊柱完整 + 链自洽 + 指标分判定入账。
	verbs = f.auditVerbs(wsID)
	for _, v := range []string{"inbound.accept", "inbound.reject", "inbound.dropped", "inbound.pending_claim", "inbound.im_issue", "integration.config", "integration.verify"} {
		if verbs[v] == 0 {
			t.Fatalf("spine missing %s: %v", v, verbs)
		}
	}
	if _, err := f.chain.VerifyWorkspace(ctx, f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain verify: %v", err)
	}
	labels := inboundFeishuLabels(t, f.metrics)
	for _, l := range []string{"accept", "pending_claim", "duplicate", "dropped", "reject"} {
		if labels[l] == 0 {
			t.Fatalf("inbound metrics missing label %s: %v", l, labels)
		}
	}
}
