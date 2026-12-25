package handler

// 入站判定归一（M5-E）：verdict 标签必须是有限枚举，纯函数级钉死，
// 不需要数据库即可跑。

import (
	"testing"

	"github.com/superade/superade/internal/service"
)

func TestInboundVerdictLabel(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{"accept", map[string]any{"status": "accepted"}, "accept"},
		{"duplicate", map[string]any{"status": "duplicate"}, "duplicate"},
		{"dropped", map[string]any{"status": "dropped", "reason": "event_not_allowlisted"}, "dropped"},
		{"pending_claim", map[string]any{"status": "pending_claim", "note": "绑定前不会起 run"}, "pending_claim"},
		{"error-field-is-reject", map[string]any{"error": "signature_invalid", "message": "验签失败"}, "reject"},
		{"unknown-shape-is-reject", map[string]any{"weird": true}, "reject"},
		{"empty-is-reject", map[string]any{}, "reject"},
		{"status-not-string", map[string]any{"status": 42}, "reject"},
	}
	for _, c := range cases {
		if got := service.InboundVerdictLabel(inboundVerdictOf(c.body)); got != c.want {
			t.Errorf("%s: label = %q, want %q", c.name, got, c.want)
		}
	}
}

// inboundVerdictOf 只借 InboundVerdict 的 Body 形态做标签判定测试。
func inboundVerdictOf(body map[string]any) service.InboundVerdict {
	return service.InboundVerdict{Status: 200, Body: body}
}
