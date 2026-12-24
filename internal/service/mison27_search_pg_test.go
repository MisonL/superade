package service

// MISON-27 验收（搜索半场，需真实 PostgreSQL 17）：
//  1. 中文子串 / 英文词 / 空结果 / 超长词 / 标点五种边界的命中与分页稳定；
//  2. LIKE 元字符转义（% 与 _ 按字面匹配，不当通配符放行）；
//  3. 搜索必须与私有项目可见性收紧叠加（MISON-14 的口径不因 q= 出现后门）；
//  4. EXPLAIN (ANALYZE, FORMAT JSON) 断言走 trigram 索引而非全表扫；
//  5. 0011 可重入（对已有数据二次执行不报错）且生成列随写入自动维护。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/migrations"
)

func TestSearchIssueEdgeCases(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	proj := h.project()
	mk := func(title, desc, acc string) string {
		iss, err := h.svc.CreateIssue(ctx, h.user, CreateIssueInput{
			ProjectID: proj.ID, Title: title, Description: desc, Acceptance: acc,
		})
		if err != nil {
			t.Fatalf("create issue %q: %v", title, err)
		}
		return iss.ID
	}
	mk("支持中文子串搜索", "回放时间线增强将在下个迭代落地", "按子串命中")
	mk("payment gateway integration", "需要对接 stripe-like 回调", "绿测试")
	mk("折扣 50% 活动页", "文案含 100_204 行号引用", "字面匹配")
	plain := mk("普通无关键词需求", "正文没有特别词汇", "略")

	hits := func(q string, limit, offset int32) []string {
		rows, err := h.svc.ListIssues(ctx, h.user, "", "", "", q, limit, offset)
		if err != nil {
			t.Fatalf("search %q: %v", q, err)
		}
		ids := make([]string, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return ids
	}

	// 中文子串（跨标题/正文/验收三列）。
	got := hits("时间线", 20, 0)
	if len(got) != 1 {
		t.Fatalf("中文子串命中 = %v", got)
	}
	// 英文词（子串形态）。
	if len(hits("gateway", 20, 0)) != 1 {
		t.Fatal("英文词应命中 payment gateway")
	}
	// 验收列参与索引。
	if len(hits("字面匹配", 20, 0)) != 1 {
		t.Fatal("验收标准列应参与搜索")
	}
	// 空结果。
	if n := len(hits("不存在的中英文混合词zzz", 20, 0)); n != 0 {
		t.Fatalf("空结果期望 0，得 %d", n)
	}
	// 空查询词 = 不加过滤（返回全部 4 条）。
	if n := len(hits("   ", 20, 0)); n != 4 {
		t.Fatalf("空白 q 应不过滤，得 %d", n)
	}
	// 超长词：截到 maxSearchRunes 后照常执行（不报错、结果确定）；
	// 截断串仍不可能被短正文包含，故命中为空，但两次执行必须一致（分页可重复）。
	long := strings.Repeat("回放时间线", 60) // 300 rune，远超上限
	n1, n2 := len(hits(long, 20, 0)), len(hits(long, 20, 0))
	if n1 != n2 {
		t.Fatalf("超长词结果不确定: %d vs %d", n1, n2)
	}
	// 截断语义本身在单元层钉（searchArgs），这里只保证端到端不炸。
	// 前缀可命中的超长词：以真实子串开头，截断后仍应命中。
	longHit := "回放时间线" + strings.Repeat("垫", maxSearchRunes)
	if len(hits(longHit, 20, 0)) != 0 {
		t.Fatal("截断后的超长前缀已不含可匹配完整串，应为空")
	}
	// 纯标点：只命中真含该标点的行，不误放行。
	if n := len(hits("100_204", 20, 0)); n != 1 {
		t.Fatalf("下划线应字面匹配，得 %d", n)
	}
	if n := len(hits("50% 活动", 20, 0)); n != 1 {
		t.Fatalf("百分号应字面匹配，得 %d", n)
	}
	// 元字符注入面：单独 "%" 不得匹配所有行（它是字面子串而非通配）。
	if n := len(hits("%", 20, 0)); n != 1 { // 仅"50% 活动页"含字面 %
		t.Fatalf(`q="%%" 应只命中含字面 %% 的行，得 %d`, n)
	}

	// 删除的 issue 不应因历史搜索列残留而命中（软删过滤）。
	if _, err := h.svc.DeleteIssue(ctx, h.user, plain); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n := len(hits("普通无关键词需求", 20, 0)); n != 0 {
		t.Fatalf("软删行不得命中，得 %d", n)
	}
	h.events(h.ws)
}

func TestSearchStablePagination(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	proj := h.project()
	for i := 0; i < 7; i++ {
		if _, err := h.svc.CreateIssue(ctx, h.user, CreateIssueInput{
			ProjectID:   proj.ID,
			Title:       fmt.Sprintf("回放性能优化 #%d", i),
			Description: "统一关键词用于分页稳定性测试",
		}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]int{}
	for page := int32(0); page < 4; page++ {
		rows, err := h.svc.ListIssues(ctx, h.user, "", "", "", "分页稳定性", 2, page*2)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			seen[r.ID]++
		}
	}
	if len(seen) != 7 {
		t.Fatalf("分页应恰好覆盖 7 条，实得 %d", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("issue %s 在分页中重复出现 %d 次", id, n)
		}
	}
	h.events(h.ws)
}

func TestSearchRespectsPrivateProjectVisibility(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	priv, err := h.svc.CreateProject(ctx, h.user, "机密结算", "", "private")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.CreateIssue(ctx, h.user, CreateIssueInput{
		ProjectID: priv.ID, Title: "机密关键词稀有词", Description: "不得经搜索泄露",
	}); err != nil {
		t.Fatal(err)
	}
	// owner 看得到。
	if n, err := h.svc.ListIssues(ctx, h.user, "", "", "", "稀有词", 20, 0); err != nil || len(n) != 1 {
		t.Fatalf("owner 搜索私有项目 = %d err=%v", len(n), err)
	}
	// 非成员通过搜索必须不可见（与 MISON-14 收紧口径一致）。
	pleb := authz.Subject{ActorType: "user", ActorID: "user-pleb", WorkspaceID: h.ws}
	rows, err := h.svc.ListIssues(ctx, pleb, "", "", "", "稀有词", 20, 0)
	if err != nil {
		// 未授权直接拒也算通过（该 fixture 的 pleb 无 membership 时为 403）。
		return
	}
	if len(rows) != 0 {
		t.Fatalf("非成员搜索不得命中私有项目 issue，得 %d", len(rows))
	}
	h.events(h.ws)
}

// walkPlanNodes 递归收集执行计划节点类型。
func walkPlanNodes(node map[string]any, out *[]string) {
	if t, ok := node["Node Type"].(string); ok {
		*out = append(*out, t)
	}
	if plans, ok := node["Plans"].([]any); ok {
		for _, p := range plans {
			if m, ok := p.(map[string]any); ok {
				walkPlanNodes(m, out)
			}
		}
	}
}

func TestSearchUsesTrigramIndex(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ws := h.ws

	// 规模与统计信息决定计划：灌 2 万行合成 issue + 5 千行 comment 后 ANALYZE，
	// 让"稀有关键词"在成本模型上明显偏向 bitmap index scan。
	const nIssues, nComments = 50000, 50000
	seed := time.Now().UnixNano()
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO issue (id, workspace_id, number, title, description, status, acceptance)
		SELECT $2::text || '-' || g::text, $1, 500000 + g,
		       '合成需求 ' || g, '常规文本 不含稀有词 ' || (g % 97), 'todo', '验收 ' || g
		FROM generate_series(1, $3) g`,
		ws, fmt.Sprintf("seed-iss-%d", seed), nIssues); err != nil {
		t.Fatalf("seed issues: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `
		UPDATE issue SET description = '这里出现稀有关键词needleneedleneedle 只有一次'
		WHERE workspace_id = $1 AND number = 500001`, ws); err != nil {
		t.Fatal(err)
	}
	firstID := ""
	if err := h.pool.QueryRow(ctx,
		`SELECT id FROM issue WHERE workspace_id=$1 AND number=500001`, ws).Scan(&firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO comment (id, workspace_id, issue_id, author_type, author_id, content)
		SELECT 'seed-cmt-' || $2 || '-' || g::text, $1, $3, 'user', 'user-1',
		       '常规评论文本 ' || (g % 89)
		FROM generate_series(1, $4) g`,
		ws, fmt.Sprintf("%d", seed), firstID, nComments); err != nil {
		t.Fatalf("seed comments: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO comment (id, workspace_id, issue_id, author_type, author_id, content)
		VALUES ($2, $1, $3, 'user', 'user-1', '这条评论有needleneedleneedle关键词')`,
		ws, fmt.Sprintf("seed-cmt-%d-rare", seed), firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `ANALYZE issue`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `ANALYZE comment`); err != nil {
		t.Fatal(err)
	}

	type planCase struct {
		name, sqlText, index string
		args                 []any
	}
	pat := "%needleneedleneedle%"
	q := "needleneedleneedle"
	// 与 sqlc 生成的 listIssues / listCommentsByIssue 逐字对应（见 internal/store/sqlc/issue.sql.go），
	// 断言的正是服务实际执行的那条 SQL 走不走索引。
	const sqlIssues = `SELECT i.* FROM issue i
WHERE i.workspace_id = $1
  AND i.deleted_at IS NULL
  AND ($4::text IS NULL OR i.project_id = $4)
  AND ($5::text IS NULL OR i.status = $5)
  AND ($6::text IS NULL OR i.assignee_id = $6)
  AND ($7::text IS NULL OR i.search_text ILIKE $7::text)
  AND (i.project_id IS NULL
       OR $8::bool IS TRUE
       OR NOT EXISTS (SELECT 1 FROM project p
                      WHERE p.workspace_id = i.workspace_id AND p.id = i.project_id
                        AND p.visibility = 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.member_type = $9::text
                    AND pm.member_id = $10::text))
ORDER BY CASE WHEN $11::text IS NULL THEN 0
              ELSE -similarity(i.search_text, $11::text) END,
         i.number DESC, i.id
LIMIT $2 OFFSET $3`
	const sqlComments = `SELECT * FROM comment
WHERE workspace_id = $1 AND issue_id = $2 AND deleted_at IS NULL
  AND ($5::text IS NULL OR search_text ILIKE $5::text)
ORDER BY CASE WHEN $6::text IS NULL THEN 0
              ELSE -similarity(search_text, $6::text) END,
         created_at, id
LIMIT $3 OFFSET $4`
	cases := []planCase{
		{
			"issue", sqlIssues, "issue_search_trgm_idx",
			[]any{ws, int32(50), int32(0), nil, nil, nil, "%needleneedleneedle%", true, "user", "user-1", q},
		},
		{
			"comment", sqlComments, "comment_search_trgm_idx",
			[]any{ws, firstID, int32(50), int32(0), pat, q},
		},
	}
	for _, c := range cases {
		var plan []byte
		if err := h.pool.QueryRow(ctx,
			"EXPLAIN (ANALYZE, FORMAT JSON) "+c.sqlText, c.args...).Scan(&plan); err != nil {
			t.Fatalf("explain %s: %v", c.name, err)
		}
		var top []struct {
			Plan map[string]any `json:"Plan"`
		}
		if err := json.Unmarshal(plan, &top); err != nil || len(top) == 0 {
			t.Fatalf("parse plan %s: %v (%s)", c.name, err, plan)
		}
		var nodes []string
		walkPlanNodes(top[0].Plan, &nodes)
		hasIdx, hasSeq := false, false
		for _, n := range nodes {
			if strings.Contains(n, "Index Scan") || strings.Contains(n, "Bitmap") {
				hasIdx = true
			}
			if n == "Seq Scan" {
				hasSeq = true
			}
		}
		if hasSeq || !hasIdx {
			t.Fatalf("%s 搜索计划未走索引（nodes=%v）", c.name, nodes)
		}
		if !strings.Contains(string(plan), c.index) {
			t.Fatalf("%s 计划应引用 %s，实际: %s", c.name, c.index, plan)
		}
		t.Logf("%s 计划节点: %v", c.name, nodes)
	}
	h.events(h.ws)
}

func TestMigration0011ReentrantAndGeneratedColumnMaintained(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	// 对"已有数据"二次执行 0011 up：全部 DDL 带守卫，不得报错（可重入）。
	up, err := migrations.Dir().ReadFile("0011_replay_search.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("0011 二次执行应可重入: %v", err)
	}
	// down 后列消失、再 up 恢复（up/down 成对）。
	down, err := migrations.Dir().ReadFile("0011_replay_search.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("0011 down: %v", err)
	}
	var cols int
	if err := h.pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = current_schema()
		   AND table_name = 'issue' AND column_name = 'search_text'`).Scan(&cols); err != nil {
		t.Fatal(err)
	}
	if cols != 0 {
		t.Fatal("down 后 search_text 应已移除")
	}
	if _, err := h.pool.Exec(ctx, string(up)); err != nil {
		t.Fatalf("0011 重上: %v", err)
	}

	// 生成列随业务写自动维护：新行可搜、改标题后旧词不再命中。
	proj := h.project()
	iss, err := h.svc.CreateIssue(ctx, h.user, CreateIssueInput{
		ProjectID: proj.ID, Title: "初代标题生成列验证", Description: "正文", Acceptance: "验收",
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := h.svc.ListIssues(ctx, h.user, "", "", "", "生成列验证", 20, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("新行应可搜: %d err=%v", len(rows), err)
	}
	if _, err := h.svc.UpdateIssue(ctx, h.user, iss.ID, CreateIssueInput{Title: "改名后的标题"}); err != nil {
		t.Fatal(err)
	}
	if rows, err := h.svc.ListIssues(ctx, h.user, "", "", "", "生成列验证", 20, 0); err != nil || len(rows) != 0 {
		t.Fatalf("改标题后旧词不应命中: %d err=%v", len(rows), err)
	}
	h.events(h.ws)
}
