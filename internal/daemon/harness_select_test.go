package daemon

// MISON-31 harness registry 选型链路的单元测试（不建 WS 连接）：
// normalizeHarnesses 的三种装配模式、detectHarnesses 的能力协商（auto 跳过不可用、
// 显式点名失败快速报错）、resolveAdapter 的按名取用与不可用显式失败。

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/superade/superade/internal/harness"
)

type fakeHarness struct {
	name string
	ok   bool
	ver  string
}

func (f fakeHarness) Name() string { return f.name }

func (f fakeHarness) Detect(context.Context) (harness.Capabilities, error) {
	if !f.ok {
		return harness.Capabilities{}, errors.New(f.name + ": 二进制不可用")
	}
	return harness.Capabilities{Resume: true, Interrupt: true, UsageSchema: true}, nil
}

func (f fakeHarness) NewSession(context.Context) (harness.Session, error) {
	return nil, errors.New("unused")
}

func (f fakeHarness) Version(context.Context) string { return f.ver }

func testClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	cfg.ServerURL = "ws://x"
	cfg.Token = "t"
	cfg.Workdir = t.TempDir()
	cfg.Log = log.New(os.Stderr, "", 0)
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestNormalizeLegacySingleAdapter(t *testing.T) {
	c := testClient(t, Config{Adapter: fakeHarness{name: "claude-code", ok: true}})
	if len(c.entries) != 1 || c.entries[0].label != "claude-code" {
		t.Fatalf("legacy 单适配器装配错: %+v", c.entries)
	}
}

func TestNormalizeRegistryAutoUsesPriorityOrder(t *testing.T) {
	reg := harness.NewRegistry()
	reg.Register(fakeHarness{name: "claude-code", ok: false, ver: ""})
	reg.Register(fakeHarness{name: "qwen-code", ok: true, ver: "0.30.0"})
	c := testClient(t, Config{Registry: reg, HarnessName: "auto"})
	if len(c.entries) != 2 || c.entries[0].label != "claude-code" {
		t.Fatalf("auto 应保留注册优先级: %+v", c.entries)
	}
	// 多候选下探测失败的项被跳过（可观测降级：日志记录 + 不进入 hello）。
	infos, detected, primary, err := c.detectHarnesses(context.Background())
	if err != nil {
		t.Fatalf("detectHarnesses: %v", err)
	}
	if len(infos) != 1 || infos[0].Name != "qwen-code" || infos[0].Version != "0.30.0" {
		t.Fatalf("hello 应只报可用 harness 并带版本: %+v", infos)
	}
	if primary != "qwen-code" || detected["qwen-code"].adapter.Name() != "qwen-code" {
		t.Fatalf("primary 应为探测通过的第 1 个: %s", primary)
	}
	if !infos[0].Capabilities["usage_schema"] || infos[0].Capabilities["steer_in_flight"] {
		t.Fatalf("能力映射错: %+v", infos[0].Capabilities)
	}
}

func TestNormalizeRegistryExplicitNameIsStrict(t *testing.T) {
	reg := harness.NewRegistry()
	reg.Register(fakeHarness{name: "claude-code", ok: true})
	reg.Register(fakeHarness{name: "qwen-code", ok: false})
	// 显式点名只装该 harness；探测失败必须报错，绝不静默换到别的。
	c := testClient(t, Config{Registry: reg, HarnessName: "qwen-code"})
	if len(c.entries) != 1 || c.entries[0].label != "qwen-code" {
		t.Fatalf("显式点名应单候选: %+v", c.entries)
	}
	if _, _, _, err := c.detectHarnesses(context.Background()); err == nil {
		t.Fatal("显式点名的 harness 不可用时必须报错")
	}
	if _, err := New(Config{ServerURL: "ws://x", Token: "t", Workdir: t.TempDir(),
		Registry: reg, HarnessName: "nope"}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("registry 没有点名 harness 时 New 应报错: %v", err)
	}
}

func TestNormalizeEmptyRegistryFallsBackToAdapter(t *testing.T) {
	c := testClient(t, Config{Adapter: fakeHarness{name: "claude-code", ok: true}, Registry: harness.NewRegistry()})
	if len(c.entries) != 1 || c.entries[0].label != "claude-code" {
		t.Fatalf("空 registry 应回落单适配器: %+v", c.entries)
	}
	if _, err := New(Config{ServerURL: "ws://x", Token: "t", Workdir: t.TempDir()}); err == nil {
		t.Fatal("Adapter 与 Registry 皆缺时应报错")
	}
}

func TestResolveAdapterSelection(t *testing.T) {
	c := testClient(t, Config{Adapter: fakeHarness{name: "claude-code", ok: true}})
	c.mu.Lock()
	c.detected = map[string]harnessEntry{
		"claude-code": {label: "claude-code", adapter: fakeHarness{name: "claude-code", ok: true}},
		"qwen-code":   {label: "qwen-code", adapter: fakeHarness{name: "qwen-code", ok: true}},
	}
	c.primary = "claude-code"
	c.mu.Unlock()
	// 空点名 → 主 harness。
	a, label, err := c.resolveAdapter("")
	if err != nil || label != "claude-code" || a.Name() != "claude-code" {
		t.Fatalf("默认选型错: %s %v", label, err)
	}
	// 服务端点名 → 注册表取。
	a, label, err = c.resolveAdapter(" qwen-code ")
	if err != nil || label != "qwen-code" || a.Name() != "qwen-code" {
		t.Fatalf("点名解析错: %s %v", label, err)
	}
	// 点名不在探测集 → 显式失败（附可见原因），不静默回退。
	if _, _, err := c.resolveAdapter("other-cli"); err == nil || !strings.Contains(err.Error(), "qwen-code") {
		t.Fatalf("不可用 harness 应报错并列出已探测项: %v", err)
	}
}
