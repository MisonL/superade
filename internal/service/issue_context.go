package service

// MISON-22（M5-G）· P1a Must#13 回填：issue_context 的结构化状态与 run 注入摘要。
//
// 要解决的问题（SPEC-P1-01 §5「上下文：二次 run 继承前次 issue_context 决策与产物」）：
// 打回返工与 inquire 续跑时，harness 只看得到 issue 正文，看不到"上一轮为什么被打回、
// 人已确认过哪些决策、产出挂在哪个 head_sha"，于是每轮从零试探。
//
// 三条口径：
//   - 状态是结构化字段集（字段 allowlist + 版本化 schema），不是整段自由文本；
//     表里 0008 之后还钉了 jsonb_typeof(state)='object'，绕过服务层也塞不进裸文本。
//   - 一个 issue 一行当前态，revision 单调递增；乐观并发由 expected_revision 表达，
//     历史轨迹交给事件脊柱（每次实际写入同事务追加 issue_context.update），
//     因此不再建 revision 表（SPEC-P1-02 §5 的 version 语义落在这列上）。
//   - 写入方只有两类：user（PATCH）与服务端流程（评审打回、证据核验失败、inquire
//     答复、人工 override、合入）。agent token 写不进来——Gate 的
//     authz.VerbContextWrite 只放 user，服务层再守一道（与合并门同一手法）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"
)

// ContextSchemaVersion 是 state 的结构版本（写库与解析都按它校验，不兼容即显式报错）。
const ContextSchemaVersion = 1

// 上下文自身的审计 verb 与注入摘要上限。
const (
	auditContextUpdate = "issue_context.update"
	// ContextSummaryMaxRunes 是注入 harness prompt 的摘要长度上限；超限显式打
	// context_truncated 标记，绝不静默丢（SPEC-P1-01 §5 的"不得静默"口径）。
	ContextSummaryMaxRunes = 3000
	// ctxTruncMark 是摘要里固定可见的截断标记（客户端/测试都按它断言）。
	ctxTruncMark = "context_truncated"

	// ctxMaxStateBytes 是整份 state 的字节上限（64KB）。各节的条数与长度上限按
	// "最坏情况仍留有余量"配平（满配约 41KB，余量由 TestContextCapsFitStateBudget 钉住），
	// 超限对用户是 400、对服务端流程是显式 500，不靠截断把账做平。
	ctxMaxStateBytes = 64 << 10
)

// 各节的条目上限与单字段长度上限（按 rune 计，中文不按字节被腰斩）。
const (
	ctxMaxDecisions    = 6
	ctxMaxAcceptance   = 6
	ctxMaxRework       = 4
	ctxMaxArtifacts    = 5
	ctxMaxRejected     = 5
	ctxMaxQuestions    = 4
	ctxMaxRequirements = 4

	ctxMaxDecisionText   = 240
	ctxMaxAcceptanceText = 200
	ctxMaxAcceptNote     = 100
	ctxMaxReworkReason   = 500
	ctxMaxRequirement    = 120
	ctxMaxRejectedText   = 200
	ctxMaxRejectedReason = 100
	ctxMaxQuestion       = 280
	ctxMaxAnswer         = 280
	ctxMaxNote           = 100
	ctxMaxURL            = 200
	ctxMaxSHA            = 64
	ctxMaxID             = 64
	// 时间戳也是用户可写字段：at/asked_at/answered_at 不封顶的话，前面的条数与长度
	// 配平全部白做（一条 300KB 的 at 就能顶穿整份 state 预算）。
	ctxMaxAt = 64
)

// IssueContextState 是 issue_context.state 的结构化形态。字段即 allowlist：
// 解析时未知键一律拒绝，不做"宽松兼容"，否则自由文本会从这里重新溜进来。
type IssueContextState struct {
	// SchemaVersion 落在 JSON 键 "v" 上，与列无关（版本升级时按它分派解析）。
	SchemaVersion   int                  `json:"v"`
	Decisions       []ContextDecision    `json:"decisions"`
	Acceptance      []ContextAcceptance  `json:"acceptance"`
	Rework          []ContextRework      `json:"rework"`
	Artifacts       []ContextArtifact    `json:"artifacts"`
	RejectedOptions []ContextRejectedOpt `json:"rejected_options"`
	OpenQuestions   []ContextQuestion    `json:"open_questions"`
}

// ContextDecision 是人已确认的决策（含人工 override 这类旁路结论）。
type ContextDecision struct {
	Text   string `json:"text"`
	Source string `json:"source,omitempty"` // manual | override | merge
	UserID string `json:"user_id,omitempty"`
	RunID  string `json:"run_id,omitempty"`
	At     string `json:"at,omitempty"`
}

// ContextAcceptance 是验收标准的当前判定（人评审时看到的口径，供返工继承）。
type ContextAcceptance struct {
	Text    string `json:"text"`
	Verdict string `json:"verdict"` // pending | met | unmet
	Note    string `json:"note,omitempty"`
}

// ContextRework 是一次返工要求：来源可能是评审打回，也可能是证据核验失败。
type ContextRework struct {
	RunID string `json:"run_id,omitempty"`
	// Attempt 是"这条返工要求要在哪一次尝试里被修掉"，只用于摘要里的 [第N次] 标签。
	// 两个写入方算得不一样，因为它们的续跑边不一样（run.go 只在 failed|review -> queued
	// 时 attempt+1）：评审打回走 review -> queued，同事务就 +1，故记 run.Attempt+1；
	// 证据核验失败落 blocked，续跑走 blocked -> queued 不加 attempt，故记 run.Attempt——
	// 那才是下一轮实际执行的序号。权威尝试数在 run.attempt 列与事件脊柱里，这个字段只作提示。
	Attempt      int      `json:"attempt,omitempty"`
	Source       string   `json:"source"` // review | evidence | manual
	Reason       string   `json:"reason"`
	ReasonCode   string   `json:"reason_code,omitempty"`
	Requirements []string `json:"requirements,omitempty"`
	HeadSHA      string   `json:"head_sha,omitempty"`
	At           string   `json:"at,omitempty"`
}

