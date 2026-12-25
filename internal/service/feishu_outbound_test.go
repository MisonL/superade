package service

// MISON-36（M3-F）纯逻辑单测（无 PG）：渲染文案、卡片选择、合并行、身份判定、
// 有界退避与 pref 判定。PG 侧的行为矩阵在 mison36_feishu_out_pg_test.go。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

func row(kind, issueTitle string, num int64, snippet string) sqlc.FeishuOutbound {
	r := sqlc.FeishuOutbound{Kind: kind, Snippet: snippet, IssueTitle: issueTitle, IssueNumber: num}
	if issueTitle != "" {
		r.IssueID = "iss-1"
	}
	return r
}

var noopDeps = feishuRenderDeps{
	StatusLabel:  func(k string) string { return k },
	OpenQuestion: func(_, _ string) string { return "" },
}

func TestRenderReviewUsesCard(t *testing.T) {
	msgType, content := renderFeishuBatch([]sqlc.FeishuOutbound{
		row(domain.NotifyReview, "登录页改版", 7, ""),
	}, noopDeps)
	if msgType != "interactive" {
		t.Fatalf("待评审应发卡片（要人拍板），got %q", msgType)
	}
	card, ok := content.(map[string]any)
	if !ok || card["header"] == nil {
		t.Fatalf("card shape: %+v", content)
	}
	body := mustJSONString(t, card)
	if !strings.Contains(body, "待你处理") || !strings.Contains(body, "登录页改版") ||
		!strings.Contains(body, "进入待评审") {
		t.Fatalf("card content: %s", body)
	}
	if strings.Contains(body, "button") {
		t.Fatal("卡片不得带按钮（审批仍在 Web/CLI）")
	}
}

func TestRenderMergedEventsOneMessage(t *testing.T) {
	msgType, content := renderFeishuBatch([]sqlc.FeishuOutbound{
		row(feishuOutboundKindStatus, "报表导出", 9, "todo|in_review"),
		row(domain.NotifyRejected, "报表导出", 9, "缺空表处理"),
	}, feishuRenderDeps{StatusLabel: func(k string) string {
		return map[string]string{"todo": "待办", "in_review": "待评审"}[k]
	}})
	if msgType != "text" {
		t.Fatalf("打回+状态应并为文本，got %q", msgType)
	}
	body := mustJSONString(t, content)
	if !strings.Contains(body, "2 条更新合并") {
		t.Fatalf("合并提示缺失: %s", body)
	}
	if !strings.Contains(body, "状态变更：待办 → 待评审") || !strings.Contains(body, "评审打回：缺空表处理") {
		t.Fatalf("事件行缺失: %s", body)
	}
}

func TestRenderInquireUsesQuestionSummary(t *testing.T) {
	deps := feishuRenderDeps{OpenQuestion: func(_, _ string) string { return "金额换算取哪个口径？" }}
	msgType, content := renderFeishuBatch([]sqlc.FeishuOutbound{
		row(domain.NotifyBlocked, "对账单", 3, "inquire_awaiting_human"),
	}, deps)
	if msgType != "interactive" {
		t.Fatalf("阻塞需人处理，应发卡片")
	}
	body := mustJSONString(t, content)
	if !strings.Contains(body, "金额换算取哪个口径？") {
		t.Fatalf("问题摘要未进卡片: %s", body)
	}
}

func TestRenderBlockedWithoutQuestion(t *testing.T) {
	_, content := renderFeishuBatch([]sqlc.FeishuOutbound{
		row(domain.NotifyBlocked, "对账单", 3, "inquire_awaiting_human"),
	}, noopDeps)
	body := mustJSONString(t, content)
	if !strings.Contains(body, "澄清问题见需求详情") {
		t.Fatalf("无问题原文时应有兜底文案: %s", body)
	}
}

