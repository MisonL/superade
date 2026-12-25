package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"

	"github.com/superade/superade/internal/observability"
)

// M5-E 验收：server 装配后 /metrics 可访问且不要求 JWT —— 这里连的是
// 最小装配（无数据库，health-only），若此形态都能匿名拉指标，
// 完整装配同一路径同样在鉴权之外（挂载点在 newRouter，先于 mountAPI）。
// 自托管的暴露边界与缓解措施写在 docs/observability.md。
func TestMetricsExposedWithoutAuthInHealthOnlyAssembly(t *testing.T) {
	m := observability.NewMetrics()
	router, _, _, _, err := newRouter(nil, nil, "", nil, "", m)
	if err != nil {
		t.Fatalf("newRouter: %v", err)
	}
	srv := httptest.NewServer(observability.Wrap(router, m))
	defer srv.Close()

	// 先打一发业务请求，让计数类指标有子序列。
	resp, err := http.Get(srv.URL + "/api/v1/ping")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get(observability.RequestIDHeader) == "" {
		t.Fatal("every response must carry X-Request-ID")
	}
	if got := counterValue(t, m, "superade_http_requests_total",
		map[string]string{"route": "/api/v1/ping", "method": "GET", "status": "200"}); got != 1 {
		t.Fatalf("ping counter = %v, want 1", got)
	}

	// 匿名拉取 /metrics。
	req, _ := http.NewRequest("GET", srv.URL+"/metrics", nil)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics (no auth) = %d, want 200", resp2.StatusCode)
	}
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, rerr := resp2.Body.Read(buf)
		sb.Write(buf[:n])
		if rerr != nil {
			break
		}
	}
	body := sb.String()
	// 计数器向量在出现首个子序列前不出现在文本里；完整指标目录由
	// TestHandlerExposesCatalog（先观察再断言）钉死，这里只查必然在列的项。
	for _, want := range []string{
		"superade_http_requests_total",
		"superade_http_request_duration_seconds",
		"superade_audit_append_duration_seconds",
		"go_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics exposition missing %q", want)
		}
	}
}

// 中间件链装配验证：未命中路径折叠为 not_found（外部输入不进标签）。
func TestAssembledChainCollapsesUnknownPaths(t *testing.T) {
	m := observability.NewMetrics()
	router, _, _, _, err := newRouter(nil, nil, "", nil, "", m)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(observability.Wrap(router, m))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/debug/pprof/leak-me")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if got := counterValue(t, m, "superade_http_requests_total",
		map[string]string{"route": "not_found", "method": "GET", "status": "404"}); got != 1 {
		t.Fatalf("not_found counter = %v, want 1", got)
	}
	for _, fam := range mustGather(t, m) {
		for _, mt := range fam.GetMetric() {
			for _, lp := range mt.GetLabel() {
				if strings.Contains(lp.GetValue(), "leak-me") {
					t.Fatalf("raw path leaked into labels: %s=%s", lp.GetName(), lp.GetValue())
				}
			}
		}
	}
}

// counterValue 从 registry 里取指定标签组合的 counter 值（不存在则 fail）。
func counterValue(t *testing.T, m *observability.Metrics, name string, labels map[string]string) float64 {
	t.Helper()
	for _, fam := range mustGather(t, m) {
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
	t.Fatalf("metric %s with labels %v not found", name, labels)
	return 0
}

func mustGather(t *testing.T, m *observability.Metrics) []*dto.MetricFamily {
	t.Helper()
	fams, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	return fams
}