// ContextArtifact 是已产出的交付物（PR 与其 head_sha 是返工时最需要的两条事实）。
type ContextArtifact struct {
	Kind    string `json:"kind"` // pr | commit
	URL     string `json:"url,omitempty"`
	HeadSHA string `json:"head_sha,omitempty"`
	State   string `json:"state"` // open | updated | merged
	Number  int64  `json:"number,omitempty"`
	RunID   string `json:"run_id,omitempty"`
	Note    string `json:"note,omitempty"`
	At      string `json:"at,omitempty"`
}

// ContextRejectedOpt 是被否决的方案（避免下一轮又提一遍）。
type ContextRejectedOpt struct {
	Text   string `json:"text"`
	Reason string `json:"reason,omitempty"`
	At     string `json:"at,omitempty"`
}

// ContextQuestion 是 inquire 抛出、等人类确认的项。
type ContextQuestion struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	RunID    string `json:"run_id,omitempty"`
	Status   string `json:"status"` // open | answered
	Answer   string `json:"answer,omitempty"`
	// AskedByType / AskedByID 记这条问题是谁抛的（MISON-48）：实现 agent 用 inquire
	// 抛的问题会以"服务端记录的事实条目"进评审者后续 run 的上下文段，没有出处就看不出
	// 这句话是 agent 说的还是人说的——与 MISON-46 给 run.steer、回放节点、触发评论段
	// 补归属是同一条口径。state JSON 的兼容扩展：旧行缺省为空，摘要按「来源未知」呈现，
	// 不回填不改 schema。
	AskedByType string `json:"asked_by_type,omitempty"`
	AskedByID   string `json:"asked_by_id,omitempty"`
	// AnswerSource 记这条答复是怎么来的：resume=人续跑时给的理由，comment=把人的另一条
	// 普通评论收成答复（启发式，只有一条待确认项时才会发生），manual=人自己 PATCH 的。
	// 摘要里要区分得出来——"人就这个问题答过"与"人就当时最像的那条评论被当成了答复"
	// 对下一轮的权威程度不一样。
	AnswerSource string `json:"answer_source,omitempty"`
	AskedAt      string `json:"asked_at,omitempty"`
	AnsweredAt   string `json:"answered_at,omitempty"`
}

func newContextState() IssueContextState {
	return IssueContextState{SchemaVersion: ContextSchemaVersion}
}

// ctxAllowedFields 是 state 的顶层键白名单（错误信息里也用它告诉调用方能写什么）。
var ctxAllowedFields = []string{
	"v", "decisions", "acceptance", "rework", "artifacts", "rejected_options", "open_questions",
}

var (
	// gate = ADR-019 第二路评审结论（服务端流程专用，见 acceptance.go）。
	ctxDecisionSources = map[string]bool{"manual": true, "override": true, "merge": true, "gate": true, "": true}
	ctxVerdicts        = map[string]bool{"pending": true, "met": true, "unmet": true}
	// gate = 验收门打回结论的自动返修派发（MISON-39 返修，服务端流程专用）。
	ctxReworkSources  = map[string]bool{"review": true, "evidence": true, "manual": true, "gate": true}
	ctxArtifactKinds  = map[string]bool{"pr": true, "commit": true}
	ctxArtifactStates = map[string]bool{"open": true, "updated": true, "merged": true}
	ctxQuestionStatus = map[string]bool{"open": true, "answered": true}
	ctxAnswerSources  = map[string]bool{"resume": true, "comment": true, "manual": true, "": true}
	// MISON-48：待确认项提问者归属（asked_by_type）的取值词表；空 = 旧行来源未知。
	ctxActorTypes = map[string]bool{"user": true, "agent": true, "system": true, "": true}
)

// ------------------------------------------------------------- 解析与校验

