package service

// MISON-22：issue_context 的落库与写入方。
//
// 读接口给人与 Web 用；写接口两类：user 经 PATCH（乐观并发），服务端流程经这里的
// *Tx 方法在同一事务里写（评审打回、证据核验失败、inquire 抛出与答复、人工 override、
// PR 产出与合入）。两条路都遵循"业务写 + 审计同事务、无变化不写不审计"。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// IssueContextView 是一次读取的结果：存储行 + 解析后的结构化状态。
type IssueContextView struct {
	Row   sqlc.IssueContext
	State IssueContextState
}

// ContextPatchInput 是 PATCH 的入参。ExpectedRevision 必填（乐观并发不是可选项：
// 缺了就只能后写覆盖前写，正是这里要防的），State 是"给出即整节替换"的节集。
type ContextPatchInput struct {
	ExpectedRevision *int32
	Reason           string
	State            json.RawMessage
}

// GetIssueContext 读当前态。没有上下文行 = revision 0 加空态（"还没记上下文"是正常态，
// 与"issue 不存在"必须可区分）；私有项目对非成员按不存在处理（复用 MISON-14 的
// guardIssue，不另写一套 project 权限判定）。
func (s *Service) GetIssueContext(ctx context.Context, sub authz.Subject, issueID string) (IssueContextView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return IssueContextView{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "issue_context", issueID); err != nil {
		return IssueContextView{}, err
	}
	iss, err := s.q().GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: issueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return IssueContextView{}, errNotFound("issue", issueID)
		}
		return IssueContextView{}, newError(httpStatusInternal, "get_issue", err.Error())
	}
	if err := guardIssue(ctx, s.q(), wsID, sub, iss); err != nil {
		return IssueContextView{}, err
	}
	row, err := s.q().GetIssueContext(ctx, sqlc.GetIssueContextParams{WorkspaceID: wsID, IssueID: issueID})
	if errors.Is(err, pgx.ErrNoRows) {
		empty, merr := s.emptyContextRow(issueID, wsID)
		if merr != nil {
			return IssueContextView{}, merr
		}
		return empty, nil
	}
	if err != nil {
		return IssueContextView{}, newError(httpStatusInternal, "get_issue_context", err.Error())
	}
	st, err := parseContextState(row.State)
	if err != nil {
		return IssueContextView{}, err
	}
	return IssueContextView{Row: row, State: st}, nil
}

func (s *Service) emptyContextRow(issueID, wsID string) (IssueContextView, error) {
	raw, err := stateJSON(newContextState())
	if err != nil {
		return IssueContextView{}, newError(httpStatusInternal, "encode_context", err.Error())
	}
	return IssueContextView{
		Row:   sqlc.IssueContext{IssueID: issueID, WorkspaceID: wsID, State: raw, Revision: 0},
		State: newContextState(),
	}, nil
}

