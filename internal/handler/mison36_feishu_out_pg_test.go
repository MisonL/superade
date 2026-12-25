package handler_test

// MISON-36（M3-F）飞书出站端点的 HTTP 契约（PG17）：
//   - GET /api/v1/notifications/channels：渠道可用性视图（inapp 恒可用；feishu 随
//     集成激活态与本人映射态变化；email 报未接通）；agent token 403；
//   - PUT /api/v1/notifications/prefs：feishu 渠道可写（开/关）、email 400
//     channel_not_available、未知渠道 400 unknown_channel；
//   - POST /api/v1/integrations/feishu/test-message：仅 integration.manage；未激活/
//     未绑定分别 400 显式报错；成功走假开放平台私聊投递，失败 422 带脱敏 reason；
//   - 事件脊柱留痕 integration.test_message。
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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/handler"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/migrations"
)

type m36hSent struct {
	Query string
	Body  map[string]any
	Auth  string
}

type m36hPlatform struct {
	mu     sync.Mutex
	sent   []m36hSent
	failIt int // >0 时 messages 端点返回业务码失败
}

func (p *m36hPlatform) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		p.mu.Lock()
		defer p.mu.Unlock()
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			if body["app_id"] != "cli_m36h" || body["app_secret"] != "s-pass-m36h" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 10003, "msg": "bad credential"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "tenant_access_token": "t-fake-m36h", "expire": 7200,
			})
		case "/open-apis/im/v1/messages":
			if p.failIt > 0 {
				p.failIt--
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 230002, "msg": "refused"})
				return
			}
			p.sent = append(p.sent, m36hSent{
				Query: r.URL.RawQuery, Body: body, Auth: r.Header.Get("Authorization"),
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "data": map[string]any{"message_id": "om_m36h_1"}})
		default:
			w.WriteHeader(404)
		}
	}
}

func (p *m36hPlatform) snapshot() []m36hSent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]m36hSent{}, p.sent...)
}