// decodeContextKeys 按 allowlist 解析 PATCH 给出的 state 键集：未知键、错类型、
// 超上限都在这一步显式拒绝（不宽松兼容，否则自由文本会从那里重新溜进来）。
// 返回的节名列表告诉调用方这次实际替换了哪些节。
func decodeContextKeys(want map[string]json.RawMessage) (IssueContextState, []string, error) {
	out := newContextState()
	var touched []string
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys) // 报错与审计都按固定顺序，不受 map 遍历随机性影响
	for _, key := range keys {
		val := want[key]
		if !slicesContains(ctxAllowedFields, key) {
			return out, nil, errInvalid("unknown_context_field",
				"state 含未登记字段: "+sanitizeCtxKey(key)).
				withDetails("allowed_fields", ctxAllowedFields)
		}
		if key == "v" {
			var v int
			if err := decodeStrictJSON(val, &v); err != nil {
				return out, nil, ctxBadField(key, "必须是整数")
			}
			if v != ContextSchemaVersion {
				return out, nil, errInvalid("unsupported_context_schema",
					fmt.Sprintf("state.v 只支持 %d，收到 %d", ContextSchemaVersion, v))
			}
			out.SchemaVersion = v
			continue
		}
		if isJSONNull(val) { // 显式 null = 清空该节
			touched = append(touched, key)
			continue
		}
		switch key {
		case "decisions":
			var v []ContextDecision
			if err := decodeStrictJSON(val, &v); err != nil {
				// 不把 Go 的解码错误原文回给客户端：里面会带上客户端自己写的键名
				// （"json: unknown field "ContextDecision.text""），顶层未知键已经统一
				// 过 sanitizeCtxKey，嵌套这一路要同一口径。
				return out, nil, ctxBadField(key, ctxDecodeHint(err))
			}
			out.Decisions = v
		case "acceptance":
			var v []ContextAcceptance
			if err := decodeStrictJSON(val, &v); err != nil {
				// 不把 Go 的解码错误原文回给客户端：里面会带上客户端自己写的键名
				// （"json: unknown field "ContextDecision.text""），顶层未知键已经统一
				// 过 sanitizeCtxKey，嵌套这一路要同一口径。
				return out, nil, ctxBadField(key, ctxDecodeHint(err))
			}
			out.Acceptance = v
		case "rework":
			var v []ContextRework
			if err := decodeStrictJSON(val, &v); err != nil {
				// 不把 Go 的解码错误原文回给客户端：里面会带上客户端自己写的键名
				// （"json: unknown field "ContextDecision.text""），顶层未知键已经统一
				// 过 sanitizeCtxKey，嵌套这一路要同一口径。
				return out, nil, ctxBadField(key, ctxDecodeHint(err))
			}
			out.Rework = v
		case "artifacts":
			var v []ContextArtifact
			if err := decodeStrictJSON(val, &v); err != nil {
				// 不把 Go 的解码错误原文回给客户端：里面会带上客户端自己写的键名
				// （"json: unknown field "ContextDecision.text""），顶层未知键已经统一
				// 过 sanitizeCtxKey，嵌套这一路要同一口径。
				return out, nil, ctxBadField(key, ctxDecodeHint(err))
			}
			out.Artifacts = v
		case "rejected_options":
			var v []ContextRejectedOpt
			if err := decodeStrictJSON(val, &v); err != nil {
				// 不把 Go 的解码错误原文回给客户端：里面会带上客户端自己写的键名
				// （"json: unknown field "ContextDecision.text""），顶层未知键已经统一
				// 过 sanitizeCtxKey，嵌套这一路要同一口径。
				return out, nil, ctxBadField(key, ctxDecodeHint(err))
			}
			out.RejectedOptions = v
		case "open_questions":
			var v []ContextQuestion
			if err := decodeStrictJSON(val, &v); err != nil {
				// 不把 Go 的解码错误原文回给客户端：里面会带上客户端自己写的键名
				// （"json: unknown field "ContextDecision.text""），顶层未知键已经统一
				// 过 sanitizeCtxKey，嵌套这一路要同一口径。
				return out, nil, ctxBadField(key, ctxDecodeHint(err))
			}
			out.OpenQuestions = v
		}
		touched = append(touched, key)
	}
	return out, touched, nil
}

// mergeContextKeys 把解析出的节盖到 base 上（PATCH 的"给出即整节替换"语义）。
func mergeContextKeys(base IssueContextState, next IssueContextState, touched []string) IssueContextState {
	out := base
	for _, key := range touched {
		switch key {
		case "decisions":
			out.Decisions = next.Decisions
		case "acceptance":
			out.Acceptance = next.Acceptance
		case "rework":
			out.Rework = next.Rework
		case "artifacts":
			out.Artifacts = next.Artifacts
		case "rejected_options":
			out.RejectedOptions = next.RejectedOptions
		case "open_questions":
			out.OpenQuestions = next.OpenQuestions
		}
	}
	return out
}

// parseContextState 读回存量状态。未知版本或未知键一律报错：存量数据被静默丢掉
// 比写失败更难查。
func parseContextState(raw []byte) (IssueContextState, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" {
		return newContextState(), nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		return IssueContextState{}, newError(http.StatusInternalServerError, "invalid_context_state",
			"issue_context.state 不是 JSON 对象，无法解析")
	}
	for key := range probe {
		if !slicesContains(ctxAllowedFields, key) {
			return IssueContextState{}, newError(http.StatusInternalServerError, "invalid_context_state",
				"issue_context.state 含未登记字段: "+sanitizeCtxKey(key))
		}
	}
	for _, key := range []string{"decisions", "acceptance", "rework", "artifacts", "rejected_options", "open_questions"} {
		if val, ok := probe[key]; ok && !isJSONNull(val) && !bytes.HasPrefix(bytes.TrimSpace(val), []byte("[")) {
			return IssueContextState{}, newError(http.StatusInternalServerError, "invalid_context_state",
				"issue_context.state 的 "+key+" 不是数组")
		}
	}
	var versioned struct {
		V *int `json:"v"`
	}
	if err := json.Unmarshal([]byte(trimmed), &versioned); err != nil {
		return IssueContextState{}, newError(http.StatusInternalServerError, "invalid_context_state",
			"issue_context.state 的 schema 版本无法解析")
	}
	if versioned.V == nil || *versioned.V != ContextSchemaVersion {
		got := -1
		if versioned.V != nil {
			got = *versioned.V
		}
		return IssueContextState{}, newError(http.StatusInternalServerError, "unsupported_context_schema",
			fmt.Sprintf("issue_context.state 版本 %d 不被当前服务支持（需要 %d）", got, ContextSchemaVersion))
	}
	var out IssueContextState
	if err := decodeStrictJSON([]byte(trimmed), &out); err != nil {
		return IssueContextState{}, newError(http.StatusInternalServerError, "invalid_context_state",
			"issue_context.state 不符合结构化 schema: "+err.Error())
	}
	if err := validateContextState(&out); err != nil {
		if se, ok := err.(*Error); ok && se.Status < 500 {
			return IssueContextState{}, newError(http.StatusInternalServerError, "invalid_context_state",
				"issue_context.state 越界: "+se.Code)
		}
		return IssueContextState{}, err
	}
	return out, nil
}