// PatchIssueContext 按 expected_revision 改结构化状态。冲突返回 409 revision_conflict
// 并带上当前 revision（客户端据此重读）；内容与存量等价时不涨 revision、不留痕，
// 响应里 unchanged=true 说明这件事。
func (s *Service) PatchIssueContext(ctx context.Context, sub authz.Subject, issueID string,
	in ContextPatchInput,
) (IssueContextView, bool, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return IssueContextView{}, false, err
	}
	// Gate 已按 VerbContextWrite 只放 user；这里再守一道，防装配失误时旁路进来。
	if sub.ActorType != string(domain.ActorUser) {
		return IssueContextView{}, false,
			errForbidden("actor_not_allowed", "只有 user 可以直接写 issue_context（agent 经服务端流程继承）")
	}
	if err := s.authorize(ctx, sub, authz.VerbContextWrite, "issue_context", issueID); err != nil {
		return IssueContextView{}, false, err
	}
	if in.ExpectedRevision == nil {
		return IssueContextView{}, false,
			errInvalid("expected_revision_required", "PATCH 必须带 expected_revision")
	}
	if *in.ExpectedRevision < 0 {
		return IssueContextView{}, false, errInvalid("expected_revision_invalid", "expected_revision 不能为负")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return IssueContextView{}, false, errInvalid("reason_required", "改上下文必须写 reason（进审计链）")
	}
	if overRunes(reason, ctxMaxReworkReason) {
		return IssueContextView{}, false, ctxTooLong("reason", ctxMaxReworkReason)
	}
	if len(in.State) > ctxMaxStateBytes {
		return IssueContextView{}, false, errInvalid("context_state_too_large",
			fmt.Sprintf("state 超过 %d 字节上限", ctxMaxStateBytes))
	}
	var want map[string]json.RawMessage
	if err := json.Unmarshal(in.State, &want); err != nil || want == nil {
		return IssueContextView{}, false, errInvalid("invalid_context_state", "state 必须是 JSON 对象")
	}
	if len(want) == 0 {
		return IssueContextView{}, false, errInvalid("empty_context_patch", "state 里没有任何字段")
	}
	// 先按 allowlist 校验入参（未知键、枚举、上限都在写事务之前拒掉）。
	next, touched, err := decodeContextKeys(want)
	if err != nil {
		return IssueContextView{}, false, err
	}
	if len(touched) == 0 {
		return IssueContextView{}, false, errInvalid("empty_context_patch", "state 里只给了 schema 版本")
	}

	var (
		out       IssueContextView
		unchanged bool
	)
	// 先按租户过滤确认 issue 存在，再开事务：跨空间的写不该走到"锁本空间审计链头"那一步
	// （那里的失败形态是链头外键 500，而不是 404）。事务内仍会再 guardIssue 一次。
	if _, err := s.q().GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: issueID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return IssueContextView{}, false, errNotFound("issue", issueID)
		}
		return IssueContextView{}, false, newError(httpStatusInternal, "get_issue", err.Error())
	}
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: issueID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", issueID)
			}
			return newError(httpStatusInternal, "get_issue", err.Error())
		}
		if err := guardIssue(ctx, q, wsID, sub, iss); err != nil {
			return err
		}
		cur, err := s.lockContextRow(ctx, q, wsID, issueID)
		if err != nil {
			return err
		}
		if cur.Row.Revision != *in.ExpectedRevision {
			return errConflict("revision_conflict",
				fmt.Sprintf("issue_context 已被并发修改（当前 revision %d）", cur.Row.Revision)).
				withDetails("reason_code", "revision_conflict",
					"expected_revision", *in.ExpectedRevision, "current_revision", cur.Row.Revision)
		}
		merged := mergeContextKeys(cur.State, next, touched)
		if err := validateContextState(&merged); err != nil {
			return err
		}
		// 整份状态的大小要在写之前判给用户：PATCH 只改一节，也可能把别的节顶出上限。
		// 用 marshalContext 而不是 stateJSON：后者超限返回 500，那是服务端流程配平失败的
		// 兜底，不该出现在用户输入的报错路径上。各节上限配平后这里其实到不了超限
		// （满集约 41KB，见 TestContextCapsFitStateBudget），所以这条是纵深防御：
		// 真被顶穿时也要报 400 而不是 500。
		raw, merr := marshalContext(merged)
		if merr != nil {
			return newError(httpStatusInternal, "marshal_issue_context", merr.Error())
		}
		if len(raw) > ctxMaxStateBytes {
			return errInvalid("context_state_too_large",
				fmt.Sprintf("合并后的 state 超过 %d 字节上限，请精简后重试", ctxMaxStateBytes)).
				withDetails("max_bytes", ctxMaxStateBytes, "actual_bytes", len(raw))
		}
		// 来源标签是服务端事实的一部分：成员可以自己记一条 manual 决策，但不能把自己
		// 写的文字标成 override/merge/review/evidence，让下一轮 harness 当权威事实遵守。
		if err := validatePatchProvenance(cur.State, merged); err != nil {
			return err
		}
		if sameContext(cur.State, merged) {
			unchanged = true
			out = IssueContextView{Row: cur.Row, State: cur.State}
			return nil
		}
		row, err := s.writeContextTx(ctx, tx, q, wsID, sub, issueID, cur, merged, "manual_patch", reason, nil)
		if err != nil {
			return err
		}
		st, perr := parseContextState(row.State)
		if perr != nil {
			return perr
		}
		out = IssueContextView{Row: row, State: st}
		return nil
	})
	if err != nil {
		return IssueContextView{}, false, err
	}
	return out, unchanged, nil
}

// ------------------------------------------------------------------ 内部件

// contextLoaded 是锁住当前态后的结果。
type contextLoaded struct {
	Row    sqlc.IssueContext
	State  IssueContextState
	Exists bool
}

