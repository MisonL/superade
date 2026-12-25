package feishu

// MISON-36（M3-F）出站半边：消息发送协议与 tenant_access_token 运行期内存态。
//
// 本包仍然不认识数据库：只做开放平台 REST 封套。发送面覆盖
//   - 发文本 / 基础消息卡片（im/v1/messages，receive_id 支持 chat_id/open_id/union_id）；
//   - 回原话题（im/v1/messages/{parent_id}/reply，M3-E 入站绑定的 thread_id 即原消息 id）。
//
// 凭据边界（与入站同一套规矩）：app_secret 只在取 token 的 POST body 过境；
// tenant_access_token 只在 Authorization 头过境。两者都不落日志、不进错误文本、
// 不进 URL——doJSON 的错误一律只报端点名，本文件的错误同样只报端点与业务码。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// receive_id_type 的白名单（飞书文档口径）。绝不把任意调用方字符串拼进查询参数。
const (
	ReceiveChatID  = "chat_id"
	ReceiveOpenID  = "open_id"
	ReceiveUnionID = "union_id"
)

func validReceiveType(t string) bool {
	return t == ReceiveChatID || t == ReceiveOpenID || t == ReceiveUnionID
}

// validMessageID 钉住飞书消息 id 的形状（om_/bot 回复生成 id 均为可见 ASCII、无路径字符）：
// reply 端点把 id 拼进路径，未校验的原文等于给路径注入开门（评审 P1 同口径）。
func validMessageID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e || strings.ContainsRune("/?#\\", rune(s[i])) {
			return false
		}
	}
	return true
}

// ExternalIDReceiveType 按键前缀判型：union_id 为 on_，open_id 为 ou_（飞书文档口径）。
// 入站身份键是 "union_id 优先、回落 open_id"（MISON-35），因此库里两种混存，
// 投递时必须按实际前缀选 receive_id_type；判不出型即身份键不可信，不发。
func ExternalIDReceiveType(key string) (string, bool) {
	switch {
	case strings.HasPrefix(key, "on_"):
		return ReceiveUnionID, true
	case strings.HasPrefix(key, "ou_"):
		return ReceiveOpenID, true
	default:
		return "", false
	}
}

// sendEnvelope 是 im/v1/messages 的响应投影（message_id 用于留痕与排障指向）。
type sendEnvelope struct {
	apiEnvelope
	Data struct {
		MessageID string `json:"message_id"`
	} `json:"data"`
}

func (a API) sendOnce(ctx context.Context, endpoint, token string, in map[string]any) (string, error) {
	u, err := a.resolve(endpoint)
	if err != nil {
		return "", err
	}
	raw, merr := json.Marshal(in)
	if merr != nil {
		return "", merr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := a.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("feishu: %s request failed", endpoint)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("feishu: %s response read failed", endpoint)
	}
	var out sendEnvelope
	if jerr := json.Unmarshal(body, &out); jerr != nil {
		return "", fmt.Errorf("feishu: %s non-json response (http %d)", endpoint, resp.StatusCode)
	}
	if out.Code != 0 {
		return "", &APIError{Code: out.Code, Msg: truncate(out.Msg, 200)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("feishu: %s http %d", endpoint, resp.StatusCode)
	}
	return out.Data.MessageID, nil
}

// marshalContent 把消息体按平台约定再编码为字符串（content 字段是"JSON 的字符串"）。
func marshalContent(content any) (string, error) {
	raw, err := json.Marshal(content)
	if err != nil {
		return "", fmt.Errorf("feishu: encode message content: %w", err)
	}
	return string(raw), nil
}

// TextContent 是 msg_type=text 的内容体。
func TextContent(text string) map[string]any { return map[string]any{"text": text} }

// CardContent 是基础消息卡片（interactive, schema 1.0）：标题 + 中文正文行。
// 刻意不带任何按钮——卡片交互审批属 M3-F 边界外（approve/merge 仍在 Web/CLI）。
func CardContent(title string, lines []string) map[string]any {
	elements := make([]any, 0, len(lines)+1)
	for _, ln := range lines {
		elements = append(elements, map[string]any{
			"tag":  "div",
			"text": map[string]any{"tag": "lark_md", "content": ln},
		})
	}
	elements = append(elements, map[string]any{
		"tag": "note",
		"elements": []any{
			map[string]any{"tag": "plain_text", "content": "来自 SuperADE · 处理入口在 Web/CLI"},
		},
	})
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"tag":   "header",
			"title": map[string]any{"tag": "plain_text", "content": title},
		},
		"elements": elements,
	}
}