// validateContextState 校验枚举、必填与上限，并把文本收敛（trim）后就地写回。
func validateContextState(st *IssueContextState) error {
	st.SchemaVersion = ContextSchemaVersion
	var seenIDs map[string]bool
	if len(st.Decisions) > ctxMaxDecisions {
		return ctxTooMany("decisions", ctxMaxDecisions)
	}
	for i, d := range st.Decisions {
		st.Decisions[i].Text = strings.TrimSpace(d.Text)
		if st.Decisions[i].Text == "" {
			return ctxBadField("decisions", fmt.Sprintf("第 %d 项 text 不能为空", i+1))
		}
		if overRunes(st.Decisions[i].Text, ctxMaxDecisionText) {
			return ctxTooLong("decisions", ctxMaxDecisionText)
		}
		if !ctxDecisionSources[d.Source] {
			return ctxBadField("decisions", fmt.Sprintf("第 %d 项 source 只能是 manual|override|merge", i+1))
		}
		if err := ctxCheckAt("decisions", d.At); err != nil {
			return err
		}
		if err := ctxCheckIDs(d.UserID, d.RunID); err != nil {
			return err
		}
	}
	if len(st.Acceptance) > ctxMaxAcceptance {
		return ctxTooMany("acceptance", ctxMaxAcceptance)
	}
	for i, a := range st.Acceptance {
		st.Acceptance[i].Text = strings.TrimSpace(a.Text)
		if st.Acceptance[i].Text == "" {
			return ctxBadField("acceptance", fmt.Sprintf("第 %d 项 text 不能为空", i+1))
		}
		if overRunes(st.Acceptance[i].Text, ctxMaxAcceptanceText) {
			return ctxTooLong("acceptance", ctxMaxAcceptanceText)
		}
		if !ctxVerdicts[a.Verdict] {
			return ctxBadField("acceptance", fmt.Sprintf("第 %d 项 verdict 只能是 pending|met|unmet", i+1))
		}
		if overRunes(a.Note, ctxMaxAcceptNote) {
			return ctxTooLong("acceptance", ctxMaxAcceptNote)
		}
	}
	if len(st.Rework) > ctxMaxRework {
		return ctxTooMany("rework", ctxMaxRework)
	}
	for i, rw := range st.Rework {
		st.Rework[i].Reason = strings.TrimSpace(rw.Reason)
		if st.Rework[i].Reason == "" {
			return ctxBadField("rework", fmt.Sprintf("第 %d 项 reason 不能为空", i+1))
		}
		if overRunes(st.Rework[i].Reason, ctxMaxReworkReason) {
			return ctxTooLong("rework", ctxMaxReworkReason)
		}
		if !ctxReworkSources[rw.Source] {
			return ctxBadField("rework", fmt.Sprintf("第 %d 项 source 只能是 review|evidence|manual|gate", i+1))
		}
		if len(rw.Requirements) > ctxMaxRequirements {
			return ctxTooMany("rework.requirements", ctxMaxRequirements)
		}
		for j, req := range rw.Requirements {
			if overRunes(req, ctxMaxRequirement) {
				return ctxTooLong("rework.requirements", ctxMaxRequirement)
			}
			st.Rework[i].Requirements[j] = strings.TrimSpace(req)
		}
		if overRunes(rw.HeadSHA, ctxMaxSHA) {
			return ctxTooLong("rework.head_sha", ctxMaxSHA)
		}
		if err := ctxCheckAt("rework", rw.At); err != nil {
			return err
		}
		if err := ctxCheckIDs(rw.RunID, rw.ReasonCode); err != nil {
			return err
		}
	}
	if len(st.Artifacts) > ctxMaxArtifacts {
		return ctxTooMany("artifacts", ctxMaxArtifacts)
	}
	for i, ar := range st.Artifacts {
		if !ctxArtifactKinds[ar.Kind] {
			return ctxBadField("artifacts", fmt.Sprintf("第 %d 项 kind 只能是 pr|commit", i+1))
		}
		if !ctxArtifactStates[ar.State] {
			return ctxBadField("artifacts", fmt.Sprintf("第 %d 项 state 只能是 open|updated|merged", i+1))
		}
		if overRunes(ar.URL, ctxMaxURL) {
			return ctxTooLong("artifacts.url", ctxMaxURL)
		}
		if overRunes(ar.HeadSHA, ctxMaxSHA) {
			return ctxTooLong("artifacts.head_sha", ctxMaxSHA)
		}
		if overRunes(ar.Note, ctxMaxNote) {
			return ctxTooLong("artifacts.note", ctxMaxNote)
		}
		if ar.URL == "" && ar.HeadSHA == "" {
			return ctxBadField("artifacts", fmt.Sprintf("第 %d 项至少要给 url 或 head_sha", i+1))
		}
		if err := ctxCheckAt("artifacts", ar.At); err != nil {
			return err
		}
		if err := ctxCheckIDs(ar.RunID); err != nil {
			return err
		}
	}
	if len(st.RejectedOptions) > ctxMaxRejected {
		return ctxTooMany("rejected_options", ctxMaxRejected)
	}
	for i, ro := range st.RejectedOptions {
		st.RejectedOptions[i].Text = strings.TrimSpace(ro.Text)
		if st.RejectedOptions[i].Text == "" {
			return ctxBadField("rejected_options", fmt.Sprintf("第 %d 项 text 不能为空", i+1))
		}
		if overRunes(st.RejectedOptions[i].Text, ctxMaxRejectedText) {
			return ctxTooLong("rejected_options", ctxMaxRejectedText)
		}
		if overRunes(ro.Reason, ctxMaxRejectedReason) {
			return ctxTooLong("rejected_options.reason", ctxMaxRejectedReason)
		}
		if err := ctxCheckAt("rejected_options", ro.At); err != nil {
			return err
		}
	}
	if len(st.OpenQuestions) > ctxMaxQuestions {
		return ctxTooMany("open_questions", ctxMaxQuestions)
	}
	for i, q := range st.OpenQuestions {
		st.OpenQuestions[i].Question = strings.TrimSpace(q.Question)
		if st.OpenQuestions[i].Question == "" {
			return ctxBadField("open_questions", fmt.Sprintf("第 %d 项 question 不能为空", i+1))
		}
		if overRunes(st.OpenQuestions[i].Question, ctxMaxQuestion) {
			return ctxTooLong("open_questions", ctxMaxQuestion)
		}
		if overRunes(q.Answer, ctxMaxAnswer) {
			return ctxTooLong("open_questions.answer", ctxMaxAnswer)
		}
		if !ctxAnswerSources[q.AnswerSource] {
			return ctxBadField("open_questions", fmt.Sprintf("第 %d 项 answer_source 只能是 resume|comment|manual", i+1))
		}
		if err := ctxCheckAt("open_questions.asked_at", q.AskedAt); err != nil {
			return err
		}
		if err := ctxCheckAt("open_questions.answered_at", q.AnsweredAt); err != nil {
			return err
		}
		if !ctxQuestionStatus[q.Status] {
			return ctxBadField("open_questions", fmt.Sprintf("第 %d 项 status 只能是 open|answered", i+1))
		}
		if q.Status == "answered" && strings.TrimSpace(q.Answer) == "" {
			return ctxBadField("open_questions", fmt.Sprintf("第 %d 项 status=answered 时要给 answer", i+1))
		}
		st.OpenQuestions[i].ID = strings.TrimSpace(q.ID)
		if st.OpenQuestions[i].ID == "" {
			return ctxBadField("open_questions", fmt.Sprintf("第 %d 项 id 不能为空", i+1))
		}
		if overRunes(st.OpenQuestions[i].ID, ctxMaxID) {
			return ctxTooLong("open_questions.id", ctxMaxID)
		}
		// id 是客户端对账"这条已答复"的句柄（服务端自己生成时带 ids.New()，天然唯一）。
		// 重复 id 让 PATCH 的"答哪一条"无从判断，也让同一条被答复两次，故显式拒绝。
		// 比对用去空格后的值：否则 "q1" 与 "q1 " 会被当成两个句柄，而它们落库后指向同一条。
		if seenIDs == nil {
			seenIDs = make(map[string]bool, len(st.OpenQuestions))
		}
		if seenIDs[st.OpenQuestions[i].ID] {
			return ctxBadField("open_questions", fmt.Sprintf("第 %d 项 id %q 与前面重复", i+1, st.OpenQuestions[i].ID))
		}
		seenIDs[st.OpenQuestions[i].ID] = true
		if err := ctxCheckIDs(q.RunID); err != nil {
			return err
		}
		// MISON-48：asked_by_* 按归属口径校验——type 限 actor 词表（空=旧行"来源未知"），
		// id 与其余 id 字段同长限，摘要行拼出的来源标签不会借 PATCH 变成无界自由文本。
		if !ctxActorTypes[q.AskedByType] {
			return ctxBadField("open_questions", fmt.Sprintf("第 %d 项 asked_by_type 只能是 user|agent|system", i+1))
		}
		if err := ctxCheckIDs(q.AskedByID); err != nil {
			return err
		}
	}
	return nil
}

