// Package observability 是服务端可观测地基（SPEC-P1-01 §4、ADR-015、AGENTS §16）：
// Prometheus 指标 + 带 request_id 的结构化日志 + 日志脱敏 + /metrics 端点。
//
// 指标集刻意少而稳：全部标签都是有限枚举（ServeMux 路由模板、run 状态、
// 回调判定），绝不放用户可控原文，避免标签基数被外部输入打爆。
package observability

import (
	"bufio"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// unmatchedRoute 是所有未命中路由（含扫描器乱打的 URL）共用的标签值：
// 404 也计数，但绝不把原始路径放进标签。
const unmatchedRoute = "not_found"

// apiBuckets 覆盖 API 请求时延的预期分布：缓存级毫秒到 diff/verify 级慢请求。
var apiBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}

// appendBuckets 针对审计链 append（链头行锁 + 事务内 INSERT，毫秒级）。
var appendBuckets = []float64{.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5}

// Metrics 是本进程的全部 Prometheus 指标。收集器注册在自己的 Registry 上，
// 不碰 prometheus.DefaultRegisterer：测试互不污染，多实例装配也安全。
// 观察方法都是 nil 接收者安全的——没接指标就不记录，不 panic。
type Metrics struct {
	registry *prometheus.Registry

	httpRequests     *prometheus.CounterVec
	httpRequestDur   *prometheus.HistogramVec
	runTransitions   *prometheus.CounterVec
	triggerOutcomes  *prometheus.CounterVec
	inboundCallbacks *prometheus.CounterVec
	leasesReclaimed  *prometheus.CounterVec
	budgetAlerts     *prometheus.CounterVec
	wsConnected      *prometheus.GaugeVec
	wsReconnects     *prometheus.CounterVec
	feishuOutbound   *prometheus.CounterVec
	feishuQueue      *prometheus.GaugeVec
	runDispatch      *prometheus.CounterVec
	vcsReadback      *prometheus.CounterVec
	auditAppendDur   prometheus.Histogram
}

func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	m := &Metrics{
		registry: reg,
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_http_requests_total",
			Help: "API 请求计数，按路由模板、方法、HTTP 状态码。",
		}, []string{"route", "method", "status"}),
		httpRequestDur: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "superade_http_request_duration_seconds",
			Help:    "API 请求时延分布，按路由模板、方法（不含 status，控制基数）。",
			Buckets: apiBuckets,
		}, []string{"route", "method"}),
		runTransitions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_run_transitions_total",
			Help: "run 状态迁移成功计数（仅真实落库的迁移入账），按 from/to 状态。",
		}, []string{"from", "to"}),
		triggerOutcomes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_trigger_outcomes_total",
			Help: "trigger_outcome 落库计数，按 outcome 枚举（wake/steer/block/notify/...）。",
		}, []string{"outcome"}),
		inboundCallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_inbound_callbacks_total",
			Help: "入站回调处理计数，按 provider 与判定（accept/reject/duplicate/dropped/pending_claim/limited/error）。",
		}, []string{"provider", "verdict"}),
		leasesReclaimed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_leases_reclaimed_total",
			Help: "过期租约回收计数，按回收目标状态（queued/orphaned/cancelled）。",
		}, []string{"to"}),
		budgetAlerts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_budget_alerts_total",
			Help: "软性预算告警入账计数，按阈值级别（warn/over）；每次真实写入 budget_alert 台账才加一。",
		}, []string{"level"}),
		wsConnected: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "superade_integration_ws_connected",
			Help: "第三方集成出站长连接状态：1=在线，0=离线/重连中。标签 provider 为服务端枚举，integration_id 由已配置的集成行封顶（低基数）。",
		}, []string{"provider", "integration_id"}),
		wsReconnects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_integration_ws_reconnects_total",
			Help: "出站长连接重连触发计数，按 provider 与有界原因（endpoint_fail/dial_fail/read_error/heartbeat_timeout/closed）。",
		}, []string{"provider", "reason"}),
		feishuOutbound: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_feishu_outbound_total",
			Help: "飞书出站投递结算计数，按 target（chat=群回推/user=私聊提醒）与 result（sent/error/suppressed）；成功率 = sent/(sent+error)。",
		}, []string{"target", "result"}),
		feishuQueue: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "superade_feishu_outbound_queue",
			Help: "飞书出站队列水位（每轮投递循环取数）：state=pending|inflight|failed 的行数。failed 增长说明出站持续故障。",
		}, []string{"state"}),
		runDispatch: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_run_dispatch_total",
			Help: "run.prepare 下发的 harness 点名计数（MISON-31 选型链路的服务端出口），按 harness 名。占比 = 各 harness / 总和；注册表外的名字折叠为 other，标签基数封顶。",
		}, []string{"harness"}),
		vcsReadback: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "superade_vcs_readback_total",
			Help: "证据核验的 VCS 回读结算计数（MISON-37），按 provider（host_kind 枚举，越界折叠 other）、op（pr_tip|ci_pipeline）、outcome（ok|error）。Gitee 回读失败率 = provider=\"gitee\" 下 error/(ok+error)。",
		}, []string{"provider", "op", "outcome"}),
		auditAppendDur: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "superade_audit_append_duration_seconds",
			Help:    "审计链单条 append 耗时（含链头行锁等待），覆盖成功与失败路径。",
			Buckets: appendBuckets,
		}),
	}
	for _, c := range []prometheus.Collector{
		m.httpRequests, m.httpRequestDur, m.runTransitions, m.triggerOutcomes,
		m.inboundCallbacks, m.leasesReclaimed, m.budgetAlerts,
		m.wsConnected, m.wsReconnects, m.feishuOutbound, m.feishuQueue,
		m.runDispatch, m.vcsReadback, m.auditAppendDur,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	} {
		// 注册失败只可能是收集器重名等装配 bug，直接爆出来而不是悄悄少一路指标。
		if err := reg.Register(c); err != nil {
			panic("observability: register collector: " + err.Error())
		}
	}
	return m
}

