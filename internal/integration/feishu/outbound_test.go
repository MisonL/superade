package feishu

// MISON-36（M3-F）出站协议契约测试：假开放平台钉死发送/回复的封套形状、鉴权头、
// 业务码错误映射与 tenant_access_token 内存态缓存（到期前复用、提前量、作废重取）。
// 同时钉凭据边界：app_secret 只进取 token 的 body，token 只进 Authorization 头，
// 两者都不出现在错误文本里。真实凭据不进测试与 CI。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakePlatform struct {
	t           *testing.T
	tokenHits   int32
	sendHits    int32
	replyHits   int32
	lastSend    map[string]any
	lastQuery   string
	lastAuth    string
	tokenCode   int
	tokenExpire int64
	sendCode    int
	replyCode   int
}

func (p *fakePlatform) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			atomic.AddInt32(&p.tokenHits, 1)
			var in struct {
				AppID     string `json:"app_id"`
				AppSecret string `json:"app_secret"`
			}
			_ = json.Unmarshal(body, &in)
			if in.AppID != "cli_test" || in.AppSecret != "s-pass-test" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 10003, "msg": "bad credential"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": p.tokenCode, "msg": "ok",
				"tenant_access_token": "t-fake-pass", "expire": p.tokenExpire,
			})
		case "/open-apis/im/v1/messages":
			atomic.AddInt32(&p.sendHits, 1)
			p.lastQuery = r.URL.RawQuery
			p.lastAuth = r.Header.Get("Authorization")
			var in map[string]any
			_ = json.Unmarshal(body, &in)
			p.lastSend = in
			code := p.sendCode
			if code == 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "ok", "data": map[string]any{"message_id": "om_new_1"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "msg": "send refused"})
		default:
			if strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") &&
				strings.HasSuffix(r.URL.Path, "/reply") {
				atomic.AddInt32(&p.replyHits, 1)
				p.lastAuth = r.Header.Get("Authorization")
				var in map[string]any
				_ = json.Unmarshal(body, &in)
				p.lastSend = in
				if p.replyCode != 0 {
					_ = json.NewEncoder(w).Encode(map[string]any{"code": p.replyCode, "msg": "reply refused"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0, "msg": "ok", "data": map[string]any{"message_id": "om_reply_1"}})
				return
			}
			w.WriteHeader(404)
		}
	}
}

func newPlatform(t *testing.T) (*fakePlatform, API) {
	t.Helper()
	p := &fakePlatform{t: t, tokenExpire: 7200}
	srv := httptest.NewServer(p.handler())
	t.Cleanup(srv.Close)
	return p, API{BaseURL: srv.URL}
}

func TestSendTextEnvelope(t *testing.T) {
	p, api := newPlatform(t)
	mid, err := api.Send(context.Background(), "t-fake-pass", ReceiveChatID, "oc_1", "text",
		TextContent("需求 #7 已进入待评审"))
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if mid != "om_new_1" {
		t.Fatalf("message id = %q", mid)
	}
	if p.lastQuery != "receive_id_type=chat_id" {
		t.Fatalf("query = %q", p.lastQuery)
	}
	if p.lastAuth != "Bearer t-fake-pass" {
		t.Fatalf("auth header = %q", p.lastAuth)
	}
	if p.lastSend["receive_id"] != "oc_1" || p.lastSend["msg_type"] != "text" {
		t.Fatalf("body = %+v", p.lastSend)
	}
	cc, ok := p.lastSend["content"].(string)
	if !ok {
		t.Fatalf("content must be a JSON string, got %T", p.lastSend["content"])
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(cc), &parsed) != nil || parsed["text"] != "需求 #7 已进入待评审" {
		t.Fatalf("content payload = %q", cc)
	}
}

func TestSendCardEnvelope(t *testing.T) {
	p, api := newPlatform(t)
	if _, err := api.Send(context.Background(), "tok", ReceiveOpenID, "ou_1", "interactive",
		CardContent("SuperADE · 待你处理", []string{"需求 #7「x」", "- 进入待评审"})); err != nil {
		t.Fatalf("send card: %v", err)
	}
	if p.lastQuery != "receive_id_type=open_id" {
		t.Fatalf("query = %q", p.lastQuery)
	}
	cc := p.lastSend["content"].(string)
	var card map[string]any
	if err := json.Unmarshal([]byte(cc), &card); err != nil {
		t.Fatal(err)
	}
	if card["header"] == nil || card["elements"] == nil {
		t.Fatalf("card shape = %v", card)
	}
	// 边界：卡片不带按钮（审批仍在 Web/CLI），封套里绝不应出现 button 元素。
	if strings.Contains(cc, `"tag":"button"`) || strings.Contains(cc, "approval_number") {
		t.Fatalf("card must not carry interactive buttons: %s", cc)
	}
}

