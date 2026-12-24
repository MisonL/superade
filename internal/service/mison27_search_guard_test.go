package service

// MISON-27 搜索口径的防漂移守卫（纯文件断言，不需要数据库）：
// EXPLAIN 测试（mison27_search_pg_test.go）内联了与服务层一致的查询形状；
// db/queries/issue.sql 若改动这些关键片段而测试没跟上，这里先红。

import (
	"os"
	"strings"
	"testing"
)

func TestSearchArgsShape(t *testing.T) {
	// 空/全空白 => 双 nil（不过滤）。
	q, p := searchArgs("   ")
	if q != nil || p != nil {
		t.Fatalf("空白查询应返回 nil: %v %v", q, p)
	}
	// 元字符逐字面转义。
	q, p = searchArgs("50%_a\\b")
	if *q != "50%_a\\b" {
		t.Fatalf("q 保留原词: %q", *q)
	}
	if want := "%50\\%\\_a\\\\b%"; *p != want {
		t.Fatalf("pattern = %q, want %q", *p, want)
	}
	// 超长词按 rune（非字节）截断。
	long := strings.Repeat("回放", 200) // 400 rune
	q, p = searchArgs(long)
	if len([]rune(*q)) != maxSearchRunes {
		t.Fatalf("截断长度 = %d runes, want %d", len([]rune(*q)), maxSearchRunes)
	}
	if !strings.HasPrefix(*q, "回放") || strings.Contains(*q, "\x00") {
		t.Fatal("截断必须落在 rune 边界且内容合法")
	}
}

func TestSearchQueryShapeAnchors(t *testing.T) {
	raw, err := os.ReadFile("../../db/queries/issue.sql")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	anchors := []string{
		"i.search_text ILIKE sqlc.narg('q_pattern')::text",
		"similarity(i.search_text, sqlc.narg('q')::text)",
		"i.number DESC, i.id",
		"search_text ILIKE sqlc.narg('q_pattern')::text",
		"similarity(search_text, sqlc.narg('q')::text)",
		"created_at, id",
	}
	for _, a := range anchors {
		if !strings.Contains(s, a) {
			t.Errorf("db/queries/issue.sql 缺少关键片段（与 mison27 测试内联形状一致性依赖它）: %q", a)
		}
	}
	mig, err := os.ReadFile("../../migrations/0011_replay_search.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{
		"issue_search_trgm_idx", "comment_search_trgm_idx", "gin_trgm_ops", "WITH SCHEMA public",
	} {
		if !strings.Contains(string(mig), a) {
			t.Errorf("0011 迁移缺少 %q（EXPLAIN 测试断言过它）", a)
		}
	}
}