// Registry 暴露本实例的收集注册表：装配方（cmd/server 测试、二次集成）
// 可以 Gather 断言具体子序列，而不用 scrape 文本。
func (m *Metrics) Registry() *prometheus.Registry {
	if m == nil {
		return nil
	}
	return m.registry
}

// Handler 返回 /metrics 的 HTTP 处理器。装配处负责把它挂在鉴权之外，
// 访问边界由部署收口（自托管注意见 docs/observability.md）。
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// ObserveRunTransition 记一次成功落库的 run 状态迁移。
func (m *Metrics) ObserveRunTransition(from, to string) {
	if m == nil {
		return
	}
	m.runTransitions.WithLabelValues(from, to).Inc()
}

// ObserveTriggerOutcome 记一条落库的 trigger_outcome。
func (m *Metrics) ObserveTriggerOutcome(outcome string) {
	if m == nil {
		return
	}
	m.triggerOutcomes.WithLabelValues(outcome).Inc()
}

// ObserveInbound 记一次入站回调的最终判定（verdict 取有限枚举，见 docs/observability.md）。
func (m *Metrics) ObserveInbound(provider, verdict string) {
	if m == nil {
		return
	}
	m.inboundCallbacks.WithLabelValues(provider, verdict).Inc()
}

// ObserveLeaseReclaimed 记一次租约回收后的目标状态。
func (m *Metrics) ObserveLeaseReclaimed(to string) {
	if m == nil {
		return
	}
	m.leasesReclaimed.WithLabelValues(to).Inc()
}

// ObserveBudgetAlert 记一条真实入账的预算告警（level=warn|over）。
// 只在 budget_alert 台账插入成功时调用——去重后不重复计数。
func (m *Metrics) ObserveBudgetAlert(level string) {
	if m == nil {
		return
	}
	m.budgetAlerts.WithLabelValues(level).Inc()
}

// ObserveAuditAppend 记录一次审计链 append 的耗时；供 audit.Appender.OnAppend 挂接。
func (m *Metrics) ObserveAuditAppend(d time.Duration) {
	if m == nil {
		return
	}
	m.auditAppendDur.Observe(d.Seconds())
}