func TestRenderBlockedEvidenceReasons(t *testing.T) {
	_, content := renderFeishuBatch([]sqlc.FeishuOutbound{
		row(domain.NotifyBlocked, "对账单", 3, "ci_red"),
	}, noopDeps)
	body := mustJSONString(t, content)
	if !strings.Contains(body, "流水线未通过") {
		t.Fatalf("ci_red 应人话化: %s", body)
	}
}

func TestRenderBudgetStandalone(t *testing.T) {
	msgType, content := renderFeishuBatch([]sqlc.FeishuOutbound{
		row(domain.NotifyBudgetOver, "", 0, "项目A预算本期已用 120 / 上限 100 微美元，超出预算"),
	}, noopDeps)
	if msgType != "text" {
		t.Fatal("预算超限走文本")
	}
	body := mustJSONString(t, content)
	if !strings.Contains(body, "预算超限：项目A") {
		t.Fatalf("budget render: %s", body)
	}
}

func TestRenderEmptyBatch(t *testing.T) {
	msgType, _ := renderFeishuBatch([]sqlc.FeishuOutbound{{Kind: "unknown_kind"}}, noopDeps)
	if msgType != "" {
		t.Fatal("无内容必须返回空 msgType（发送侧 suppress 留痕）")
	}
}

func TestRenderMergedLong(t *testing.T) {
	long := strings.Repeat("长", 300)
	_, content := renderFeishuBatch([]sqlc.FeishuOutbound{
		row(domain.NotifyRejected, strings.Repeat("题", 100), 7, long),
	}, noopDeps)
	body := mustJSONString(t, content)
	if len([]rune(body)) > 700 {
		t.Fatalf("渲染未截断: %d runes", len([]rune(body)))
	}
}

func TestFeishuKindEnabled(t *testing.T) {
	if !feishuKindEnabled([]string{domain.NotifyReview}, domain.NotifyReview) {
		t.Fatal("精确 kind 开启")
	}
	if !feishuKindEnabled([]string{domain.NotifyKindAll}, domain.NotifyBlocked) {
		t.Fatal("'*' 通配")
	}
	if feishuKindEnabled([]string{domain.NotifyReview}, domain.NotifyMerged) {
		t.Fatal("未开启的 kind 不得命中")
	}
	if feishuKindEnabled(nil, domain.NotifyReview) {
		t.Fatal("无偏好行 = 默认关（新渠道显式 opt-in）")
	}
}

func TestFeishuSendBackoffBounded(t *testing.T) {
	// attempts 是认领时已 +1 的消费数：首轮退避 = base，此后每轮翻倍。
	if got := feishuSendBackoff(1); got != feishuSendBackoffBase {
		t.Fatalf("attempt1 = %v", got)
	}
	if got := feishuSendBackoff(2); got != 2*feishuSendBackoffBase {
		t.Fatalf("attempt2 = %v", got)
	}
	if got := feishuSendBackoff(3); got != 4*feishuSendBackoffBase {
		t.Fatalf("attempt3 = %v", got)
	}
	if got := feishuSendBackoff(99); got > feishuSendBackoffCap {
		t.Fatalf("backoff must cap at %v, got %v", feishuSendBackoffCap, got)
	}
}

func TestHumanizeBlockReasonUnknownPassthrough(t *testing.T) {
	if got := humanizeBlockReason("custom_code"); got != "custom_code" {
		t.Fatalf("未知码必须原样透出（诚实优于猜错）: %s", got)
	}
	if got := humanizeBlockReason(""); got != "原因未记录" {
		t.Fatalf("空码: %s", got)
	}
}

func TestFeishuOutboundWindowDefaults(t *testing.T) {
	if defaultFeishuCoalesceWindow <= 0 || defaultFeishuCoalesceWindow > time.Minute {
		t.Fatalf("合并窗口默认值不合理: %v", defaultFeishuCoalesceWindow)
	}
	if feishuSendMaxAttempts < 3 {
		t.Fatal("重试上限过短无法容忍瞬时故障")
	}
}

func mustJSONString(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}
