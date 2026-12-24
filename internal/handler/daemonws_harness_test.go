package handler

// MISON-31：run.prepare harness 点名的确定性（多 harness 上报后不得用 map 随机序）。

import "testing"

func TestPreferredHarnessDeterministic(t *testing.T) {
	// 有 hello 顺序：点名第 1 个（daemon 侧 --harness auto 的优先级首位）。
	if got := preferredHarness([]string{"claude-code", "qwen-code"}, map[string]bool{"claude-code": false, "qwen-code": false}); got != "claude-code" {
		t.Fatalf("应取顺序首位: %q", got)
	}
	// 无顺序（旧版 daemon）：按名称稳定排序兜底。
	if got := preferredHarness(nil, map[string]bool{"qwen-code": true, "claude-code": false}); got != "claude-code" {
		t.Fatalf("兜底应稳定排序: %q", got)
	}
	if got := preferredHarness(nil, nil); got != "" {
		t.Fatalf("两者皆空应空串: %q", got)
	}
}
