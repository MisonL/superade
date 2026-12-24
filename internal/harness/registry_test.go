package harness

import (
	"context"
	"testing"
)

// stubAdapter 只做注册表行为验证（能力值无意义）。
type stubAdapter struct {
	name string
}

func (s stubAdapter) Name() string { return s.name }
func (s stubAdapter) Detect(context.Context) (Capabilities, error) {
	return Capabilities{}, nil
}
func (s stubAdapter) NewSession(context.Context) (Session, error) { return nil, nil }

func TestRegistryPreservesRegistrationOrder(t *testing.T) {
	r := NewRegistry()
	r.Register(stubAdapter{name: "qwen-code"})
	r.Register(stubAdapter{name: "claude-code"})
	if got := r.OrderedAdapters(); len(got) != 2 || got[0].Name() != "qwen-code" || got[1].Name() != "claude-code" {
		t.Fatalf("OrderedAdapters 应保持注册序: %v", namesOf(got))
	}
	// Names() 保持稳定的字母序（枚举展示口径）。
	if got := r.Names(); got[0] != "claude-code" || got[1] != "qwen-code" {
		t.Fatalf("Names 应字母序: %v", got)
	}
	// 重名替换：实现更新但位次不变（优先级不被覆盖掉重排）。
	r2 := NewRegistry()
	r2.Register(stubAdapter{name: "a"})
	r2.Register(stubAdapter{name: "b"})
	r2.Register(stubAdapter{name: "c"})
	r2.Register(stubAdapter{name: "a"})
	if got := r2.OrderedAdapters(); got[0].Name() != "a" || got[1].Name() != "b" || got[2].Name() != "c" {
		t.Fatalf("重名注册应保持原位: %v", namesOf(got))
	}
}

func TestStandardRegistryPriority(t *testing.T) {
	r := StandardRegistry("", "")
	got := r.OrderedAdapters()
	// SPEC-P1-04 锁定：P1a 首发 Claude Code、P1b 国产 CLI 次之；auto 选型按此优先级。
	if len(got) != 2 || got[0].Name() != "claude-code" || got[1].Name() != "qwen-code" {
		t.Fatalf("StandardRegistry 优先级应为 claude-code → qwen-code，实际 %v", namesOf(got))
	}
}

func namesOf(as []Adapter) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.Name())
	}
	return out
}
