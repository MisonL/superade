package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// DefaultBaseURL 是飞书开放平台域名；Lark 国际版部署由 SUPERADE_FEISHU_BASE_URL 覆盖。
const DefaultBaseURL = "https://open.feishu.cn"

// APIError 是开放平台业务码非 0 的统一错误。Msg 为远端短文本（截断防灌日志），
// 绝不含请求体——app_secret 只进 POST body，不进任何错误文本。
type APIError struct {
	Code int
	Msg  string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("feishu: api code %d (%s)", e.Code, e.Msg)
}

// API 是入站所需的最小 REST 面（连通性自检与长连接 bootstrap）。
type API struct {
	BaseURL string
	HTTP    *http.Client
}

func (a API) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: refuseRedirect}
}

// refuseRedirect 绝不跟随重定向：Go 对 307/308 会带原始 POST 体重放，
// app_secret 会因此发给重定向目标（评审 P1）。3xx 直接按失败处理。
func refuseRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func (a API) normalized() string {
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	return base
}

// resolve 校验 base URL 并拼端点。凭据会 POST 到这个 origin，所以 http
// 只允许回环（本地/测试的显式部署形态，与 desktop 的 127.0.0.1 收敛同口径）；
// 非回环一律 https。链接本地/元数据 IP 即使在 http 分支也直接拒绝。
func (a API) resolve(path string) (string, error) {
	base := a.normalized()
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || strings.Contains(base, "#") ||
		(u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("feishu: invalid api base url")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf("feishu: plaintext http base url only allowed for loopback")
		}
	default:
		return "", fmt.Errorf("feishu: invalid api base url scheme")
	}
	return strings.TrimRight(base, "/") + path, nil
}

// ValidateBaseURL 是部署级飞书域名单一校验口径（config.Load 与 resolve 共用）：
// https origin，或 http 仅限回环（本地/测试形态）；无路径/查询/凭据/片段。
func ValidateBaseURL(raw string) error {
	a := API{BaseURL: raw}
	_, err := a.resolve("")
	return err
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// apiEnvelope 是开放平台通用响应外层。
type apiEnvelope struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

// doJSON 发一个 JSON 请求并把响应体解到 out；HTTP 层错误与业务码错误分开。
func (a API) doJSON(ctx context.Context, method, endpoint string, in any, out any) error {
	u, err := a.resolve(endpoint)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		raw, merr := json.Marshal(in)
		if merr != nil {
			return merr
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := a.client().Do(req)
	if err != nil {
		// err 文本可能含完整 URL；长连接 URL 带 access_key/sign，统一只报端点名。
		return fmt.Errorf("feishu: %s request failed", endpoint)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("feishu: %s response read failed", endpoint)
	}
	var env apiEnvelope
	if jerr := json.Unmarshal(raw, &env); jerr != nil {
		return fmt.Errorf("feishu: %s non-json response (http %d)", endpoint, resp.StatusCode)
	}
	if env.Code != 0 {
		return &APIError{Code: env.Code, Msg: truncate(env.Msg, 200)}
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// TenantToken 取 tenant_access_token（验证应用凭据，供 bot 信息接口使用）。
func (a API) TenantToken(ctx context.Context, appID, appSecret string) (string, error) {
	var out struct {
		Token string `json:"tenant_access_token"`
		// 文档口径为 expire（秒）；兼容个别环境的 expires_in。
		Expire int64 `json:"expire"`
	}
	err := a.doJSON(ctx, http.MethodPost, "/open-apis/auth/v3/tenant_access_token/internal",
		map[string]string{"app_id": appID, "app_secret": appSecret}, &out)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out.Token) == "" {
		return "", fmt.Errorf("feishu: empty tenant_access_token")
	}
	return out.Token, nil
}

// Bot 是 bot/v3/info 的投影（verify 用它落 bot open_id，用于 @机器人精确判定）。
type Bot struct {
	OpenID   string `json:"open_id"`
	AppName  string `json:"app_name"`
	Activate int    `json:"activate_status"`
}

// BotInfo 读机器人信息。机器人能力未开启时 open_id 为空——调用方按未开启处理。
func (a API) BotInfo(ctx context.Context, tenantToken string) (Bot, error) {
	var out struct {
		Bot Bot `json:"bot"`
	}
	endpoint := "/open-apis/bot/v3/info"
	u, err := a.resolve(endpoint)
	if err != nil {
		return Bot{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Bot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tenantToken)
	resp, err := a.client().Do(req)
	if err != nil {
		return Bot{}, fmt.Errorf("feishu: %s request failed", endpoint)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Bot{}, fmt.Errorf("feishu: %s response read failed", endpoint)
	}
	var env apiEnvelope
	if jerr := json.Unmarshal(raw, &env); jerr != nil {
		return Bot{}, fmt.Errorf("feishu: %s non-json response (http %d)", endpoint, resp.StatusCode)
	}
	if env.Code != 0 {
		return Bot{}, &APIError{Code: env.Code, Msg: truncate(env.Msg, 200)}
	}
	if jerr := json.Unmarshal(raw, &out); jerr != nil {
		return Bot{}, fmt.Errorf("feishu: %s payload parse failed", endpoint)
	}
	return out.Bot, nil
}

// ClientConfig 是服务端下发的连接参数（单位：秒）。
type ClientConfig struct {
	ReconnectCount    int `json:"ReconnectCount,omitempty"`
	ReconnectInterval int `json:"ReconnectInterval,omitempty"`
	ReconnectNonce    int `json:"ReconnectNonce,omitempty"`
	PingInterval      int `json:"PingInterval,omitempty"`
}

// EndpointInfo 是长连接 bootstrap 的结果。
type EndpointInfo struct {
	URL          string
	ClientConfig ClientConfig
}

// LongConnEndpoint 申请出站长连接地址（AppID+AppSecret 即凭据；返回 URL 一次性有效，
// 含 access_key/sign，按敏感处理：不落日志、不进错误文本）。
func (a API) LongConnEndpoint(ctx context.Context, appID, appSecret string) (EndpointInfo, error) {
	var out struct {
		Data struct {
			URL          string       `json:"URL"`
			ClientConfig ClientConfig `json:"ClientConfig"`
		} `json:"data"`
	}
	err := a.doJSON(ctx, http.MethodPost, "/callback/ws/endpoint",
		map[string]string{"AppID": appID, "AppSecret": appSecret}, &out)
	if err != nil {
		return EndpointInfo{}, err
	}
	// 传输信任边界（评审 P1：长连接路径的要件 (a) 就压在这条连接是否真连上
	// 官方端点上）：base 为 https 时端点只接受 wss；ws:// 仅在 base 本身是
	// http 回环（本地/测试显式部署形态）时允许。端点主机由 bootstrap 响应
	// 给出（msg-frontier.*），无法按 base 主机钉死，故用传输加密作下界。
	u, perr := url.Parse(out.Data.URL)
	if perr != nil || u.Host == "" || u.User != nil {
		return EndpointInfo{}, fmt.Errorf("feishu: endpoint returned invalid url")
	}
	secureBase := strings.HasPrefix(strings.ToLower(a.normalized()), "https://")
	switch u.Scheme {
	case "wss":
	case "ws":
		if secureBase {
			return EndpointInfo{}, fmt.Errorf("feishu: plaintext ws endpoint refused on https deployment")
		}
	default:
		return EndpointInfo{}, fmt.Errorf("feishu: endpoint returned non-ws url")
	}
	return EndpointInfo{URL: out.Data.URL, ClientConfig: out.Data.ClientConfig}, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
