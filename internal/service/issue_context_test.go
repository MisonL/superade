package service

// MISON-22：issue_context 结构化状态的纯逻辑单测（不依赖 PG）。
// 覆盖 allowlist 解析、枚举与上限、摘要注入优先级与 context_truncated 标记、以及
// 纯变更函数的幂等与归并口径。真实事务与 prompt 注入见 issue_context_pg_test.go。

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestContextPatchAllowlistAndBounds(t *testing.T) {
	valid := `{"v":1,"decisions":[{"text":"导出走异步任务","source":"manual"}],
		"acceptance":[{"text":"金额对平","verdict":"met","note":"按分位"}],
		"rework":[{"source":"review","reason":"口径不对","requirements":["补用例"],"head_sha":"sha-1"}],
		"artifacts":[{"kind":"pr","state":"open","number":7,"head_sha":"sha-1","url":"https://example.com/pr/7"}],
		"rejected_options":[{"text":"同步导出","reason":"太慢"}],
		"open_questions":[{"id":"q1","question":"按元还是分？","status":"open"}]}`
	var want map[string]json.RawMessage
	if err := json.Unmarshal([]byte(valid), &want); err != nil {
		t.Fatal(err)
	}
	st, touched, err := decodeContextKeys(want)
	if err != nil {
		t.Fatalf("valid patch: %v", err)
	}
	if len(touched) != 6 {
		t.Fatalf("touched = %v, want 6", touched)
	}
	if err := validateContextState(&st); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if _, _, err := decodeContextKeys(map[string]json.RawMessage{
		"notes": json.RawMessage(`"整段自由文本"`),
	}); err == nil {
		t.Fatal("未知字段必须拒绝")
	}
	for _, tc := range []struct {
		name, body, code string
	}{
		{"错版本", `{"v":99,"decisions":[]}`, "unsupported_context_schema"},
		{"坏枚举", `{"acceptance":[{"text":"x","verdict":"kinda"}]}`, "invalid_context_field"},
		{"缺返工原因", `{"rework":[{"source":"review"}]}`, "invalid_context_field"},
		{"缺问题 id", `{"open_questions":[{"question":"?","status":"open"}]}`, "invalid_context_field"},
		{"已答无答复", `{"open_questions":[{"id":"q1","question":"?","status":"answered"}]}`, "invalid_context_field"},
		{"超长", `{"decisions":[{"text":"` + strings.Repeat("长", ctxMaxDecisionText+1) + `"}]}`, "context_value_too_long"},
	} {
		var w map[string]json.RawMessage
		if err := json.Unmarshal([]byte(tc.body), &w); err != nil {
			t.Fatal(err)
		}
		got, _, err := decodeContextKeys(w)
		if err == nil {
			err = validateContextState(&got)
		}
		se := mustSvcErr(t, err)
		if se.Code != tc.code {
			t.Fatalf("%s: got %s, want %s", tc.name, se.Code, tc.code)
		}
	}
}

func TestContextSummaryPriorityAndTruncation(t *testing.T) {
	st := newContextState()
	st.Rework = []ContextRework{{Source: "review", Reason: "金额对平口径错了", HeadSHA: "sha-abc",
		Requirements: []string{"补跨店汇总用例"}}}
	st.OpenQuestions = []ContextQuestion{{ID: "q1", Question: "按元还是分？", Status: "answered", Answer: "按分位"}}
	st.Decisions = []ContextDecision{{Text: "导出走异步任务", Source: "manual"}}
	st.Artifacts = []ContextArtifact{{Kind: "pr", State: "open", Number: 7, HeadSHA: "sha-abc", URL: "https://example.com/pr/7"}}
	st.Acceptance = []ContextAcceptance{{Text: "金额对平", Verdict: "met"}}
	st.RejectedOptions = []ContextRejectedOpt{{Text: "同步导出", Reason: "太慢"}}

	full, truncated := st.Summary(ContextSummaryMaxRunes)
	if truncated {
		t.Fatal("正常大小不该标截断")
	}
	// 顺序按对下一轮的影响排：返工 > 待确认 > 决策 > 产出 > 验收 > 被否决。
	order := []string{"被打回/返工要求", "待确认项", "已确认决策", "已产出", "验收标准判定", "被否决方案"}
	pos := -1
	for _, key := range order {
		next := strings.Index(full, key)
		if next <= pos {
			t.Fatalf("摘要优先级顺序不对（缺或倒置 %q）:\n%s", key, full)
		}
		pos = next
	}
	for _, want := range []string{"金额对平口径错了", "sha-abc", "补跨店汇总用例", "按分位", "导出走异步任务"} {
		if !strings.Contains(full, want) {
			t.Fatalf("摘要缺 %q:\n%s", want, full)
		}
	}

	// 超限时显式标 context_truncated，且最高优先级的返工要求仍然在。
	tight, truncated := st.Summary(180)
	if !truncated || !strings.Contains(tight, ctxTruncMark) {
		t.Fatalf("超限必须显式标 %s:\n%s", ctxTruncMark, tight)
	}
	if !strings.Contains(tight, "金额对平口径错了") || !strings.Contains(tight, "sha-abc") {
		t.Fatalf("返工要求不应被截掉:\n%s", tight)
	}
	// 所有摘要结果都不得超上限太多（标记行本身有固定长度）。
	if n := len([]rune(tight)); n > 180+len([]rune(ctxTruncMark))+40 {
		t.Fatalf("摘要长度失控: %d", n)
	}
}