// lockContextRow 以 FOR UPDATE 读当前态（不存在则给虚行，revision 0）。
// 同 workspace 的写入已被 wsTx 的链头锁串行化，这里拿行锁是为了让
// "读-改-CAS 写"在自己的行上成立，不依赖上游锁的宽度。
func (s *Service) lockContextRow(ctx context.Context, q *sqlc.Queries, wsID, issueID string) (contextLoaded, error) {
	row, err := q.GetIssueContextForUpdate(ctx, sqlc.GetIssueContextForUpdateParams{
		WorkspaceID: wsID, IssueID: issueID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return contextLoaded{
			Row:   sqlc.IssueContext{IssueID: issueID, WorkspaceID: wsID, Revision: 0},
			State: newContextState(),
		}, nil
	}
	if err != nil {
		return contextLoaded{}, newError(httpStatusInternal, "lock_issue_context", err.Error())
	}
	st, err := parseContextState(row.State)
	if err != nil {
		return contextLoaded{}, err
	}
	return contextLoaded{Row: row, State: st, Exists: true}, nil
}

// writeContextTx 写回当前态并在同一事务留痕：revision 单调 +1，state 全文进审计
// payload（历史轨迹因此可由事件脊柱重放，SPEC-P1-02 §5 的 version 语义落在这里）。
// 调用方负责判断"有没有变化"——这里不静默吞下失败。
func (s *Service) writeContextTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID string, cur contextLoaded, next IssueContextState, source, reason string, clamped []string,
) (sqlc.IssueContext, error) {
	raw, err := stateJSON(next)
	if err != nil {
		return sqlc.IssueContext{}, err
	}
	actorType := sub.ActorType
	if actorType == "" {
		actorType = string(domain.ActorSys)
	}
	actorID := sub.ActorID
	if actorID == "" {
		actorID = "server"
	}
	var row sqlc.IssueContext
	if !cur.Exists {
		created, cerr := q.CreateIssueContext(ctx, sqlc.CreateIssueContextParams{
			IssueID: issueID, WorkspaceID: wsID, State: raw,
			UpdatedByType: &actorType, UpdatedBy: &actorID,
		})
		if errors.Is(cerr, pgx.ErrNoRows) {
			// 同 ws 的写者在链头锁下已被串行，真走到这里说明串行前提被破坏（例如以后
			// 有人用不走 wsTx 的普通事务写上下文）。此时不能"重读后覆盖"：next 是按
			// 空态算出来的，覆盖会把并发写者的决策整段吞掉，而且 PATCH 的
			// expected_revision 已在上面比过虚拟行（0），会拿 200 冒充成功。
			// 显式冲突让调用方重读重试——丢更新比多一次重试贵得多。
			return sqlc.IssueContext{}, errConflict("revision_conflict", "issue_context 建行竞争，请重读后重试").
				withDetails("reason_code", "context_create_race", "issue_id", issueID)
		} else if cerr != nil {
			return sqlc.IssueContext{}, newError(httpStatusInternal, "create_issue_context", cerr.Error())
		} else {
			row = created
		}
	}
	if row.IssueID == "" {
		updated, uerr := q.UpdateIssueContextCAS(ctx, sqlc.UpdateIssueContextCASParams{
			WorkspaceID: wsID, IssueID: issueID, State: raw, Revision: cur.Row.Revision,
			UpdatedByType: &actorType, UpdatedBy: &actorID,
		})
		if errors.Is(uerr, pgx.ErrNoRows) {
			return sqlc.IssueContext{}, errConflict("revision_conflict", "issue_context 已被并发修改，请重试").
				withDetails("reason_code", "revision_conflict", "current_revision", cur.Row.Revision)
		}
		if uerr != nil {
			return sqlc.IssueContext{}, newError(httpStatusInternal, "update_issue_context", uerr.Error())
		}
		row = updated
	}
	changed := sectionsOf(next)
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditContextUpdate, "issue_context", issueID, "", reason,
		map[string]any{
			"issue_id":        issueID,
			"from_revision":   cur.Row.Revision,
			"revision":        row.Revision,
			"source":          source,
			"sections":        changed,
			"clamped":         clamped,
			"state":           json.RawMessage(raw),
			"updated_by":      actorID,
			"updated_by_type": actorType,
		}); err != nil {
		return sqlc.IssueContext{}, err
	}
	return row, nil
}

