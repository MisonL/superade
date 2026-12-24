package service

// MISON-22：issue_context 结构化状态的纯逻辑单测（不依赖 PG）。
// 覆盖 allowlist 解析、枚举与上限、摘要注入优先级与 context_truncated 标记、以及
// 纯变更函数的幂等与归并口径。真实事务与 prompt 注入见 issue_context_pg_test.go。

import (
	"encoding/json"
	"fmt"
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
	// 标记行也算在预算内：摘要整体不得超上限（预留最坏位数的标记长度后仍应成立）。
	if n := len([]rune(tight)); n > 180 {
		t.Fatalf("摘要长度超上限: %d > 180\n%s", n, tight)
	}
	if !strings.Contains(tight, "省略了") {
		t.Fatalf("标记里要给出被省略条数:\n%s", tight)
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
	ctxAnswerQuestion(&st, "", "按分位", "2026-12-24T00:00:00Z", "comment")
	if st.OpenQuestions[0].Status != "answered" || st.OpenQuestions[0].Answer != "按分位" {
		t.Fatalf("答复没落: %+v", st.OpenQuestions)
	}
	if st.OpenQuestions[0].AnswerSource != "comment" {
		t.Fatalf("答复来源没记下: %+v", st.OpenQuestions[0])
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
			ID: fmt.Sprintf("q%d", i), Question: long(ctxMaxQuestion),
			Status: "answered", Answer: long(ctxMaxAnswer), RunID: "r"})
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

// TestContextCanonicalizesEmptySections 钉住评审修的那条：nil 切片与空切片必须
// 序列化成同一份字节，否则 {"decisions": []} 这类等价重放会白涨 revision、白留审计，
// 还会让别人的 expected_revision 无故失效。
func TestContextCanonicalizesEmptySections(t *testing.T) {
	var nilS, emptyS IssueContextState
	if err := json.Unmarshal([]byte(`{"v":1,"decisions":[]}`), &emptyS); err != nil {
		t.Fatal(err)
	}
	if emptyS.Decisions == nil || len(emptyS.Decisions) != 0 {
		t.Fatal("前置事实不成立：encoding/json 把 [] 解成非 nil 空切片，正因如此才要显式归一")
	}
	jNil, err := stateJSON(nilS)
	if err != nil {
		t.Fatal(err)
	}
	jEmpty, err := stateJSON(emptyS)
	if err != nil {
		t.Fatal(err)
	}
	if string(jNil) != string(jEmpty) {
		t.Fatalf("空节未归一: nil=%s empty=%s", jNil, jEmpty)
	}
	if !sameContext(nilS, emptyS) {
		t.Fatal("sameContext 必须把 [] 与 nil 视作等价")
	}
	// requirements 同理：返工条目带的空数组不该造成差异。
	a := IssueContextState{Rework: []ContextRework{{Source: "review", Reason: "r"}}}
	b := IssueContextState{Rework: []ContextRework{{Source: "review", Reason: "r", Requirements: []string{}}}}
	if !sameContext(a, b) {
		t.Fatal("空 requirements 不该算变化")
	}
}

// TestContextArtifactReplayKeepsFirstTimestamp 钉住 human_override 重放的幂等：
// 同一件产出再记一次（只有时间戳不同）不得改动 state，否则等价重放会涨 revision。
func TestContextArtifactReplayKeepsFirstTimestamp(t *testing.T) {
	var st IssueContextState
	base := ContextArtifact{Kind: "commit", HeadSHA: "sha-1", State: "updated", RunID: "run-1", At: "2026-12-24T00:00:00Z"}
	ctxAddArtifact(&st, base)
	if err := validateContextState(&st); err != nil {
		t.Fatalf("夹具必须过生产校验（枚举/上限）: %v", err)
	}
	before, err := stateJSON(st)
	if err != nil {
		t.Fatal(err)
	}
	ctxAddArtifact(&st, ContextArtifact{Kind: "commit", HeadSHA: "sha-1", State: "updated", RunID: "run-1", At: "2026-12-25T09:00:00Z"})
	after, err := stateJSON(st)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("重放不该改变状态: before=%s after=%s", before, after)
	}
	if len(st.Artifacts) != 1 || st.Artifacts[0].At != "2026-12-24T00:00:00Z" {
		t.Fatalf("At 应保持首次登记时间: %+v", st.Artifacts)
	}
	// 实质变化（head_sha/state）仍要落进去。
	ctxAddArtifact(&st, ContextArtifact{Kind: "commit", HeadSHA: "sha-1", State: "merged", RunID: "run-1", At: "2026-12-25T10:00:00Z"})
	if len(st.Artifacts) != 1 || st.Artifacts[0].State != "merged" {
		t.Fatalf("state 变化必须归并更新同一条: %+v", st.Artifacts)
	}
	if st.Artifacts[0].At != "2026-12-24T00:00:00Z" {
		t.Fatalf("归并更新不该改写首次时间: %+v", st.Artifacts[0])
	}
}

