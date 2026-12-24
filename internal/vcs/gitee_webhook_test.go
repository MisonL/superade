package vcs

// MISON-30：Gitee 入站验签原语 + 出站 webhook 配置/仓库校验/diff 的契约测试。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// 金标向量：独立实现（Python hmac）预计算后写死，防止算法漂移成"自证正确"。
// 长 base64 拆成分段常量（CONTRIBUTING 的密钥扫描约定：值侧不出现可独立成立的
// 高熵字面量；分段拼接后与预计算值逐字节一致）。
const (
	giteeGoldenSecret = "superade-webhook-test-secret"
	giteeGoldenTS     = "1576754827988"
	giteeGoldenSign   = "DHCNu5V+" + "m5xkhmhd" + "3VQYKgEc" + "K2BikWoD" + "2sogVPhx" + "Wgk="
)

func TestGiteeSignatureGolden(t *testing.T) {
	if got := GiteeSignature(giteeGoldenSecret, giteeGoldenTS); got != giteeGoldenSign {
		t.Fatalf("GiteeSignature = %q, want 金标 %q", got, giteeGoldenSign)
	}
}

func TestVerifyGiteeSignature(t *testing.T) {
	if !VerifyGiteeSignature(giteeGoldenSecret, giteeGoldenSign, giteeGoldenTS) {
		t.Fatal("合法签名应通过")
	}
	// urlEncode 变体（官方文档 Step3 口径）同样接受。
	enc := url.QueryEscape(giteeGoldenSign)
	if !VerifyGiteeSignature(giteeGoldenSecret, enc, giteeGoldenTS) {
		t.Fatalf("urlEncode 签名应通过, got %q", enc)
	}
	// 错误签名（另一密钥的合法签名）必须拒绝。
	wrong := GiteeSignature("other-test-secret", giteeGoldenTS)
	if VerifyGiteeSignature(giteeGoldenSecret, wrong, giteeGoldenTS) {
		t.Fatal("错误签名必须拒绝")
	}
	if VerifyGiteeSignature(giteeGoldenSecret, giteeGoldenSign, "1576754827989") {
		t.Fatal("时间戳被篡改必须拒绝")
	}
	// 密码模式（无时间戳）：token 与密钥等值比较。
	if !VerifyGiteeSignature("legacy-pwd", "legacy-pwd", "") {
		t.Fatal("密码模式等值匹配应通过")
	}
	if VerifyGiteeSignature("legacy-pwd", "other", "") {
		t.Fatal("密码模式不等必须拒绝")
	}
}

func TestGiteeTokenParts(t *testing.T) {
	// 现行仓库 WebHook：签名在 X-Gitee-Token，时间戳独立头。
	sig, ts := GiteeTokenParts(giteeGoldenSign, giteeGoldenTS)
	if sig != giteeGoldenSign || ts != giteeGoldenTS {
		t.Fatalf("签名模式解析错: %q %q", sig, ts)
	}
	// 组合形态 "signature=..&timestamp=.." 也解析（无独立时间戳头时；Get 返回解码值）。
	combined := "signature=" + url.QueryEscape(giteeGoldenSign) + "&timestamp=" + giteeGoldenTS
	sig, ts = GiteeTokenParts(combined, "")
	if sig != giteeGoldenSign || ts != giteeGoldenTS {
		t.Fatalf("组合形态解析错: %q %q", sig, ts)
	}
	// 纯密码模式：无时间戳。
	sig, ts = GiteeTokenParts("plain-password", "")
	if sig != "plain-password" || ts != "" {
		t.Fatalf("密码模式解析错: %q %q", sig, ts)
	}
}

