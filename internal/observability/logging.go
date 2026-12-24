package observability

// 结构化日志（ADR-015）：SUPERADE_LOG_FORMAT=json 可选；request_id 入站
// 没有就生成、出站透传；错误日志经 slog 记录 source（file:line）。
//
// 旧代码大量使用 *log.Logger（handler/service/daemon hub 注入式）。为了不做
// 全仓改写，Setup 同时把标准库 log 的输出桥接进同一个脱敏 handler：
// log.Printf 的行会转成 info 级 slog 记录（消息文本仍被清扫），
// 请求路径上带 ctx 的日志点则用 Logger(ctx)，天然携带 request_id 与 source。

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/superade/superade/internal/ids"
)

// RequestIDHeader 是请求关联 ID 的入站/出站/响应头字段名。
const RequestIDHeader = "X-Request-ID"

// requestIDMaxLen 与字符集约束：外部头不可信，超长或含控制字符直接丢弃重生成，
// 防日志注入与标签/消息膨胀。
const requestIDMaxLen = 64

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

type (
	requestIDKey struct{}
	loggerKey    struct{}
)

var (
	mu          sync.RWMutex
	rootLogger  *slog.Logger
	rootHandler slog.Handler
)

func init() {
	// 进程启动即默认开启脱敏与文本格式：即便调用方忘了 Setup，
	// slog.Default() 与 log.Printf 桥也不会把凭据原样漏出去。
	setupHandlers(os.Stderr, "text")
}

// NewHandler 按格式（text|json）构造带脱敏层的 slog handler。
func NewHandler(w io.Writer, format string) (slog.Handler, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "text":
		return newRedactHandler(slog.NewTextHandler(w, &slog.HandlerOptions{AddSource: true})), nil
	case "json":
		return newRedactHandler(slog.NewJSONHandler(w, &slog.HandlerOptions{AddSource: true})), nil
	default:
		return nil, fmt.Errorf("observability: unknown log format %q (want text|json)", format)
	}
}

// Setup 配置进程级日志出口：root Logger、slog.Default 与标准库 log 桥。
// format 取 SUPERADE_LOG_FORMAT 的值（""/text/json）。
func Setup(format string) error {
	h, err := NewHandler(os.Stderr, format)
	if err != nil {
		return err
	}
	install(h)
	return nil
}

func setupHandlers(w io.Writer, format string) {
	h, err := NewHandler(w, format)
	if err != nil {
		// 只可能来自非法 format 参数；调用点保证合法，真发生就是装配 bug。
		panic(err)
	}
	install(h)
}

func install(h slog.Handler) {
	mu.Lock()
	rootLogger = slog.New(h)
	rootHandler = h
	mu.Unlock()
	slog.SetDefault(rootLogger)
}

// LogWriter 把标准库 log 的输出接进当前日志出口（含脱敏）。
// 用法（cmd/server main）：log.SetFlags(0); log.SetOutput(observability.LogWriter())。
// 桥接路径的记录没有调用点 source（log.Logger 不提供），级别统一为 info；
// 需要 source/级别语义的日志点请迁到 slog（Logger(ctx)）。
func LogWriter() io.Writer {
	mu.RLock()
	h := rootHandler
	mu.RUnlock()
	return slog.NewLogLogger(h, slog.LevelInfo).Writer()
}

// Current 返回进程根 logger（已含脱敏；不带 request_id）。
func Current() *slog.Logger {
	mu.RLock()
	l := rootLogger
	mu.RUnlock()
	return l
}

// NewRequestLogger 构造直连指定输出的 logger（测试与嵌入式场景用）。
func NewRequestLogger(w io.Writer, format string) (*slog.Logger, error) {
	h, err := NewHandler(w, format)
	if err != nil {
		return nil, err
	}
	return slog.New(h), nil
}

// RequestIDFrom 取当前请求关联 ID；不在请求上下文里时为空串。
func RequestIDFrom(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		return id
	}
	return ""
}

// Logger 返回 ctx 绑定的请求 logger（带 request_id）；无 ctx 注入时退回根 logger。
func Logger(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok {
		return l
	}
	return Current()
}

// RequestIDMiddleware 为每个请求确定 request_id：
// 入站带且合法（字符集+长度受限）就复用，否则生成；写回响应头并注入 ctx，
// 业务代码经 Logger(ctx)/RequestIDFrom(ctx) 贯穿使用。
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := sanitizeRequestID(r.Header.Get(RequestIDHeader))
		if id == "" {
			id = ids.New()
		}
		w.Header().Set(RequestIDHeader, id)
		ctx := context.WithValue(r.Context(), requestIDKey{}, id)
		ctx = context.WithValue(ctx, loggerKey{}, Current().With("request_id", id))
		// 就地更新而不是把 r.WithContext 的新对象传下去：ServeMux 会把匹配到的
		// r.Pattern 写在它收到的那个 Request 上，外层指标中间件靠同一对象
		// 才能读到路由模板（换成副本会让所有请求折叠成 not_found）。
		*r = *r.WithContext(ctx)
		next.ServeHTTP(w, r)
	})
}

func sanitizeRequestID(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" || len(id) > requestIDMaxLen {
		return ""
	}
	if !requestIDPattern.MatchString(id) {
		return ""
	}
	return id
}

// ApplyRequestID 给出站 HTTP 请求透传 request_id（同一请求链跨服务日志可关联）。
// ctx 不在请求上下文里时不改头（伪造头是外部输入，这里只转发自己生成的值）。
func ApplyRequestID(ctx context.Context, header http.Header) {
	if header == nil {
		return
	}
	if id := RequestIDFrom(ctx); id != "" && requestIDPattern.MatchString(id) {
		header.Set(RequestIDHeader, id)
	}
}

// Wrap 组装服务端的标准中间件链：指标 -> request_id -> 业务路由。
// main 与测试共用同一条链，保证「装配后可访问」的验收口径一致。
func Wrap(router http.Handler, m *Metrics) http.Handler {
	return m.Middleware(RequestIDMiddleware(router))
}