func TestContextPureMutatorsIdempotent(t *testing.T) {
	st := newContextState()
	ar := ContextArtifact{Kind: "pr", Number: 7, State: "open", HeadSHA: "sha-1", URL: "u1", RunID: "run-1"}
	ctxAddArtifact(&st, ar)
	st.Artifacts[0].HeadSHA = "sha-2"
	st.Artifacts[0].State = "updated"
	ctxAddArtifact(&st, ContextArtifact{Kind: "pr", Number: 7, State: "updated", HeadSHA: "sha-2", RunID: "run-1"})
	if len(st.Artifacts) != 1 || st.Artifacts[0].HeadSHA != "sha-2" {
		t.Fatalf("PR head 推进应归并到同一条: %+v", st.Artifacts)
	}

	rw := ContextRework{Source: "review", Reason: "口径错", HeadSHA: "sha-1"}
	ctxAddRework(&st, rw)
	ctxAddRework(&st, rw)
	if len(st.Rework) != 1 {
		t.Fatalf("重复返工应幂等: %+v", st.Rework)
	}
	ctxAddQuestion(&st, ContextQuestion{ID: "q1", Question: "按元还是分？", Status: "open"})
	ctxAddQuestion(&st, ContextQuestion{ID: "q2", Question: "按元还是分？", Status: "open"})
	if len(st.OpenQuestions) != 1 {
		t.Fatalf("重复问题应幂等: %+v", st.OpenQuestions)
	}
	ctxAnswerQuestion(&st, "", "按分位", "2026-12-24T00:00:00Z")
	if st.OpenQuestions[0].Status != "answered" || st.OpenQuestions[0].Answer != "按分位" {
		t.Fatalf("答复没落: %+v", st.OpenQuestions)
	}
	ctxAddDecision(&st, ContextDecision{Text: "已确认", Source: "manual"})
	ctxAddDecision(&st, ContextDecision{Text: "已确认", Source: "manual"})
	if len(st.Decisions) != 1 {
		t.Fatalf("重复决策应幂等: %+v", st.Decisions)
	}
}

func TestContextClampReportsTruncation(t *testing.T) {
	st := newContextState()
	st.Decisions = []ContextDecision{{Text: strings.Repeat("长", ctxMaxDecisionText+50)}}
	st.Rework = []ContextRework{{Source: "review", Reason: strings.Repeat("因", ctxMaxReworkReason+50)}}
	clamped := clampContext(&st)
	if len(clamped) != 2 {
		t.Fatalf("clamped = %v, want 2 处", clamped)
	}
	if err := validateContextState(&st); err != nil {
		t.Fatalf("收敛后必须合法: %v", err)
	}
}

// TestContextCapsFitStateBudget 钉住配平关系：各节按条数与长度上限填满后，
// 整份 state 仍必须在 ctxMaxStateBytes 之内。改了任一上限都要重新过这条，
// 否则合法的 PATCH 会撞上 400/500。
func TestContextCapsFitStateBudget(t *testing.T) {
	long := func(n int) string { return strings.Repeat("内", n) }
	st := newContextState()
	for i := 0; i < ctxMaxDecisions; i++ {
		st.Decisions = append(st.Decisions, ContextDecision{
			Text: long(ctxMaxDecisionText), Source: "override", UserID: "u", RunID: "r", At: "2026-12-24T00:00:00Z"})
	}
	for i := 0; i < ctxMaxAcceptance; i++ {
		st.Acceptance = append(st.Acceptance, ContextAcceptance{
			Text: long(ctxMaxAcceptanceText), Verdict: "met", Note: long(ctxMaxAcceptNote)})
	}
	for i := 0; i < ctxMaxRework; i++ {
		reqs := make([]string, 0, ctxMaxRequirements)
		for j := 0; j < ctxMaxRequirements; j++ {
			reqs = append(reqs, long(ctxMaxRequirement))
		}
		st.Rework = append(st.Rework, ContextRework{
			Source: "review", Reason: long(ctxMaxReworkReason), Requirements: reqs,
			HeadSHA: long(ctxMaxSHA), RunID: "r", ReasonCode: "ci_red"})
	}
	for i := 0; i < ctxMaxArtifacts; i++ {
		st.Artifacts = append(st.Artifacts, ContextArtifact{
			Kind: "pr", State: "open", URL: long(ctxMaxURL), HeadSHA: long(ctxMaxSHA),
			Note: long(ctxMaxNote), RunID: "r", Number: int64(i)})
	}
	for i := 0; i < ctxMaxRejected; i++ {
		st.RejectedOptions = append(st.RejectedOptions, ContextRejectedOpt{
			Text: long(ctxMaxRejectedText), Reason: long(ctxMaxRejectedReason)})
	}
	for i := 0; i < ctxMaxQuestions; i++ {
		st.OpenQuestions = append(st.OpenQuestions, ContextQuestion{
			ID: "q", Question: long(ctxMaxQuestion), Status: "answered", Answer: long(ctxMaxAnswer), RunID: "r"})
	}
	if err := validateContextState(&st); err != nil {
		t.Fatalf("填满上限的 state 应合法: %v", err)
	}
	raw, err := stateJSON(st)
	if err != nil {
		t.Fatalf("填满上限的 state 超了字节预算（改上限后要重新配平）: %v", err)
	}
	t.Logf("满配 state = %d bytes（预算 %d）", len(raw), ctxMaxStateBytes)
	if len(raw) > ctxMaxStateBytes*3/4 {
		t.Fatalf("满配 state %d 字节离预算 %d 太近（需留至少 1/4 余量给后续字段）", len(raw), ctxMaxStateBytes)
	}
}