// applyContextEditTx 是服务端流程的统一写入口：读当前态 -> 变更 -> 收敛到上限 ->
// 等价则不写不审计（幂等重放），真变了才 revision+1 并留痕。
func (s *Service) applyContextEditTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, source, reason string, mutate func(*IssueContextState),
) error {
	if strings.TrimSpace(issueID) == "" {
		return nil
	}
	cur, err := s.lockContextRow(ctx, q, wsID, issueID)
	if err != nil {
		return err
	}
	// 深拷贝后再改：cur.State 与 next 若共用底层数组，就地改会让下面的等价判定
	// 误读成"没变化"，该写的 revision 就永远写不进去。
	next := cloneContext(cur.State)
	mutate(&next)
	clamped := clampContext(&next)
	if err := validateContextState(&next); err != nil {
		// 服务端流程写坏了自己的 schema 是代码问题，不静默回退成旧态。
		return newError(httpStatusInternal, "invalid_context_mutation", source+": "+err.Error())
	}
	if sameContext(cur.State, next) {
		return nil
	}
	if _, err := s.writeContextTx(ctx, tx, q, wsID, sub, issueID, cur, next, source, reason, clamped); err != nil {
		return err
	}
	return nil
}

// cloneContext 复制状态（含每条 rework 的 requirements 切片），保证纯变更函数
// 可以就地改而不污染读回来的原值。
func cloneContext(st IssueContextState) IssueContextState {
	out := st
	out.Decisions = append([]ContextDecision(nil), st.Decisions...)
	out.Acceptance = append([]ContextAcceptance(nil), st.Acceptance...)
	out.Artifacts = append([]ContextArtifact(nil), st.Artifacts...)
	out.RejectedOptions = append([]ContextRejectedOpt(nil), st.RejectedOptions...)
	out.OpenQuestions = append([]ContextQuestion(nil), st.OpenQuestions...)
	out.Rework = make([]ContextRework, len(st.Rework))
	for i, rw := range st.Rework {
		cp := rw
		cp.Requirements = append([]string(nil), rw.Requirements...)
		out.Rework[i] = cp
	}
	return out
}

// sectionsOf 给出各节的条目数（审计 payload 用，便于不看 state 也能判读变化规模）。
func sectionsOf(st IssueContextState) map[string]int {
	return map[string]int{
		"decisions": len(st.Decisions), "acceptance": len(st.Acceptance),
		"rework": len(st.Rework), "artifacts": len(st.Artifacts),
		"rejected_options": len(st.RejectedOptions), "open_questions": len(st.OpenQuestions),
	}
}

// ------------------------------------------------------------------ 纯变更
//
// 这些函数只动结构体，便于单测，也便于一次事务里组合多节（合入就要同时改
// artifacts 与 decisions，分两次写会把 revision 白涨一格）。
// 注意：调用前 applyContextEditTx 已深拷贝，这里可以就地改。

// ctxAddRework 追加一条返工要求；同一事实（run+来源+原因码+原因+head）已在则不动。
func ctxAddRework(st *IssueContextState, rw ContextRework) {
	for _, old := range st.Rework {
		if old.RunID == rw.RunID && old.Source == rw.Source && old.ReasonCode == rw.ReasonCode &&
			old.Reason == rw.Reason && old.HeadSHA == rw.HeadSHA && old.Attempt == rw.Attempt {
			return
		}
	}
	st.Rework = append(st.Rework, rw)
}

// ctxAddArtifact 记/更新一件产出。归并键含 run_id：PR 按 (run_id, kind=pr, number)、
// commit 按 (run_id, kind=commit, head_sha)，head_sha 随推送变化时更新同一条而不是把
// 历史堆成一串。run_id 进键是有意的——RegisterPR 已禁止同一 PR number 挂在两个 run 下
// （pr_taken），真出现跨 run 同号时宁可各留一条，也不让别人的产出被后写的覆盖掉。
func ctxAddArtifact(st *IssueContextState, ar ContextArtifact) {
	for i, old := range st.Artifacts {
		same := old.Kind == ar.Kind && old.RunID == ar.RunID &&
			((ar.Kind == "pr" && ar.Number > 0 && old.Number == ar.Number) ||
				(ar.Kind == "commit" && old.HeadSHA != "" && old.HeadSHA == ar.HeadSHA))
		if !same {
			continue
		}
		if ar.URL != "" {
			st.Artifacts[i].URL = ar.URL
		}
		if ar.HeadSHA != "" {
			st.Artifacts[i].HeadSHA = ar.HeadSHA
		}
		// merged 是吸收态：只有真的合入过才写得进。否则"override -> 批准合入 -> 再
		// 点一次 override"这种重放会把已合入的产出降回 open，让下一轮以为还要合。
		if ar.State != "" && !(old.State == "merged" && ar.State != "merged") {
			st.Artifacts[i].State = ar.State
		}
		if ar.Note != "" {
			st.Artifacts[i].Note = ar.Note
		}
		// At 是"这条产出第一次登记的时间"，重放不改：只换时间戳会让 sameContext 判成
		// 有变化，等价重放白涨一次 revision、白留一条审计（human_override 可重放）。
		return
	}
	st.Artifacts = append(st.Artifacts, ar)
}

