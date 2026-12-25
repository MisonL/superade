package observability

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestMiddlewareCountsRequests 是验收口径「打请求→计数变化」的直接证明：
// 中间件必须按路由模板+方法+状态计数，并让时延直方图入账。
func TestMiddlewareCountsRequests(t *testing.T) {
	m := NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /api/v1/boom", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	})
	srv := httptest.NewServer(m.Middleware(mux))
	defer srv.Close()

	for i, tc := range []struct{ method, path string }{
		{"GET", "/api/v1/ping"},
		{"GET", "/api/v1/ping"},
		{"POST", "/api/v1/boom"},
	} {
		req, err := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %d %s %s: %v", i, tc.method, tc.path, err)
		}
		resp.Body.Close()
	}

	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("/api/v1/ping", "GET", "200")); got != 2 {
		t.Fatalf("ping counter = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues("/api/v1/boom", "POST", "500")); got != 1 {
		t.Fatalf("boom counter = %v, want 1", got)
	}
	if n := testutil.CollectAndCount(m.httpRequestDur); n == 0 {
		t.Fatal("duration histogram has no observations")
	}
}

// TestMiddlewareCollapsesUnmatchedRoutes 钉死基数防线：未命中路由统一
// not_found，外部乱打的原始路径绝不进指标标签。
func TestMiddlewareCollapsesUnmatchedRoutes(t *testing.T) {
	m := NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/ping", func(w http.ResponseWriter, _ *http.Request) {})
	srv := httptest.NewServer(m.Middleware(mux))
	defer srv.Close()

	for _, p := range []string{"/api/v1/secret/scan/a", "/etc/passwd", "/admin/../x"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if got := testutil.ToFloat64(m.httpRequests.WithLabelValues(unmatchedRoute, "GET", "404")); got != 3 {
		t.Fatalf("not_found counter = %v, want 3", got)
	}
	var sb strings.Builder
	h := m.Handler()
	req := httptest.NewRequest("GET", "/metrics", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	sb.WriteString(rec.Body.String())
	for _, leak := range []string{"secret", "passwd", "admin"} {
		if strings.Contains(sb.String(), leak) {
			t.Fatalf("unmatched path leaked into metrics exposition: %q", leak)
		}
	}
}

func TestObservationMethodsAreNilSafe(t *testing.T) {
	var m *Metrics
	m.ObserveRunTransition("queued", "claimed")
	m.ObserveTriggerOutcome("wake")
	m.ObserveInbound("feishu", "accept")
	m.ObserveLeaseReclaimed("queued")
	m.ObserveRunDispatch("qwen-code")
	m.ObserveVCSReadback("gitee", "pr_tip", nil)
	m.ObserveAuditAppend(1)
	if h := m.Handler(); h == nil {
		t.Fatal("nil metrics must still serve a handler")
	}
}

// TestRunDispatchAndVCSReadbackFolding 钉死 MISON-37 新增两指标：
// 已知标签直落，注册表/枚举外的值折叠为 other——外部可影响的字符串绝不原样进标签。
func TestRunDispatchAndVCSReadbackFolding(t *testing.T) {
	m := NewMetrics()
	m.ObserveRunDispatch("qwen-code")
	m.ObserveRunDispatch("qwen-code")
	m.ObserveRunDispatch("claude-code")
	m.ObserveRunDispatch("some-unknown-cli-9527")
	if got := testutil.ToFloat64(m.runDispatch.WithLabelValues("qwen-code")); got != 2 {
		t.Fatalf("qwen-code dispatch = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.runDispatch.WithLabelValues("other")); got != 1 {
		t.Fatalf("未知 harness 应折叠 other = %v, want 1", got)
	}

	err := http.ErrHandlerTimeout
	m.ObserveVCSReadback("gitee", "ci_pipeline", nil)
	m.ObserveVCSReadback("gitee", "ci_pipeline", err)
	m.ObserveVCSReadback("codeup", "pr_tip", err) // host_kind 词表内但回读面未接通：按 other 计
	if got := testutil.ToFloat64(m.vcsReadback.WithLabelValues("gitee", "ci_pipeline", "ok")); got != 1 {
		t.Fatalf("gitee ci ok = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.vcsReadback.WithLabelValues("gitee", "ci_pipeline", "error")); got != 1 {
		t.Fatalf("gitee ci error = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.vcsReadback.WithLabelValues("other", "pr_tip", "error")); got != 1 {
		t.Fatalf("非 gitlab/gitee provider 应折叠 other = %v, want 1", got)
	}
}

func TestHandlerExposesCatalog(t *testing.T) {
	m := NewMetrics()
	m.ObserveRunTransition("queued", "claimed")
	m.ObserveTriggerOutcome("steer")
	m.ObserveInbound("gitlab", "duplicate")
	m.ObserveLeaseReclaimed("orphaned")

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"superade_run_transitions_total", `from="queued",to="claimed"`,
		"superade_trigger_outcomes_total", `outcome="steer"`,
		"superade_inbound_callbacks_total", `provider="gitlab",verdict="duplicate"`,
		"superade_leases_reclaimed_total", `to="orphaned"`,
		"superade_audit_append_duration_seconds",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics exposition missing %q", want)
		}
	}
}