// SetIntegrationWSConnected 设置某条出站长连接的在线态（1/0）。
func (m *Metrics) SetIntegrationWSConnected(provider, integrationID string, connected bool) {
	if m == nil {
		return
	}
	v := 0.0
	if connected {
		v = 1.0
	}
	m.wsConnected.WithLabelValues(provider, integrationID).Set(v)
}

// ObserveIntegrationWSReconnect 记一次长连接重连触发（reason 取有限枚举，
// 绝不容纳远端原文，避免标签基数被外部错误文本打爆）。
func (m *Metrics) ObserveIntegrationWSReconnect(provider, reason string) {
	if m == nil {
		return
	}
	m.wsReconnects.WithLabelValues(provider, reason).Inc()
}

// ObserveFeishuOutbound 记一条出站投递行的结算（target/result 均为服务端枚举）。
func (m *Metrics) ObserveFeishuOutbound(target, result string) {
	if m == nil {
		return
	}
	m.feishuOutbound.WithLabelValues(target, result).Inc()
}

// SetFeishuOutboundQueue 设置出站队列水位（每轮投递循环刷新）。
func (m *Metrics) SetFeishuOutboundQueue(state string, v float64) {
	if m == nil {
		return
	}
	m.feishuQueue.WithLabelValues(state).Set(v)
}

// knownHarnesses 是 run_dispatch 的 harness 标签白名单（与 StandardRegistry
// 注册名一致）。标签基数由服务端枚举封顶：daemon 自报的名字越界一律折叠为
// other，绝不让外部输入直接进标签（本包「指标集刻意少而稳」的底线）。
var knownHarnesses = map[string]bool{"claude-code": true, "qwen-code": true}

// ObserveRunDispatch 记一次 run.prepare 的 harness 点名（MISON-31 选型链路
// 服务端出口，MISON-37 收口指标）。name 为服务端下发的 harness 名。
func (m *Metrics) ObserveRunDispatch(name string) {
	if m == nil {
		return
	}
	if !knownHarnesses[name] {
		name = "other"
	}
	m.runDispatch.WithLabelValues(name).Inc()
}

// ObserveVCSReadback 记一次证据核验的 VCS 回读结算。op 取 pr_tip|ci_pipeline；
// err 非空即 error。provider 越界（未预期 host_kind）折叠为 other，标签基数封顶。
func (m *Metrics) ObserveVCSReadback(provider, op string, err error) {
	if m == nil {
		return
	}
	switch provider {
	case "gitlab", "gitee":
	default:
		provider = "other"
	}
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	m.vcsReadback.WithLabelValues(provider, op, outcome).Inc()
}

// Middleware 给 HTTP 路由记请求计数与时延直方图。
//
// route 标签取 Go 1.22+ ServeMux 匹配后的路由模板（r.Pattern），
// 未命中统一折叠成 "not_found"：路径基数由我们自己注册的路由封顶，
// 外部乱打的 URL 不会进标签。WS 升级按 200 记账（升级即成功）。
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	if m == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		route := routeLabel(r)
		m.httpRequests.WithLabelValues(route, r.Method, strconv.Itoa(rec.status)).Inc()
		m.httpRequestDur.WithLabelValues(route, r.Method).Observe(time.Since(start).Seconds())
	})
}

func routeLabel(r *http.Request) string {
	if r.Pattern == "" {
		return unmatchedRoute
	}
	// r.Pattern 形如 "GET /api/v1/issues/{id}"；method 已有独立标签，route 留路径模板。
	if i := strings.IndexByte(r.Pattern, ' '); i >= 0 {
		return r.Pattern[i+1:]
	}
	return r.Pattern
}

// statusRecorder 捕获最终状态码。必须透传 Hijack/Flush，
// 否则 daemon WS 升级与流式响应会被包装层打断。
type statusRecorder struct {
	http.ResponseWriter
	status  int
	written bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.written {
		s.status = code
		s.written = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.written {
		s.written = true
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := s.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