// ctxCheckAt 给时间戳封顶。这些字段服务端写的是 RFC3339（不超过 30 字符），但 PATCH
// 允许客户端自填，不封长度就等于给整份 state 留了一个不计数的注入口。
func ctxCheckAt(field, v string) error {
	if overRunes(v, ctxMaxAt) {
		return ctxTooLong(field+".at", ctxMaxAt)
	}
	return nil
}

func ctxCheckIDs(vals ...string) error {
	for _, v := range vals {
		if overRunes(v, ctxMaxID) {
			return ctxTooLong("id", ctxMaxID)
		}
	}
	return nil
}

// ctxDecodeHint 把 encoding/json 的报错归成有限几种说法，不带原始键名与结构体路径。
func ctxDecodeHint(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "cannot unmarshal"):
		return "字段类型不对（数组/对象/标量对不上）"
	case strings.Contains(msg, "unknown field"):
		return "含未定义的字段"
	default:
		return "不是合法的 JSON 结构"
	}
}

func ctxBadField(field, why string) *Error {
	return errInvalid("invalid_context_field", field+": "+why)
}

func ctxTooLong(field string, max int) *Error {
	return errInvalid("context_value_too_long",
		fmt.Sprintf("%s 单条文本超过 %d 字符上限", field, max)).
		withDetails("field", field, "max_runes", max)
}

func ctxTooMany(field string, max int) *Error {
	return errInvalid("context_too_many_items",
		fmt.Sprintf("%s 条目数超过 %d 上限", field, max)).
		withDetails("field", field, "max_items", max)
}

func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// sanitizeCtxKey 把未知键收敛成可安全回显的形状：只留 [a-z0-9_]，最长 40 字符。
// 错误信封不回显用户原文（httpx 的同一口径），未知键可能是任意内容。
func sanitizeCtxKey(k string) string {
	var b strings.Builder
	for _, r := range k {
		if b.Len() >= 40 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "(未命名)"
	}
	return b.String()
}

func overRunes(s string, max int) bool { return utf8.RuneCountInString(s) > max }

func cutRunes(s string, max int) (string, bool) {
	if utf8.RuneCountInString(s) <= max {
		return s, false
	}
	r := []rune(s)
	return string(r[:max]), true
}

func slicesContains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------------ 收敛

