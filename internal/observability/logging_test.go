package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestNewHandlerRejectsUnknownFormat(t *testing.T) {
	if _, err := NewHandler(&bytes.Buffer{}, "yaml"); err == nil {
		t.Fatal("unknown log format must error, not silently fall back")
	}
	for _, f := range []string{"", "text", "json", "JSON"} {
		if _, err := NewHandler(&bytes.Buffer{}, f); err != nil {
			t.Fatalf("format %q must be accepted: %v", f, err)
		}
	}
}

func TestRequestIDMiddlewareGeneratesAndPropagates(t *testing.T) {
	var buf bytes.Buffer
	setupHandlers(&buf, "json")
	defer setupHandlers(os.Stderr, "text")

	var gotID string
	h := RequestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID = RequestIDFrom(r.Context())
		Logger(r.Context()).Info("handled")
		w.WriteHeader(http.StatusTeapot)
	}))
	req := httptest.NewRequest("GET", "/api/v1/ping", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if gotID == "" {
		t.Fatal("no inbound id: middleware must generate one")
	}
	if rec.Header().Get(RequestIDHeader) != gotID {
		t.Fatalf("response header %q != ctx id %q", rec.Header().Get(RequestIDHeader), gotID)
	}
	var logRec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &logRec); err != nil {
		t.Fatalf("request log line must be json: %v (%s)", err, buf.String())
	}
	if logRec["request_id"] != gotID {
		t.Fatalf("request logger must carry request_id, got %v", logRec)
	}
}

func TestRequestIDMiddlewareReusesValidInbound(t *testing.T) {
	var gotID string
	h := RequestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID = RequestIDFrom(r.Context())
	}))
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set(RequestIDHeader, "trace-abc.123_9")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if gotID != "trace-abc.123_9" {
		t.Fatalf("valid inbound id must be reused, got %q", gotID)
	}
	if rec.Header().Get(RequestIDHeader) != gotID {
		t.Fatal("reused id must be echoed in response header")
	}
}

// 外部头不可信：注入控制字符/超长值必须被丢弃重生成，绝不原样贯穿。
func TestRequestIDMiddlewareSanitizes(t *testing.T) {
	bad := []string{
		"",
		"with space",
		"newline\ninjected",
		strings.Repeat("x", 200),
		"emoji🚀",
	}
	for _, in := range bad {
		var gotID string
		h := RequestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotID = RequestIDFrom(r.Context())
		}))
		req := httptest.NewRequest("GET", "/x", nil)
		if in != "" {
			req.Header.Set(RequestIDHeader, in)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		if gotID == "" || !requestIDPattern.MatchString(gotID) {
			t.Fatalf("inbound %q must be replaced by generated id, got %q", in, gotID)
		}
	}
}

func TestApplyRequestIDOutbound(t *testing.T) {
	ctx := context.WithValue(context.Background(), requestIDKey{}, "out-123")
	hdr := http.Header{}
	ApplyRequestID(ctx, hdr)
	if hdr.Get(RequestIDHeader) != "out-123" {
		t.Fatalf("outbound header = %q", hdr.Get(RequestIDHeader))
	}
	// 非请求上下文不得伪造头。
	hdr2 := http.Header{}
	hdr2.Set(RequestIDHeader, "attacker-value")
	ApplyRequestID(context.Background(), hdr2)
	if hdr2.Get(RequestIDHeader) != "attacker-value" {
		t.Fatal("ApplyRequestID must not touch headers outside a request context")
	}
}

func TestJSONErrorLogCarriesSourceAndRequestID(t *testing.T) {
	var buf bytes.Buffer
	base := slog.NewJSONHandler(&buf, &slog.HandlerOptions{AddSource: true})
	lg := slog.New(newRedactHandler(base)).With("request_id", "req-77")
	lg.Error("boom", "detail", "db down")

	var rec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &rec); err != nil {
		t.Fatalf("json log must be machine parseable: %v", err)
	}
	if rec["request_id"] != "req-77" {
		t.Fatalf("request_id missing: %v", rec)
	}
	src, ok := rec["source"].(map[string]any)
	if !ok || src["file"] == nil {
		t.Fatalf("error log must carry source (file:line): %v", rec)
	}
	if f, _ := src["file"].(string); !strings.HasSuffix(f, "logging_test.go") {
		t.Fatalf("source file = %v, want this test file", src["file"])
	}
}

func TestSetupSwitchesProcessLogger(t *testing.T) {
	// Setup 走 os.Stderr，这里只验证「错误格式显式失败、合法值成功」，
	// 内容级断言由 NewRequestLogger / 脱敏负向测试覆盖。
	if err := Setup("banana"); err == nil {
		t.Fatal("Setup must reject unknown format loudly")
	}
	if err := Setup("json"); err != nil {
		t.Fatalf("Setup(json): %v", err)
	}
	if err := Setup("text"); err != nil {
		t.Fatalf("Setup(text): %v", err)
	}
	if Current() == nil {
		t.Fatal("root logger must be installed")
	}
}
