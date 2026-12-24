package handler_test

// MISON-16（M5-E）验收探针（PG，CI postgres:17）：整站装配后
// 「打请求 → 计数变化」必须在真实路由上成立——HTTP 计数带路由模板、
// 审计链 append 直方图有观测样本、入站回调四种判定各归其位，
// 且每个响应都携带 X-Request-ID。

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/superade/superade/internal/observability"
)

func gatherFams(t *testing.T, m *observability.Metrics) []*dto.MetricFamily {
	t.Helper()
	fams, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	return fams
}

func counterValue(t *testing.T, m *observability.Metrics, name string, labels map[string]string) float64 {
	t.Helper()
	for _, fam := range gatherFams(t, m) {
		if fam.GetName() != name {
			continue
		}
		for _, mt := range fam.GetMetric() {
			match := true
			for _, lp := range mt.GetLabel() {
				if want, ok := labels[lp.GetName()]; ok && want != lp.GetValue() {
					match = false
				}
			}
			if match {
				return mt.GetCounter().GetValue()
			}
		}
	}
	t.Fatalf("counter %s %v not found in exposition", name, labels)
	return 0
}

func histogramCount(t *testing.T, m *observability.Metrics, name string) uint64 {
	t.Helper()
	for _, fam := range gatherFams(t, m) {
		if fam.GetName() == name {
			return fam.GetMetric()[0].GetHistogram().GetSampleCount()
		}
	}
	t.Fatalf("histogram %s not found in exposition", name)
	return 0
}

func TestMISON16MetricsFullAssembly(t *testing.T) {
	f := newFixture12(t, "http://server.local")

	owner, _, wsID := f.bootstrap("obs16@corp.cn", "obs16ws")

	// 1) HTTP 计数：路由模板进标签（不是原始 URL）。
	if v := counterValue(t, f.metrics, "superade_http_requests_total", map[string]string{
		"route": "/api/v1/auth/bootstrap", "method": "POST", "status": "201",
	}); v != 1 {
		t.Fatalf("bootstrap counter = %v, want 1", v)
	}
	// 2) 审计链 append 直方图：bootstrap 至少落了一条链事件。
	if n := histogramCount(t, f.metrics, "superade_audit_append_duration_seconds"); n < 1 {
		t.Fatalf("audit append observations = %d, want >= 1", n)
	}

	// 3) 入站回调判定计数：accept / reject / duplicate / dropped。
	f.seedRepo(wsID, "repo16")
	r := f.call("POST", "/api/v1/repos/repo16/verify", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	secret := f.fake.hookSecret
	ts := func() string { return strconv.FormatInt(time.Now().Unix(), 10) }
	ev := func(name string) map[string]any { return map[string]any{"event": name} }

	if got := f.webhookCall("repo16", secret, "obs-1", ts(), ev("pipeline"), nil); got.Status != 200 {
		t.Fatalf("valid event = %+v", got)
	}
	if got := f.webhookCall("repo16", "forged-secret", "obs-2", ts(), ev("pipeline"), nil); got.Status != 401 {
		t.Fatalf("forged event = %+v", got)
	}
	if got := f.webhookCall("repo16", secret, "obs-1", ts(), ev("pipeline"), nil); got.Status != 200 {
		t.Fatalf("replayed event = %+v", got)
	}
	if got := f.webhookCall("repo16", secret, "obs-3", ts(), ev("wiki_page"), nil); got.Status != 202 {
		t.Fatalf("dropped event = %+v", got)
	}
	for verdict, want := range map[string]float64{
		"accept": 1, "reject": 1, "duplicate": 1, "dropped": 1,
	} {
		if v := counterValue(t, f.metrics, "superade_inbound_callbacks_total", map[string]string{
			"provider": "repo", "verdict": verdict,
		}); v != want {
			t.Fatalf("inbound %s counter = %v, want %v", verdict, v, want)
		}
	}
	// 回调路由本身也按模板计数。
	if v := counterValue(t, f.metrics, "superade_http_requests_total", map[string]string{
		"route": "/api/v1/repos/{id}/webhook", "method": "POST", "status": "200",
	}); v != 2 { // accept + duplicate
		t.Fatalf("webhook route counter = %v, want 2", v)
	}

	// 4) request_id 贯穿：直连任意端点都要回带该头。
	resp, err := http.Get(f.srv.URL + "/api/v1/never-matched/whatever")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get(observability.RequestIDHeader) == "" {
		t.Fatal("response missing X-Request-ID")
	}
	if v := counterValue(t, f.metrics, "superade_http_requests_total", map[string]string{
		"route": "not_found", "method": "GET", "status": "404",
	}); v != 1 {
		t.Fatalf("not_found counter = %v, want 1", v)
	}
}

// 入站白名单外的默认拒绝也要计入回调指标（provider 兜底 other）。
func TestMISON16InboundDefaultDenyCounted(t *testing.T) {
	f := newFixture12(t, "http://server.local")
	resp, err := http.Post(f.srv.URL+"/api/v1/integrations/gitlab/surprise", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("default-deny status = %d, want 403", resp.StatusCode)
	}
	if v := counterValue(t, f.metrics, "superade_inbound_callbacks_total", map[string]string{
		"provider": "other", "verdict": "reject",
	}); v != 1 {
		t.Fatalf("default-deny counter = %v, want 1", v)
	}
}