// clampContext 把服务端流程带进来的超长文本与超额条目收进上限，返回被裁过的路径。
// 人提交的 PATCH 走 validateContextState 直接 400（不吃用户的字），这里只处理
// "机器生成的文本本身没上限"的情况（评审原因、评论正文），并且把裁剪结果写进
// 审计 payload——裁了要看得见，不静默。
func clampContext(st *IssueContextState) []string {
	var clamped []string
	cut := func(path string, max int, v *string) {
		if next, trimmed := cutRunes(strings.TrimSpace(*v), max); trimmed {
			*v = next
			clamped = append(clamped, path)
		} else {
			*v = next
		}
	}
	for i := range st.Decisions {
		cut(fmt.Sprintf("decisions[%d].text", i), ctxMaxDecisionText, &st.Decisions[i].Text)
		cut(fmt.Sprintf("decisions[%d].user_id", i), ctxMaxID, &st.Decisions[i].UserID)
		cut(fmt.Sprintf("decisions[%d].run_id", i), ctxMaxID, &st.Decisions[i].RunID)
	}
	if len(st.Decisions) > ctxMaxDecisions {
		st.Decisions = st.Decisions[len(st.Decisions)-ctxMaxDecisions:]
		clamped = append(clamped, "decisions[]")
	}
	for i := range st.Acceptance {
		cut(fmt.Sprintf("acceptance[%d].text", i), ctxMaxAcceptanceText, &st.Acceptance[i].Text)
		cut(fmt.Sprintf("acceptance[%d].note", i), ctxMaxAcceptNote, &st.Acceptance[i].Note)
	}
	if len(st.Acceptance) > ctxMaxAcceptance {
		st.Acceptance = st.Acceptance[len(st.Acceptance)-ctxMaxAcceptance:]
		clamped = append(clamped, "acceptance[]")
	}
	for i := range st.Rework {
		cut(fmt.Sprintf("rework[%d].reason", i), ctxMaxReworkReason, &st.Rework[i].Reason)
		cut(fmt.Sprintf("rework[%d].head_sha", i), ctxMaxSHA, &st.Rework[i].HeadSHA)
		cut(fmt.Sprintf("rework[%d].run_id", i), ctxMaxID, &st.Rework[i].RunID)
		for j := range st.Rework[i].Requirements {
			cut(fmt.Sprintf("rework[%d].requirements[%d]", i, j), ctxMaxRequirement, &st.Rework[i].Requirements[j])
		}
		if len(st.Rework[i].Requirements) > ctxMaxRequirements {
			st.Rework[i].Requirements = st.Rework[i].Requirements[len(st.Rework[i].Requirements)-ctxMaxRequirements:]
			clamped = append(clamped, fmt.Sprintf("rework[%d].requirements[]", i))
		}
	}
	if len(st.Rework) > ctxMaxRework {
		st.Rework = st.Rework[len(st.Rework)-ctxMaxRework:]
		clamped = append(clamped, "rework[]")
	}
	for i := range st.Artifacts {
		cut(fmt.Sprintf("artifacts[%d].url", i), ctxMaxURL, &st.Artifacts[i].URL)
		cut(fmt.Sprintf("artifacts[%d].head_sha", i), ctxMaxSHA, &st.Artifacts[i].HeadSHA)
		cut(fmt.Sprintf("artifacts[%d].note", i), ctxMaxNote, &st.Artifacts[i].Note)
		cut(fmt.Sprintf("artifacts[%d].run_id", i), ctxMaxID, &st.Artifacts[i].RunID)
	}
	if len(st.Artifacts) > ctxMaxArtifacts {
		st.Artifacts = st.Artifacts[len(st.Artifacts)-ctxMaxArtifacts:]
		clamped = append(clamped, "artifacts[]")
	}
	for i := range st.RejectedOptions {
		cut(fmt.Sprintf("rejected_options[%d].text", i), ctxMaxRejectedText, &st.RejectedOptions[i].Text)
		cut(fmt.Sprintf("rejected_options[%d].reason", i), ctxMaxRejectedReason, &st.RejectedOptions[i].Reason)
	}
	if len(st.RejectedOptions) > ctxMaxRejected {
		st.RejectedOptions = st.RejectedOptions[len(st.RejectedOptions)-ctxMaxRejected:]
		clamped = append(clamped, "rejected_options[]")
	}
	for i := range st.OpenQuestions {
		cut(fmt.Sprintf("open_questions[%d].question", i), ctxMaxQuestion, &st.OpenQuestions[i].Question)
		cut(fmt.Sprintf("open_questions[%d].answer", i), ctxMaxAnswer, &st.OpenQuestions[i].Answer)
		cut(fmt.Sprintf("open_questions[%d].run_id", i), ctxMaxID, &st.OpenQuestions[i].RunID)
	}
	if len(st.OpenQuestions) > ctxMaxQuestions {
		st.OpenQuestions = st.OpenQuestions[len(st.OpenQuestions)-ctxMaxQuestions:]
		clamped = append(clamped, "open_questions[]")
	}
	return clamped
}

// ------------------------------------------------------------------ 摘要

// ctxBlock 是摘要里的一个分节。
type ctxBlock struct {
	title string
	lines []string
}