// ctxAddQuestion 开一条待确认项；同一问题上还挂着 open 的不重复开。
func ctxAddQuestion(st *IssueContextState, qu ContextQuestion) {
	for _, old := range st.OpenQuestions {
		if old.Status == "open" && old.Question == qu.Question {
			return
		}
	}
	st.OpenQuestions = append(st.OpenQuestions, qu)
}

// ctxAnswerQuestion 答复最近一条待确认项（runID 非空时只答该 run 抛出的问题）。
// ctxAnswerQuestion 把待确认项收成已答复。只在"恰好一条候选还开着"时落答案：
// 同时挂着多条时按最新一条猜，会把对 Q1 的答复记到 Q2 头上、并把 Q1 留在未答状态，
// 下一轮 prompt 又把它当"人已答复"的权威事实注入（比漏答更糟）。留成未答是诚实的：
// 摘要仍显示待确认项，人可以用 PATCH 显式结掉，或把问题数收敛到一条。
// 没有候选（含 run 全部已答）时不动，调用方据此跳过写入与审计。
func ctxAnswerQuestion(st *IssueContextState, runID, answer, at, source string) {
	candidates := 0
	for i := range st.OpenQuestions {
		q := &st.OpenQuestions[i]
		if q.Status != "open" {
			continue
		}
		if runID != "" && q.RunID != "" && q.RunID != runID {
			continue
		}
		candidates++
	}
	if candidates != 1 {
		return
	}
	for i := len(st.OpenQuestions) - 1; i >= 0; i-- {
		q := &st.OpenQuestions[i]
		if q.Status != "open" {
			continue
		}
		if runID != "" && q.RunID != "" && q.RunID != runID {
			continue
		}
		q.Status = "answered"
		q.Answer = answer
		q.AnsweredAt = at
		q.AnswerSource = source
		return
	}
}

// ctxAddDecision 追加一条已确认决策；同文本同来源同 run 不重复记。
func ctxAddDecision(st *IssueContextState, d ContextDecision) {
	for _, old := range st.Decisions {
		if old.Text == d.Text && old.Source == d.Source && old.RunID == d.RunID {
			return
		}
	}
	st.Decisions = append(st.Decisions, d)
}

// ------------------------------------------------------------------ 写入方

// recordReworkTx 记一条返工要求（评审打回 / 证据核验失败 / 人工补充）。
func (s *Service) recordReworkTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, source, reason string, rw ContextRework,
) error {
	rw.Source = source
	rw.Reason = strings.TrimSpace(rw.Reason)
	if rw.Reason == "" {
		rw.Reason = "未给出原因"
	}
	if rw.At == "" {
		rw.At = s.now().UTC().Format(time.RFC3339)
	}
	return s.applyContextEditTx(ctx, tx, q, wsID, sub, issueID, source, reason, func(st *IssueContextState) {
		ctxAddRework(st, rw)
	})
}

// recordArtifactTx 记一件产出（PR 登记、head 推进）。
func (s *Service) recordArtifactTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, source, reason string, ar ContextArtifact,
) error {
	if ar.At == "" {
		ar.At = s.now().UTC().Format(time.RFC3339)
	}
	return s.applyContextEditTx(ctx, tx, q, wsID, sub, issueID, source, reason, func(st *IssueContextState) {
		ctxAddArtifact(st, ar)
	})
}