// TestContextAnswerRequiresSoleOpenQuestion 钉住"别猜答复对象"：同时挂着两条待确认项时，
// 一条评论不该被当成其中某条的权威答复（会把答复记到错的那条上，再注入成"人已答复"）。
func TestContextAnswerRequiresSoleOpenQuestion(t *testing.T) {
	st := newContextState()
	ctxAddQuestion(&st, ContextQuestion{ID: "q1", Question: "按元还是分？", RunID: "run-1", Status: "open"})
	ctxAddQuestion(&st, ContextQuestion{ID: "q2", Question: "要不要跨年？", RunID: "run-1", Status: "open"})
	ctxAnswerQuestion(&st, "run-1", "按分位", "2026-12-24T00:00:00Z", "comment")
	for _, q := range st.OpenQuestions {
		if q.Status != "open" {
			t.Fatalf("两条待确认时不许猜答复对象: %+v", st.OpenQuestions)
		}
	}
	// 收敛到一条后才落答案。
	st.OpenQuestions[1].Status = "answered"
	st.OpenQuestions[1].Answer = "不要"
	ctxAnswerQuestion(&st, "run-1", "按分位", "2026-12-24T00:01:00Z", "comment")
	if st.OpenQuestions[0].Status != "answered" || st.OpenQuestions[0].Answer != "按分位" {
		t.Fatalf("只剩一条时应落答案: %+v", st.OpenQuestions)
	}
	// 全已答时不动（调用方据此跳过写入与审计）。
	before := st
	ctxAnswerQuestion(&st, "run-1", "再说一遍", "2026-12-24T00:02:00Z", "comment")
	if !sameContext(before, st) {
		t.Fatal("没有待确认项时不该改动状态")
	}
}

// TestContextQuestionIDUnique 钉住 id 唯一：id 是客户端对账"这条已答复"的句柄，
// 重复会让"答哪一条"无从判断。
func TestContextQuestionIDUnique(t *testing.T) {
	st := newContextState()
	st.OpenQuestions = []ContextQuestion{
		{ID: "q1", Question: "A?", Status: "open"},
		{ID: "q1", Question: "B?", Status: "open"},
	}
	if err := validateContextState(&st); err == nil {
		t.Fatal("重复 id 必须显式拒绝")
	} else if !strings.Contains(err.Error(), "重复") {
		t.Fatalf("报错口径不对: %v", err)
	}
	st.OpenQuestions[1].ID = "q2"
	if err := validateContextState(&st); err != nil {
		t.Fatalf("唯一 id 应合法: %v", err)
	}
}