// Summary 把结构化状态渲染成注入 harness prompt 的摘要文本。
//
// 分节按"对下一轮行为的影响"从高到低排：返工要求 > 待确认项 > 已确认决策 >
// 已产出 > 验收判定 > 被否决方案；同一节内最新在前。超出 limit 时从尾部（最低
// 优先级）开始省略，并显式追加 context_truncated 标记行——绝不静默丢内容。
// limit 含标记行本身；最高优先级节即便超预算也至少交出一条内容（分节标题可让位），
// 因为返工原因没了就等于没继承。
func (st IssueContextState) Summary(limit int) (string, bool) {
	if limit <= 0 {
		limit = ContextSummaryMaxRunes
	}
	blocks := st.summaryBlocks()
	// 标记行自己也在摘要里，先按最坏措辞与最坏位数给它留位：否则声明的上限会被标记顶穿，
	// 注入方拿到的 prompt 比预算更长（预留多算几位十进制，代价是几个字符）。
	reserve := utf8.RuneCountInString(fmt.Sprintf(ctxTruncBothFmt, ctxTruncMark, limit, 1<<31)) + 1
	budget := limit - reserve
	if budget < 1 {
		budget = 1
	}
	var kept []string
	omitted := 0
	partial := false
	used := 0
	for i, b := range blocks {
		if len(b.lines) == 0 {
			continue
		}
		chunk := append([]string{b.title}, b.lines...)
		cost := 0
		for _, l := range chunk {
			cost += utf8.RuneCountInString(l) + 1
		}
		if used+cost > budget {
			if len(kept) == 0 {
				// 预算连最高优先级节都装不下：逐行铺，标题给内容让路。
				// 早先按整节字符串腰斩，limit 略小时只剩标题加 "[re" 这类残文，
				// 等于把返工原因挤掉了——内容与装饰并存时先保内容。
				entries := b.lines
				avail := budget
				if utf8.RuneCountInString(b.title)+1+utf8.RuneCountInString(entries[0])+1 <= budget {
					kept = append(kept, b.title)
					avail -= utf8.RuneCountInString(b.title) + 1
				}
				fitted := 0
				for _, l := range entries {
					lc := utf8.RuneCountInString(l) + 1
					if lc <= avail {
						kept = append(kept, l)
						avail -= lc
						fitted++
						continue
					}
					// 一条完整的都放不下：截第一条的开头交出去（残文比空白有用），
					// 这条记为"部分留下"、不计入省略，但必须算截断——否则内容被腰斩
					// 而 truncated=false，就是静默丢。
					if fitted == 0 && avail > 0 {
						if head, cut := cutRunes(l, avail); cut && strings.TrimSpace(head) != "" {
							kept = append(kept, head)
							fitted++
							partial = true
						}
					}
					break
				}
				omitted += len(entries) - fitted
				for _, rest := range blocks[i+1:] {
					omitted += len(rest.lines)
				}
				break
			}
			for _, rest := range blocks[i:] {
				omitted += len(rest.lines)
			}
			break
		}
		kept = append(kept, chunk...)
		used += cost
	}
	if len(kept) == 0 {
		if omitted > 0 || partial {
			// 有内容但预算太小：不能返回空串——那与"这个 issue 没有上下文"在 prompt 里
			// 长得一模一样，正是 Must#13 禁止的静默丢。退化成只带标记的最小输出。
			stub := strings.TrimSpace(st.ctxTruncMarker(limit, omitted, partial))
			if len([]rune(stub)) > limit {
				stub, _ = cutRunes(stub, limit)
			}
			return stub, true
		}
		return "", false
	}
	out := strings.Join(kept, "\n")
	truncated := omitted > 0 || partial
	if truncated {
		out += st.ctxTruncMarker(limit, omitted, partial)
	}
	return out, truncated
}

// ctxTruncMarkerFmt 里被省掉的条目可能落在最高优先级节内（该节自身超限时按条截断），
// 所以不写"低优先级"，只报条数——报不准的限定词比没有限定词更误导。
const (
	ctxTruncMarkerFmt  = "\n- %s: 摘要超过 %d 字符上限，省略了 %d 条条目"
	ctxTruncPartialFmt = "\n- %s: 摘要超过 %d 字符上限，内容被截断"
	ctxTruncBothFmt    = "\n- %s: 摘要超过 %d 字符上限，省略了 %d 条条目且末条被截断"
)

// ctxTruncMarker 按"省了整条 / 只腰斩了内容 / 两者都有"给出准确措辞。
func (st IssueContextState) ctxTruncMarker(limit, omitted int, partial bool) string {
	switch {
	case omitted > 0 && partial:
		return fmt.Sprintf(ctxTruncBothFmt, ctxTruncMark, limit, omitted)
	case omitted > 0:
		return fmt.Sprintf(ctxTruncMarkerFmt, ctxTruncMark, limit, omitted)
	default:
		return fmt.Sprintf(ctxTruncPartialFmt, ctxTruncMark, limit)
	}
}

func (st IssueContextState) summaryBlocks() []ctxBlock {
	return []ctxBlock{
		{title: "- 被打回/返工要求（最新在前）:", lines: ctxReworkLines(st.Rework)},
		{title: "- 待确认项:", lines: ctxQuestionLines(st.OpenQuestions)},
		{title: "- 已确认决策:", lines: ctxDecisionLines(st.Decisions)},
		{title: "- 已产出:", lines: ctxArtifactLines(st.Artifacts)},
		{title: "- 验收标准判定:", lines: ctxAcceptanceLines(st.Acceptance)},
		{title: "- 被否决方案:", lines: ctxRejectedLines(st.RejectedOptions)},
	}
}

func ctxReworkLines(items []ContextRework) []string {
	out := make([]string, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		r := items[i]
		tag := fmt.Sprintf("[%s", r.Source)
		if r.Attempt > 0 {
			tag += fmt.Sprintf(" · 第%d次", r.Attempt)
		}
		if r.RunID != "" {
			tag += " · run " + r.RunID
		}
		if r.ReasonCode != "" {
			tag += " · " + r.ReasonCode
		}
		if r.HeadSHA != "" {
			tag += " · head " + r.HeadSHA
		}
		tag += "]"
		line := fmt.Sprintf("  1. %s %s", tag, r.Reason)
		for _, req := range r.Requirements {
			line += "；要求: " + req
		}
		out = append(out, line)
	}
	return out
}

func ctxQuestionLines(items []ContextQuestion) []string {
	out := make([]string, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		q := items[i]
		// MISON-48：待确认项带提问者归属（`类型:id`），agent 提的问与人工提的问
		// 在上下文摘要里必须可区分；旧 state 行没有 asker 字段，按「来源未知」呈现。
		who := ctxQuestionAsker(q)
		line := fmt.Sprintf("  1. [%s] %s · %s", q.Status, who, q.Question)
		if q.Answer != "" {
			tag := "人已答复"
			if q.AnswerSource == "comment" {
				tag = "人已答复（按评论收录，未必逐条对过问题）"
			}
			line += " -> " + tag + ": " + q.Answer
		}
		out = append(out, line)
	}
	return out
}

// ctxQuestionAsker 给出待确认项的来源标签（MISON-48 归属口径的单一渲染点）。
func ctxQuestionAsker(q ContextQuestion) string {
	if q.AskedByType == "" && q.AskedByID == "" {
		return "来源未知"
	}
	return q.AskedByType + ":" + q.AskedByID
}

func ctxDecisionLines(items []ContextDecision) []string {
	out := make([]string, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		d := items[i]
		line := fmt.Sprintf("  1. %s", d.Text)
		if d.Source != "" && d.Source != "manual" {
			line += " (来源 " + d.Source + ")"
		}
		out = append(out, line)
	}
	return out
}