func TestSendInputGuards(t *testing.T) {
	_, api := newPlatform(t)
	if _, err := api.Send(context.Background(), "tok", "user_id", "x", "text", TextContent("a")); err == nil {
		t.Fatal("receive_id_type 白名单外必须拒绝")
	}
	if _, err := api.Send(context.Background(), "tok", ReceiveChatID, "", "text", TextContent("a")); err == nil {
		t.Fatal("空 receive_id 必须拒绝")
	}
	if _, err := api.Send(context.Background(), "tok", ReceiveChatID, "oc_1", "post", TextContent("a")); err == nil {
		t.Fatal("msg_type 非 text/interactive 必须拒绝")
	}
	// 路径注入防御：parent id 带 / ? # 一律本地拒绝，不发请求。
	if _, err := api.Reply(context.Background(), "tok", "om_1/../admin", "text", TextContent("a")); err == nil {
		t.Fatal("非法 parent message id 必须拒绝")
	}
}

func TestReplyEnvelopeAndBizError(t *testing.T) {
	p, api := newPlatform(t)
	mid, err := api.Reply(context.Background(), "tok", "om_src_1", "text", TextContent("回推"))
	if err != nil || mid != "om_reply_1" {
		t.Fatalf("reply: %v mid=%q", err, mid)
	}
	if p.lastSend["msg_type"] != "text" {
		t.Fatalf("reply body = %+v", p.lastSend)
	}
	p.replyCode = 230002 // 原消息已删：业务码错误必须映射为 APIError（发送侧据此降级发群）
	_, err = api.Reply(context.Background(), "tok", "om_src_1", "text", TextContent("回推"))
	var apiErr *APIError
	if err == nil || !asAPIError(err, &apiErr) || apiErr.Code != 230002 {
		t.Fatalf("reply biz err = %v", err)
	}
}

func TestSendTokenBizErrorNoCredentialLeak(t *testing.T) {
	p, api := newPlatform(t)
	p.sendCode = 99991663 // token invalid
	_, err := api.Send(context.Background(), "t-fake-pass", ReceiveChatID, "oc_1", "text", TextContent("x"))
	var apiErr *APIError
	if err == nil || !asAPIError(err, &apiErr) || !isTokenErrForTest(apiErr.Code) {
		t.Fatalf("send biz err = %v", err)
	}
	if strings.Contains(err.Error(), "t-fake-pass") {
		t.Fatal("错误文本不得回显 token")
	}
}

func TestTokenCacheReuseAndExpiry(t *testing.T) {
	p, api := newPlatform(t)
	p.tokenExpire = 7200
	c := NewTokenCache(api)
	tok1, err := c.Token(context.Background(), "i1", "cli_test", "s-pass-test")
	if err != nil || tok1 != "t-fake-pass" {
		t.Fatalf("token: %v", err)
	}
	tok2, err := c.Token(context.Background(), "i1", "cli_test", "s-pass-test")
	if err != nil || tok2 != tok1 {
		t.Fatal("到期前必须复用缓存")
	}
	if p.tokenHits != 1 {
		t.Fatalf("token hits = %d, want 1", p.tokenHits)
	}
	c.Invalidate("i1")
	if _, err := c.Token(context.Background(), "i1", "cli_test", "s-pass-test"); err != nil {
		t.Fatal(err)
	}
	if p.tokenHits != 2 {
		t.Fatalf("作废后必须重取, hits = %d", p.tokenHits)
	}
	// 凭据错误：报出不去秘密——错误文本不得含 app_secret。
	if _, err := c.Token(context.Background(), "i2", "cli_test", "wrong-pass"); err == nil {
		t.Fatal("错误凭据必须失败")
	} else if strings.Contains(err.Error(), "wrong-pass") || strings.Contains(err.Error(), "s-pass-test") {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestTokenCacheShortExpiryClamps(t *testing.T) {
	p, api := newPlatform(t)
	p.tokenExpire = 120 // 2 分钟：安全余量后仍有正值，但明显短于默认
	c := NewTokenCache(api)
	now := time.Now()
	c.now = func() time.Time { return now }
	if _, err := c.Token(context.Background(), "i3", "cli_test", "s-pass-test"); err != nil {
		t.Fatal(err)
	}
	if p.tokenHits != 1 {
		t.Fatal("first fetch")
	}
	// 余量后（120-300s<0 → clamp 30s）：31 秒后必须重取。
	c.now = func() time.Time { return now.Add(31 * time.Second) }
	if _, err := c.Token(context.Background(), "i3", "cli_test", "s-pass-test"); err != nil {
		t.Fatal(err)
	}
	if p.tokenHits != 2 {
		t.Fatalf("short expiry must clamp, hits = %d", p.tokenHits)
	}
}

func TestExternalIDReceiveType(t *testing.T) {
	if rt, ok := ExternalIDReceiveType("on_union_abc"); !ok || rt != ReceiveUnionID {
		t.Fatal("on_ 前缀必须判为 union_id")
	}
	if rt, ok := ExternalIDReceiveType("ou_open_abc"); !ok || rt != ReceiveOpenID {
		t.Fatal("ou_ 前缀必须判为 open_id")
	}
	if _, ok := ExternalIDReceiveType("weird_key"); ok {
		t.Fatal("判不出型必须拒绝（宁缺毋滥）")
	}
}

func asAPIError(err error, target **APIError) bool {
	ae, ok := err.(*APIError)
	if ok {
		*target = ae
	}
	return ok
}

func isTokenErrForTest(code int) bool { return code == 99991663 }