// Send posts one message to a chat or a person (receive_id + its type).
func (a API) Send(ctx context.Context, token, receiveType, receiveID, msgType string, content any) (string, error) {
	if !validReceiveType(receiveType) {
		return "", fmt.Errorf("feishu: invalid receive_id_type")
	}
	if strings.TrimSpace(receiveID) == "" || len(receiveID) > 128 {
		return "", fmt.Errorf("feishu: invalid receive_id")
	}
	if msgType != "text" && msgType != "interactive" {
		return "", fmt.Errorf("feishu: invalid msg_type")
	}
	cc, err := marshalContent(content)
	if err != nil {
		return "", err
	}
	endpoint := "/open-apis/im/v1/messages?receive_id_type=" + url.QueryEscape(receiveType)
	return a.sendOnce(ctx, endpoint, token, map[string]any{
		"receive_id": receiveID, "msg_type": msgType, "content": cc,
	})
}

// Reply 回一条消息的原话题（M3-F 回推"回原 chat/thread"的 thread 形态）。
func (a API) Reply(ctx context.Context, token, parentMessageID, msgType string, content any) (string, error) {
	if !validMessageID(parentMessageID) {
		return "", fmt.Errorf("feishu: invalid parent message id")
	}
	if msgType != "text" && msgType != "interactive" {
		return "", fmt.Errorf("feishu: invalid msg_type")
	}
	cc, err := marshalContent(content)
	if err != nil {
		return "", err
	}
	return a.sendOnce(ctx, "/open-apis/im/v1/messages/"+parentMessageID+"/reply", token, map[string]any{
		"msg_type": msgType, "content": cc,
	})
}

// tokenEntry 是一条缓存的 tenant_access_token 及其到期时刻。
type tokenEntry struct {
	token  string
	expire time.Time
}

// TokenCache 是 tenant_access_token 的运行期内存态缓存（MISON-36）。
// 键取集成的凭据指纹：轮换 app_secret 后旧条目自然失配、重取。
// 过期时刻 = 取到时刻 + expire - 安全余量；expire 缺失按 1h 保守值。
// 绝不落盘：进程重启 = 全空，重取。
type TokenCache struct {
	api     API
	mu      sync.Mutex
	entries map[string]tokenEntry
	now     func() time.Time
}

func NewTokenCache(api API) *TokenCache {
	return &TokenCache{api: api, entries: map[string]tokenEntry{}, now: time.Now}
}

// tokenSafetyMargin 是到期前的提前刷新量：时钟偏斜与"取到即用但边界过期"都靠它兜住。
const tokenSafetyMargin = 5 * time.Minute

// Token 取（或复用）tenant_access_token。appSecret 明文只进 POST body，不落任何其它地方。
func (c *TokenCache) Token(ctx context.Context, key, appID, appSecret string) (string, error) {
	c.mu.Lock()
	e, ok := c.entries[key]
	c.mu.Unlock()
	if ok && c.now().Before(e.expire) {
		return e.token, nil
	}
	var out struct {
		Token  string `json:"tenant_access_token"`
		Expire int64  `json:"expire"`
	}
	err := c.api.doJSON(ctx, http.MethodPost, "/open-apis/auth/v3/tenant_access_token/internal",
		map[string]string{"app_id": appID, "app_secret": appSecret}, &out)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out.Token) == "" {
		return "", fmt.Errorf("feishu: empty tenant_access_token")
	}
	ttl := time.Duration(out.Expire) * time.Second
	if out.Expire <= 0 || ttl > 2*time.Hour {
		ttl = time.Hour
	}
	if margin := ttl - tokenSafetyMargin; margin > 0 {
		ttl = margin
	} else {
		ttl = 30 * time.Second
	}
	c.mu.Lock()
	c.entries[key] = tokenEntry{token: out.Token, expire: c.now().Add(ttl)}
	c.mu.Unlock()
	return out.Token, nil
}

// Invalidate 作废一条缓存 token（发送侧遇到鉴权类业务码时调用，下轮重取）。
func (c *TokenCache) Invalidate(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}