func ctxArtifactLines(items []ContextArtifact) []string {
	out := make([]string, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		a := items[i]
		line := fmt.Sprintf("  1. [%s %s] head_sha=%s", a.Kind, a.State, a.HeadSHA)
		if a.Number > 0 {
			line += fmt.Sprintf(" #%d", a.Number)
		}
		if a.URL != "" {
			line += " " + a.URL
		}
		out = append(out, line)
	}
	return out
}

func ctxAcceptanceLines(items []ContextAcceptance) []string {
	out := make([]string, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		a := items[i]
		line := fmt.Sprintf("  1. [%s] %s", a.Verdict, a.Text)
		if a.Note != "" {
			line += " -- " + a.Note
		}
		out = append(out, line)
	}
	return out
}

func ctxRejectedLines(items []ContextRejectedOpt) []string {
	out := make([]string, 0, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		r := items[i]
		line := fmt.Sprintf("  1. %s", r.Text)
		if r.Reason != "" {
			line += " (否决原因: " + r.Reason + ")"
		}
		out = append(out, line)
	}
	return out
}

// canonicalContext 把"没有条目"统一成 nil。encoding/json 里 nil 切片出 null、空切片出
// []，同一份内容会因为来源不同（PATCH 传了 [] / 上一轮存了 [] / 刚 append 完又清空）
// 序列化成不同字节，等价重放就会被判成有变化——白涨 revision、白留审计、还顺手让别的
// 客户端 expected_revision 失效。序列化前统一一次，比较与落库用同一口径。
func canonicalContext(st *IssueContextState) {
	if len(st.Decisions) == 0 {
		st.Decisions = nil
	}
	if len(st.Acceptance) == 0 {
		st.Acceptance = nil
	}
	if len(st.Rework) == 0 {
		st.Rework = nil
	}
	if len(st.Artifacts) == 0 {
		st.Artifacts = nil
	}
	if len(st.RejectedOptions) == 0 {
		st.RejectedOptions = nil
	}
	if len(st.OpenQuestions) == 0 {
		st.OpenQuestions = nil
	}
	// 嵌套的 requirements 也要归一，但 st 是调用方传进来的值拷贝、底层数组是共享的：
	// 直接 st.Rework[i].Requirements = nil 会写穿调用方的切片（sameContext 之后还要把
	// 这份 state 当结果返回）。先按值复制一层 Rework 再改。
	if len(st.Rework) > 0 {
		rw := make([]ContextRework, len(st.Rework))
		copy(rw, st.Rework)
		for i := range rw {
			if len(rw[i].Requirements) == 0 {
				rw[i].Requirements = nil
			}
		}
		st.Rework = rw
	}
}

// marshalContext 只做归一与序列化，不判上限——给调用方留一个"先看多大"的入口。
func marshalContext(st IssueContextState) ([]byte, error) {
	st.SchemaVersion = ContextSchemaVersion
	canonicalContext(&st)
	return json.Marshal(st)
}

// stateJSON 序列化状态（键序由 encoding/json 按结构体字段顺序给出，稳定可断言）。
func stateJSON(st IssueContextState) ([]byte, error) {
	raw, err := marshalContext(st)
	if err != nil {
		return nil, err
	}
	if len(raw) > ctxMaxStateBytes {
		// 服务端流程走到这里说明各节上限配平了：宁可 500 响出来，也不截断状态。
		return nil, newError(http.StatusInternalServerError, "context_state_too_large",
			fmt.Sprintf("结构化状态超过 %d 字节上限", ctxMaxStateBytes)).
			withDetails("max_bytes", ctxMaxStateBytes, "actual_bytes", len(raw))
	}
	return raw, nil
}

// sameContext 比较两份状态是否等价（空切片与 nil 同义，避免"没改也涨 revision"）。
func sameContext(a, b IssueContextState) bool {
	ja, err1 := stateJSON(a)
	jb, err2 := stateJSON(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return bytes.Equal(ja, jb)
}

// ctxServerOnlySources 是只有服务端流程能打的来源标签：decision 的 override/merge/gate 表示
// "这是人工旁路/合入/第二路评审记下的事实"，rework 的 review/evidence 表示"这是评审打回或证据
// 核验失败产生的返工"。成员当然可以自己写一条决策，但把自己的文字标成服务端来源，就会在
// 摘要里被渲染成 [override]/[review] 这类服务端标签，下一轮 harness 按权威事实遵守。
var ctxServerOnlySources = map[string]bool{
	"override": true, "merge": true, "review": true, "evidence": true, "gate": true,
}

// validatePatchProvenance 只在 user PATCH 路径上跑：新出现的"服务端来源"条目一律拒绝，
// 但允许原样保留（echo）存量里已有的那几条——GET 回来再 PATCH 回去是正常用法，
// 不能因为条目带 review 就把整个请求打回去。
func validatePatchProvenance(cur, next IssueContextState) error {
	for _, d := range next.Decisions {
		if !ctxServerOnlySources[d.Source] {
			continue
		}
		found := false
		for _, old := range cur.Decisions {
			if old.Source == d.Source && old.Text == d.Text {
				found = true
				break
			}
		}
		if !found {
			return errInvalid("server_controlled_source",
				fmt.Sprintf("decisions 里 source=%s 只能由服务端流程写入，请改用 manual", d.Source))
		}
	}
	for _, rw := range next.Rework {
		if !ctxServerOnlySources[rw.Source] {
			continue
		}
		found := false
		for _, old := range cur.Rework {
			if old.Source == rw.Source && old.Reason == rw.Reason && old.RunID == rw.RunID {
				found = true
				break
			}
		}
		if !found {
			return errInvalid("server_controlled_source",
				fmt.Sprintf("rework 里 source=%s 只能由服务端流程写入，请改用 manual", rw.Source))
		}
	}
	return nil
}