func TestNormalizeGiteeEvent(t *testing.T) {
	cases := map[string]string{
		"Push Hook":           "push",
		"push_hooks":          "push",
		"Merge Request Hook":  "merge_request",
		"merge_request_hooks": "merge_request",
		"Tag Push Hook":       "tag_push",
		"Note Hook":           "note",
		"Pipeline Hook":       "pipeline",
		"Test Hook":           "test",
		"Something Else":      "something else", // 未知值折叠小写交给 allowlist 判定
	}
	for in, want := range cases {
		if got := NormalizeGiteeEvent(in); got != want {
			t.Errorf("NormalizeGiteeEvent(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseGiteeWebhookPayload(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"hook_name": "merge_request_hooks",
		"sender":    map[string]any{"login": "zhang-san"},
	})
	h := http.Header{}
	h.Set("X-Gitee-Event", "Merge Request Hook")
	p, err := ParseGiteeWebhookPayload(h, body)
	if err != nil || p.Event != "merge_request" || p.SenderID != "zhang-san" {
		t.Fatalf("payload = %+v err = %v", p, err)
	}
	// 头缺失回退 hook_name；sender 缺失回退 user.login。
	body2, _ := json.Marshal(map[string]any{
		"hook_name": "push_hooks",
		"user":      map[string]any{"login": "li-si"},
	})
	p2, err := ParseGiteeWebhookPayload(http.Header{}, body2)
	if err != nil || p2.Event != "push" || p2.SenderID != "li-si" {
		t.Fatalf("fallback = %+v err = %v", p2, err)
	}
	if _, err := ParseGiteeWebhookPayload(http.Header{}, []byte("not-json")); err == nil {
		t.Fatal("非法 JSON 必须报错")
	}
}

func TestGiteePing(t *testing.T) {
	var gotPath string
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"full_name":"acme/app"}`))
	})
	if err := client.Ping(context.Background(), RepoRef{BaseURL: srv.URL, ProjectID: "acme/app"}); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if gotPath != "/api/v5/repos/acme/app" {
		t.Fatalf("path = %s", gotPath)
	}
	c401, s401 := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	if err := c401.Ping(context.Background(), RepoRef{BaseURL: s401.URL, ProjectID: "a/b"}); err != ErrUnauthorized {
		t.Fatalf("401 err = %v", err)
	}
	c404, s404 := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	err := c404.Ping(context.Background(), RepoRef{BaseURL: s404.URL, ProjectID: "a/b"})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("404 err = %v", err)
	}
}

type hookReq struct {
	method string
	path   string
	form   url.Values
	auth   string
}

func TestGiteeEnsureWebhookCreatesSigned(t *testing.T) {
	var mu sync.Mutex
	var reqs []hookReq
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = r.ParseForm()
		reqs = append(reqs, hookReq{r.Method, r.URL.EscapedPath(), r.PostForm, r.Header.Get("Authorization")})
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 7, "url": "https://other.example/hook"}})
			return
		}
		w.WriteHeader(201)
	})
	hookURL := "http://server.local/api/v1/repos/repo1/webhook"
	if err := client.EnsureWebhook(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app", Token: "tok"}, hookURL, "wh-secret"); err != nil {
		t.Fatalf("EnsureWebhook: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("应有一次 list + 一次 create: %+v", reqs)
	}
	created := reqs[1]
	if created.method != http.MethodPost || created.path != "/api/v5/repos/acme/app/hooks" {
		t.Fatalf("create = %+v", created)
	}
	f := created.form
	if f.Get("url") != hookURL || f.Get("password") != "wh-secret" ||
		f.Get("encryption_type") != "1" || f.Get("push_events") != "true" ||
		f.Get("merge_requests_events") != "true" {
		t.Fatalf("create form = %v（必须签名模式 + 最小事件集）", f)
	}
}

func TestGiteeEnsureWebhookRotatesExisting(t *testing.T) {
	var mu sync.Mutex
	var patch hookReq
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Method == http.MethodGet {
			mu.Lock()
			resp := []map[string]any{{"id": 11, "url": "http://server.local/api/v1/repos/repo1/webhook"}}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		mu.Lock()
		patch = hookReq{r.Method, r.URL.EscapedPath(), r.PostForm, r.Header.Get("Authorization")}
		mu.Unlock()
		w.WriteHeader(200)
	})
	hookURL := "http://server.local/api/v1/repos/repo1/webhook/" // 尾斜杠变体也要匹配
	if err := client.EnsureWebhook(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app"}, hookURL, "rotated"); err != nil {
		t.Fatalf("EnsureWebhook rotate: %v", err)
	}
	if patch.method != http.MethodPatch || patch.path != "/api/v5/repos/acme/app/hooks/11" {
		t.Fatalf("patch = %+v（已存在同 URL hook 必须轮换密钥而非重复建 hook）", patch)
	}
	if patch.form.Get("password") != "rotated" || patch.form.Get("encryption_type") != "1" {
		t.Fatalf("patch form = %v", patch.form)
	}
}

func TestGiteeMergeRequestDiff(t *testing.T) {
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/api/v5/repos/acme/app/pulls/7/files" {
			t.Errorf("path = %s", r.URL.EscapedPath())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 2,
			"files": []map[string]any{
				{"filename": "a.go", "patch": "@@ +a", "status": "added"},
				{"filename": "b.go", "patch": "@@ -b", "status": "removed"},
			},
		})
	})
	files, err := client.MergeRequestDiff(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app"}, 7)
	if err != nil {
		t.Fatalf("MergeRequestDiff: %v", err)
	}
	if len(files) != 2 || files[0].Path != "a.go" || !files[0].NewFile || !files[1].DeletedFile {
		t.Fatalf("files = %+v", files)
	}
}