// TestContextSummaryRespectsLimit 钉住摘要（含截断标记行）整体不超上限，
// 且被截掉的条目数按实际条数报，不是固定 1 条。
func TestContextSummaryRespectsLimit(t *testing.T) {
	var st IssueContextState
	for i := 0; i < ctxMaxDecisions; i++ {
		ctxAddDecision(&st, ContextDecision{
			Text:   fmt.Sprintf("决策 %d：%s", i, strings.Repeat("内", ctxMaxDecisionText-12)),
			Source: "manual", At: "2026-12-24T00:00:00Z"})
	}
	ctxAddRework(&st, ContextRework{Source: "review", Reason: "口径不对", RunID: "run-1"})
	for _, limit := range []int{80, 160, 400, 900} {
		out, truncated := st.Summary(limit)
		if n := len([]rune(out)); n > limit {
			t.Fatalf("limit=%d 摘要超上限: %d\n%s", limit, n, out)
		}
		if !truncated {
			t.Fatalf("limit=%d 必然截断", limit)
		}
		if !strings.Contains(out, ctxTruncMark) {
			t.Fatalf("截断必须留显式标记:\n%s", out)
		}
		// 预算再小也要交出内容，不能只剩一行标题（标题是装饰，让位给条目）。
		lines := strings.Split(out, "\n")
		if len(lines) < 2 || strings.TrimSpace(lines[1]) == "" {
			t.Fatalf("limit=%d 时第一条返工要求没有任何内容留下:\n%s", limit, out)
		}
		// 装得下首条时（160 起），返工原因必须完整可见。
		if limit >= 160 && !strings.Contains(out, "口径不对") {
			t.Fatalf("limit=%d 返工原因不许被挤掉:\n%s", limit, out)
		}
	}
	// 单节自身超限时，报的省略条数要接近真实（早先固定写 1 条）。
	out, _ := st.Summary(160)
	if !strings.Contains(out, fmt.Sprintf("省略了 %d 条", ctxMaxDecisions)) &&
		!strings.Contains(out, fmt.Sprintf("省略了 %d 条", ctxMaxDecisions-1)) {
		t.Fatalf("省略条数不对（应接近 %d）:\n%s", ctxMaxDecisions, out)
	}
}

// TestContextCanonicalizeDoesNotMutateCaller 钉住归一化的纯度：stateJSON 收的是值拷贝，
// 但底层数组与调用方共享，归一嵌套 requirements 时若就地写，会把调用方还在用的 state
// 改掉（PATCH 无变化分支正是把这份 state 原样返回给客户端的）。
func TestContextCanonicalizeDoesNotMutateCaller(t *testing.T) {
	empty := []string{}
	st := IssueContextState{Rework: []ContextRework{{Source: "review", Reason: "r", Requirements: empty}}}
	if _, err := stateJSON(st); err != nil {
		t.Fatal(err)
	}
	if st.Rework[0].Requirements == nil {
		t.Fatal("stateJSON 不该写穿调用方的 state")
	}
	if len(st.Rework[0].Requirements) != 0 {
		t.Fatalf("原值不该被改: %+v", st.Rework[0].Requirements)
	}
	// 归一化本身要生效：空 requirements 与不带 requirements 序列化一致。
	other := IssueContextState{Rework: []ContextRework{{Source: "review", Reason: "r"}}}
	if !sameContext(st, other) {
		t.Fatal("空 requirements 与缺省必须等价")
	}
}

// TestContextSummaryTinyLimitStillAnnounces 钉住"绝不静默丢"：预算小到连一条内容都放不下时，
// 返回的不能是空串——那与"这个 issue 没有上下文"在 prompt 里长得一样。
func TestContextSummaryTinyLimitStillAnnounces(t *testing.T) {
	var st IssueContextState
	ctxAddRework(&st, ContextRework{Source: "review", Reason: "口径不对，金额没对平", RunID: "run-1"})
	for _, limit := range []int{1, 3, 8, 20, 40} {
		out, truncated := st.Summary(limit)
		if out == "" {
			t.Fatalf("limit=%d 时不该返回空摘要（与无上下文不可分）", limit)
		}
		if !truncated {
			t.Fatalf("limit=%d 必须报截断:\n%s", limit, out)
		}
		if n := len([]rune(out)); n > limit {
			t.Fatalf("limit=%d 超上限: %d", limit, n)
		}
		// 注入侧靠 digest != "" 与 truncated 决定"带上下文段 + 打标记 + 通知 daemon"，
		// 所以这两个成立就够；标记文本本身长 17 字符以上，limit=1 时不可能塞得下。
	}
	// 预算够放标记时，退化输出必须带 context_truncated 字样。
	out, truncated := st.Summary(60)
	if !truncated || !strings.Contains(out, ctxTruncMark) {
		t.Fatalf("limit=60 应带标记:\n%s", out)
	}
	// 真空状态仍然返回空且不算截断（注入方据此不写上下文段）。
	if out, truncated := (IssueContextState{}).Summary(20); out != "" || truncated {
		t.Fatalf("无上下文应返回空: %q truncated=%v", out, truncated)
	}
}