func newFixtureMison36(t *testing.T) (*fixture, *m36hPlatform) {
	t.Helper()
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	schema := fmt.Sprintf("m36htest_%d", time.Now().UnixNano())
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
	platform := &m36hPlatform{}
	apiSrv := httptest.NewServer(platform.handler())
	t.Cleanup(apiSrv.Close)
	domain, err := service.New(pool, chain, service.Options{
		Secrets:       &service.EnvelopeSecrets{Env: env},
		Metrics:       m,
		FeishuBaseURL: apiSrv.URL,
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
	return &fixture{t: t, srv: srv, pool: pool, iss: iss, chain: chain, q: sqlc.New(pool), h: h, metrics: m}, platform
}

func (f *fixture) seedFeishuIdentity(t *testing.T, wsID, userID, ext string) {
	t.Helper()
	_, err := f.pool.Exec(context.Background(),
		`INSERT INTO external_identity (id, workspace_id, provider, external_user_id, user_id, verified_at)
		 VALUES ($1,$2,'feishu',$3,$4,now())
		 ON CONFLICT (workspace_id, provider, external_user_id)
		 DO UPDATE SET user_id = EXCLUDED.user_id, verified_at = now()`,
		"ei_"+userID, wsID, ext, userID)
	if err != nil {
		t.Fatalf("seed identity: %v", err)
	}
}

func (f *fixture) configureFeishu(t *testing.T, bearer, wsID, status string) {
	t.Helper()
	r := f.call("PUT", "/api/v1/integrations/feishu", bearer, wsID, map[string]any{
		"app_id": "cli_m36h", "app_secret": "s-pass-m36h",
		"chat_bindings": []any{}, "event_kinds": []any{},
	})
	f.mustStatus(r, http.StatusOK)
	if status != "" {
		if _, err := f.pool.Exec(context.Background(),
			`UPDATE integration SET status=$1, verified_at=now() WHERE workspace_id=$2 AND provider='feishu'`,
			status, wsID); err != nil {
			t.Fatalf("activate: %v", err)
		}
	}
}

func TestMison36ChannelsHTTP(t *testing.T) {
	f, _ := newFixtureMison36(t)
	owner, _, wsID := f.bootstrap("ch36@m36.cn", "m36ch")
	memberTok := f.inviteAndLogin(owner, wsID, "mate@m36.cn", "member")
	memberID := f.userIDByEmail("m36ch", "mate@m36.cn")

	// 未配置集成：channels 可读，feishu 未接通、未映射。
	r := f.call("GET", "/api/v1/notifications/channels", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	ch := channelsOf(t, r)
	if ch["feishu"]["connected"] != false || ch["feishu"]["mapped"] != false {
		t.Fatalf("未配置时 feishu 渠道 = %v", ch["feishu"])
	}
	if ch["email"]["connected"] != false {
		t.Fatal("email 必须诚实报未接通")
	}
	if ch["inapp"]["connected"] != true {
		t.Fatal("inapp 恒可用")
	}

	// 配置后未激活仍 connected=false；本人绑定身份后 mapped=true。
	f.configureFeishu(t, owner, wsID, "")
	r = f.call("GET", "/api/v1/notifications/channels", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if channelsOf(t, r)["feishu"]["connected"] != false {
		t.Fatal("unverified 集成不算接通")
	}
	ownerID := f.userIDByEmail("m36ch", "ch36@m36.cn")
	f.seedFeishuIdentity(t, wsID, ownerID, "on_owner_m36")
	r = f.call("GET", "/api/v1/notifications/channels", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if channelsOf(t, r)["feishu"]["mapped"] != true {
		t.Fatal("本人已映射应可见")
	}
	r = f.call("GET", "/api/v1/notifications/channels", memberTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if channelsOf(t, r)["feishu"]["mapped"] != false {
		t.Fatal("成员未映射不该显示已绑定")
	}
	_ = memberID

	// agent token 读人类渠道视图：403（与收件箱同口径）。
	agentID := f.seedAgent(wsID, "m36-bot")
	r = f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(r, http.StatusOK)
	agentTok := r.Data["access_token"].(string)
	r = f.call("GET", "/api/v1/notifications/channels", agentTok, wsID, nil)
	f.mustStatus(r, http.StatusForbidden)
}

func TestMison36NotifyPrefChannelsHTTP(t *testing.T) {
	f, _ := newFixtureMison36(t)
	owner, _, wsID := f.bootstrap("pref36@m36.cn", "m36pref")

	r := f.call("PUT", "/api/v1/notifications/prefs", owner, wsID,
		map[string]any{"channel": "feishu", "kind": "*", "enabled": true})
	f.mustStatus(r, http.StatusOK)
	if r.Data["channel"] != "feishu" || r.Data["enabled"] != true {
		t.Fatalf("feishu 偏好回显 = %v", r.Data)
	}
	r = f.call("GET", "/api/v1/notifications/prefs", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)

	r = f.call("PUT", "/api/v1/notifications/prefs", owner, wsID,
		map[string]any{"channel": "email", "kind": "*", "enabled": true})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err == nil || r.Err.Code != "channel_not_available" {
		t.Fatalf("email 拒绝信封 = %+v", r.Err)
	}
	r = f.call("PUT", "/api/v1/notifications/prefs", owner, wsID,
		map[string]any{"channel": "telegram", "kind": "*", "enabled": true})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err == nil || r.Err.Code != "unknown_channel" {
		t.Fatalf("未知渠道拒绝信封 = %+v", r.Err)
	}
}

func TestMison36TestMessageHTTP(t *testing.T) {
	f, platform := newFixtureMison36(t)
	owner, _, wsID := f.bootstrap("tm36@m36.cn", "m36tm")
	memberTok := f.inviteAndLogin(owner, wsID, "mate@m36.cn", "member")

	// 仅集成管理员：成员 403。
	r := f.call("POST", "/api/v1/integrations/feishu/test-message", memberTok, wsID, map[string]any{})
	f.mustStatus(r, http.StatusForbidden)

	// 未配置：404。
	r = f.call("POST", "/api/v1/integrations/feishu/test-message", owner, wsID, map[string]any{})
	f.mustStatus(r, http.StatusNotFound)

	f.configureFeishu(t, owner, wsID, "") // 配置了但未激活
	r = f.call("POST", "/api/v1/integrations/feishu/test-message", owner, wsID, map[string]any{})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err == nil || r.Err.Code != "integration_inactive" {
		t.Fatalf("未激活拒绝码 = %+v", r.Err)
	}

	// 激活但本人未绑定：显式指引去认领队列。
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE integration SET status='active', verified_at=now() WHERE workspace_id=$1`, wsID); err != nil {
		t.Fatal(err)
	}
	r = f.call("POST", "/api/v1/integrations/feishu/test-message", owner, wsID, map[string]any{})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err == nil || r.Err.Code != "feishu_identity_unbound" {
		t.Fatalf("未绑定拒绝码 = %+v", r.Err)
	}

	// 绑定后成功：假平台收到 union_id 私聊，token 只在头里。
	ownerID := f.userIDByEmail("m36tm", "tm36@m36.cn")
	f.seedFeishuIdentity(t, wsID, ownerID, "on_tm36")
	r = f.call("POST", "/api/v1/integrations/feishu/test-message", owner, wsID, map[string]any{})
	f.mustStatus(r, http.StatusOK)
	if r.Data["ok"] != true || r.Data["message_id"] != "om_m36h_1" {
		t.Fatalf("test-message 回包 = %v", r.Data)
	}
	sent := platform.snapshot()
	if len(sent) != 1 || sent[0].Query != "receive_id_type=union_id" ||
		sent[0].Body["receive_id"] != "on_tm36" || sent[0].Auth != "Bearer t-fake-m36h" {
		t.Fatalf("外呼形态 = %+v", sent)
	}
	raw, _ := sent[0].Body["content"].(string)
	if !strings.Contains(raw, "出站测试消息") {
		t.Fatalf("测试文案 = %q", raw)
	}
	if strings.Contains(raw, "s-pass-m36h") || strings.Contains(raw, "t-fake-m36h") {
		t.Fatal("载荷不得含凭据")
	}

	// 事件脊柱留痕。
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM event WHERE workspace_id=$1 AND verb='integration.test_message'`,
		wsID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("test_message 审计留痕 = %d err=%v", n, err)
	}

	// 远端发送失败：422 + 脱敏 reason，不伪配。
	platform.mu.Lock()
	platform.failIt = 1
	platform.mu.Unlock()
	r = f.call("POST", "/api/v1/integrations/feishu/test-message", owner, wsID, map[string]any{})
	f.mustStatus(r, http.StatusUnprocessableEntity)
	if r.Err == nil || r.Err.Code != "feishu_send_failed" {
		t.Fatalf("发送失败码 = %+v", r.Err)
	}
	if d, _ := r.Err.Details["reason"].(string); !strings.Contains(d, "230002") {
		t.Fatalf("失败原因缺失 = %+v", r.Err.Details)
	}
}

func channelsOf(t *testing.T, r envResp) map[string]map[string]any {
	t.Helper()
	list, _ := r.Data["channels"].([]any)
	out := map[string]map[string]any{}
	for _, c := range list {
		m, _ := c.(map[string]any)
		name, _ := m["channel"].(string)
		out[name] = m
	}
	for _, want := range []string{"inapp", "feishu", "email"} {
		if out[want] == nil {
			t.Fatalf("channels 缺 %v: %v", want, r.Data)
		}
	}
	return out
}
