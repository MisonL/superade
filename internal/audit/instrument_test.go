package audit

import (
	"context"
	"testing"
	"time"
)

// OnAppend 是 M5-E 的观测挂点：成败都必须入账（失败的 append 恰恰是锁竞争/
// 慢写的证据），且 nil 时零成本。
func TestAppenderOnAppendHooks(t *testing.T) {
	var calls []time.Duration
	a := &Appender{Key: nil, OnAppend: func(d time.Duration) { calls = append(calls, d) }}

	// 未配置链密钥：快速失败，但耗时观测不得缺席。
	if _, err := a.Append(context.Background(), nil, AppendInput{}); err == nil {
		t.Fatal("nil key must fail")
	}
	if len(calls) != 1 {
		t.Fatalf("OnAppend calls = %d, want 1", len(calls))
	}

	// 参数不完整：同样先计时再报错。
	a2 := &Appender{Key: make([]byte, 32), OnAppend: func(d time.Duration) { calls = append(calls, d) }}
	if _, err := a2.Append(context.Background(), nil, AppendInput{WorkspaceID: "w"}); err == nil {
		t.Fatal("incomplete event must fail")
	}
	if len(calls) != 2 {
		t.Fatalf("OnAppend calls = %d, want 2", len(calls))
	}

	// 未挂观测不得 panic（生产路径以外装配）。
	plain := &Appender{Key: nil}
	if _, err := plain.Append(context.Background(), nil, AppendInput{}); err == nil {
		t.Fatal("nil key must fail")
	}
}