// TestContextMergedArtifactIsAbsorbing 钉住 merged 是吸收态：重放旁路写入不该把已合入的
// 产出降回 open（那会让下一轮以为还要再合一次）。
func TestContextMergedArtifactIsAbsorbing(t *testing.T) {
	var st IssueContextState
	ctxAddArtifact(&st, ContextArtifact{Kind: "commit", HeadSHA: "sha-1", State: "merged", RunID: "run-1", At: "2026-12-24T00:00:00Z"})
	before, err := stateJSON(st)
	if err != nil {
		t.Fatal(err)
	}
	ctxAddArtifact(&st, ContextArtifact{Kind: "commit", HeadSHA: "sha-1", State: "open", RunID: "run-1", At: "2026-12-25T00:00:00Z"})
	after, err := stateJSON(st)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) || st.Artifacts[0].State != "merged" {
		t.Fatalf("merged 不该被降级: %+v", st.Artifacts)
	}
	// 真变成 merged 仍要写进去。
	ctxAddArtifact(&st, ContextArtifact{Kind: "pr", Number: 3, HeadSHA: "sha-1", State: "open", RunID: "run-1"})
	ctxAddArtifact(&st, ContextArtifact{Kind: "pr", Number: 3, HeadSHA: "sha-1", State: "merged", RunID: "run-1"})
	if st.Artifacts[1].State != "merged" {
		t.Fatalf("open -> merged 必须生效: %+v", st.Artifacts[1])
	}
}

// TestContextQuestionIDTrimmedCollision 钉住 "q1" 与 "q1 " 是同一个句柄。
func TestContextQuestionIDTrimmedCollision(t *testing.T) {
	st := newContextState()
	st.OpenQuestions = []ContextQuestion{
		{ID: "q1", Question: "A?", Status: "open"},
		{ID: " q1 ", Question: "B?", Status: "open"},
	}
	if err := validateContextState(&st); err == nil {
		t.Fatal("去空格后同名的 id 必须判重复")
	} else if !strings.Contains(err.Error(), "重复") {
		t.Fatalf("报错口径不对: %v", err)
	}
	// 顺带钉住 id 会被就地 trim（与其他文本字段同一口径）。
	st2 := newContextState()
	// answer_source 也在必定枚举之内（摘要靠它区分"人答的"与"按评论收录的"）。
	stBad := newContextState()
	stBad.OpenQuestions = []ContextQuestion{{ID: "q1", Question: "A?", Status: "answered",
		Answer: "B", AnswerSource: "whichever"}}
	if err := validateContextState(&stBad); err == nil {
		t.Fatal("坏 answer_source 必须 400")
	} else if !strings.Contains(err.Error(), "answer_source") {
		t.Fatalf("报错口径不对: %v", err)
	}
	st2.OpenQuestions = []ContextQuestion{{ID: " q9 ", Question: "A?", Status: "open"}}
	if err := validateContextState(&st2); err != nil {
		t.Fatalf("合法输入不该报错: %v", err)
	}
	if st2.OpenQuestions[0].ID != "q9" {
		t.Fatalf("id 未归一: %q", st2.OpenQuestions[0].ID)
	}
}