// recordQuestionTx 记一条待确认项（agent 的 inquire 把人拉进来时开）。
func (s *Service) recordQuestionTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, reason, question, runID string,
) error {
	question = strings.TrimSpace(question)
	if question == "" {
		return nil
	}
	return s.applyContextEditTx(ctx, tx, q, wsID, sub, issueID, "inquire", reason, func(st *IssueContextState) {
		ctxAddQuestion(st, ContextQuestion{
			ID: "q_" + ids.New(), Question: question, RunID: runID, Status: "open",
			// MISON-48：记录提问者——inquire 的问题进后续 run 的上下文段时，读者要能
			// 看出这是哪个 agent（或哪个人）抛的，而不是无出处的"服务端事实"。
			AskedByType: sub.ActorType, AskedByID: sub.ActorID,
			AskedAt: s.now().UTC().Format(time.RFC3339),
		})
	})
}

// answerOpenQuestionTx 答复最近一条待确认项。没有待确认项时不写不审计
// （绝大多数评论与上下文无关，不该为此涨 revision）。
func (s *Service) answerOpenQuestionTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, runID, answer, source string,
) error {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return nil
	}
	// 审计 reason 用摘要而不是整条评论正文：event.reason 是不设上限的 TEXT 且进链哈希，
	// 把 1MiB 的评论原样抄一遍等于给审计表开了个无界写入口。
	brief, _ := cutRunes(answer, ctxMaxReworkReason)
	return s.applyContextEditTx(ctx, tx, q, wsID, sub, issueID, "inquire_answer", brief,
		func(st *IssueContextState) {
			ctxAnswerQuestion(st, runID, answer, s.now().UTC().Format(time.RFC3339), source)
		})
}

// recordDecisionTx 记一条已确认决策。
func (s *Service) recordDecisionTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, reason string, d ContextDecision,
) error {
	d.Text = strings.TrimSpace(d.Text)
	if d.Text == "" {
		return nil
	}
	if d.At == "" {
		d.At = s.now().UTC().Format(time.RFC3339)
	}
	return s.applyContextEditTx(ctx, tx, q, wsID, sub, issueID, d.Source, reason, func(st *IssueContextState) {
		ctxAddDecision(st, d)
	})
}

// recordMergeTx 记一次合入：产出标 merged + 落一条已确认决策，只涨一格 revision。
func (s *Service) recordMergeTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, reason string, ar ContextArtifact, decision string,
) error {
	now := s.now().UTC().Format(time.RFC3339)
	ar.At = now
	return s.applyContextEditTx(ctx, tx, q, wsID, sub, issueID, "merge", reason, func(st *IssueContextState) {
		ctxAddArtifact(st, ar)
		if strings.TrimSpace(decision) != "" {
			ctxAddDecision(st, ContextDecision{
				Text: decision, Source: "merge", UserID: sub.ActorID, RunID: ar.RunID, At: now,
			})
		}
	})
}

// recordOverrideTx 是 human_override 的上下文落点（由 OverrideService 在同一事务里调）。
func (s *Service) recordOverrideTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, runID, reason, headSHA string,
) error {
	now := s.now().UTC().Format(time.RFC3339)
	return s.applyContextEditTx(ctx, tx, q, wsID, sub, issueID, "override", reason, func(st *IssueContextState) {
		ctxAddDecision(st, ContextDecision{
			Text: "人工旁路证据核验（human_override）: " + reason, Source: "override",
			UserID: sub.ActorID, RunID: runID, At: now,
		})
		if headSHA != "" {
			ctxAddArtifact(st, ContextArtifact{
				Kind: "commit", HeadSHA: headSHA, State: "open", RunID: runID,
				Note: "人工核验的 head", At: now,
			})
		}
	})
}

// issueContextForPrompt 读注入用的状态（run.prepare / run.start 组装 prompt 时调）。
// 行不存在即空态；解析或读库失败一律返回错误——静默少注入一段上下文，等于把
// "二次 run 继承前次决策"这条验收偷偷降级。
func (s *Service) issueContextForPrompt(ctx context.Context, wsID, issueID string) (IssueContextView, error) {
	row, err := s.q().GetIssueContext(ctx, sqlc.GetIssueContextParams{WorkspaceID: wsID, IssueID: issueID})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.emptyContextRow(issueID, wsID)
	}
	if err != nil {
		return IssueContextView{}, newError(httpStatusInternal, "get_issue_context", err.Error())
	}
	st, err := parseContextState(row.State)
	if err != nil {
		return IssueContextView{}, err
	}
	return IssueContextView{Row: row, State: st}, nil
}
