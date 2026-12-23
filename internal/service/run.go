package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// EvidenceInput 是 run.done 携带的证据（SPEC-P1-03 §4）。
// ClaimedVerifiedBy 只是调用方自称，服务端不据此放行。
type EvidenceInput struct {
	HeadSHA           string `json:"head_sha"`
	TestCmd           string `json:"test_cmd"`
	TestExit          int    `json:"test_exit"`
	HasTest           bool   `json:"has_test"`
	LogHash           string `json:"log_hash"`
	CIRef             string `json:"ci_ref"`
	ClaimedVerifiedBy string `json:"claimed_verified_by"`
	Summary           string `json:"summary"`
}

func (e EvidenceInput) complete() bool {
	return strings.TrimSpace(e.HeadSHA) != "" &&
		strings.TrimSpace(e.TestCmd) != "" &&
		strings.TrimSpace(e.LogHash) != "" &&
		e.HasTest
}

// Verdict 是服务端对证据的核验结论。
type Verdict struct {
	Accepted   bool
	VerifiedBy string // ci | daemon | human_override
	ReasonCode string
	Detail     string
}

// EvidenceVerifier 是证据可信源抽象。真实 CI 回读（取 VCS 上该 SHA 的流水线结论）
// 属 MISON-11；本 issue 只提供接口 + 默认实现，且默认实现绝不放行自证证据。
type EvidenceVerifier interface {
	Verify(ctx context.Context, q *sqlc.Queries, run sqlc.Run, sub authz.Subject, ev EvidenceInput) (Verdict, error)
}

// DefaultVerifier 按 SPEC-P1-03 §4 与 SPEC-P1-04 一.7 判定：
//   - 证据字段不全 → incomplete_evidence
//   - ci_mode=none → daemon 隔离执行且测试通过即放行，来源记 daemon（降级但不永久阻塞）
//   - ci_mode=ci → 必须来自可信 CI 源；未接 VCS 时显式拒绝，不拿调用方自称当结论
//   - human_override → 仅 workspace admin / project owner，且必须走事件脊柱审计
type DefaultVerifier struct{}

func (DefaultVerifier) Verify(_ context.Context, _ *sqlc.Queries, run sqlc.Run, sub authz.Subject, ev EvidenceInput) (Verdict, error) {
	if !ev.complete() {
		return Verdict{ReasonCode: "incomplete_evidence",
			Detail: "run.done 需要 head_sha / test_cmd / log_hash 与测试执行标记"}, nil
	}
	if strings.TrimSpace(ev.ClaimedVerifiedBy) == domain.VerifiedByHuman {
		if sub.ActorType != string(domain.ActorUser) || !(sub.IsAdmin || sub.IsOwner) {
			return Verdict{ReasonCode: "override_not_allowed",
				Detail: "human_override 仅 workspace admin 或 project owner 可用"}, nil
		}
		return Verdict{Accepted: true, VerifiedBy: domain.VerifiedByHuman,
			Detail: "人工兜底放行（已写审计）"}, nil
	}
	if run.CiMode == "none" {
		if ev.TestExit != 0 {
			return Verdict{ReasonCode: "isolated_test_failed", Detail: "隔离执行的声明测试未通过"}, nil
		}
		return Verdict{Accepted: true, VerifiedBy: domain.VerifiedByDaemon,
			Detail: "无流水线仓库：隔离执行通过，仍需人工 review 才能合并"}, nil
	}
	if strings.TrimSpace(ev.ClaimedVerifiedBy) == domain.VerifiedByDaemon {
		return Verdict{ReasonCode: "daemon_self_attested",
			Detail: "ci_mode=ci 时 daemon 自报结论不作为放行依据"}, nil
	}
	return Verdict{ReasonCode: "ci_source_unavailable",
		Detail: "缺少可信 CI 结论（VCS 回读在 MISON-11 接入），证据未核验"}, nil
}

// EnqueueInput 是 run 入队入参。
type EnqueueInput struct {
	IssueID          string
	AgentID          string
	IdempotencyKey   string
	TriggerCommentID string
	RuntimeID        string
	CIMode           string
	Reason           string
	// AllowCoalesce 为真时，同 agent+issue 已有未终态 run 不报错，
	// 而是把新 run 直接落到 coalesced（SPEC-P1-03 §3 的 Queued→Coalesced 去重边）。
	AllowCoalesce bool
}

// EnqueueResult 区分"真的排上了新队"与"命中幂等键的重放"。
type EnqueueResult struct {
	Run      sqlc.Run
	Replayed bool
}

// EnqueueRun 把 run 排进队列。幂等：同 idempotency_key 重复入队返回既有 run。
func (s *Service) EnqueueRun(ctx context.Context, sub authz.Subject, in EnqueueInput) (EnqueueResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return EnqueueResult{}, err
	}
	if err := s.authorize(ctx, sub, "create", "run", ""); err != nil {
		return EnqueueResult{}, err
	}
	var out EnqueueResult
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, reused, err := s.enqueueRunTx(ctx, tx, q, wsID, sub, in)
		if err != nil {
			return err
		}
		out = EnqueueResult{Run: run, Replayed: reused}
		return nil
	})
	return out, err
}

// enqueueRunTx 是入队的同一份实现，供评论触发路径在同一事务里复用，
// 保证 comment + trigger_outcome + run + 审计要么全成要么全滚。
func (s *Service) enqueueRunTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject, in EnqueueInput,
) (sqlc.Run, bool, error) {
	if strings.TrimSpace(in.IssueID) == "" || strings.TrimSpace(in.AgentID) == "" {
		return sqlc.Run{}, false, errInvalid("issue_and_agent_required", "issue_id 与 agent_id 必填")
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		// 缺省键取触发源（SPEC-P1-03 §7 idempotency_key=sha256(trigger_source)）；
		// 没有触发源时用 ids 的单调唯一值，绝不拿墙上时钟当唯一性来源。
		if in.TriggerCommentID != "" {
			key = triggerKey(in.TriggerCommentID, in.AgentID)
		} else {
			key = "manual:" + ids.New()
		}
	}
	if existing, err := q.GetRunByIdempotencyKey(ctx, sqlc.GetRunByIdempotencyKeyParams{
		WorkspaceID: wsID, IdempotencyKey: key,
	}); err == nil {
		return existing, true, nil // 幂等重放：不产生新的业务写与审计
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return sqlc.Run{}, false, newError(httpStatusInternal, "get_run_by_key", err.Error())
	}

	iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: in.IssueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Run{}, false, errNotFound("issue", in.IssueID)
		}
		return sqlc.Run{}, false, newError(httpStatusInternal, "get_issue", err.Error())
	}
	ag, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: in.AgentID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Run{}, false, errNotFound("agent", in.AgentID)
		}
		return sqlc.Run{}, false, newError(httpStatusInternal, "get_agent", err.Error())
	}
	if in.TriggerCommentID != "" {
		cm, err := q.GetComment(ctx, sqlc.GetCommentParams{WorkspaceID: wsID, ID: in.TriggerCommentID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return sqlc.Run{}, false, errNotFound("comment", in.TriggerCommentID)
			}
			return sqlc.Run{}, false, newError(httpStatusInternal, "get_comment", err.Error())
		}
		if cm.IssueID != in.IssueID {
			return sqlc.Run{}, false, errInvalid("comment_issue_mismatch", "trigger_comment_id 不属于该 issue")
		}
	}
	ciMode := strings.TrimSpace(in.CIMode)
	if ciMode == "" {
		ciMode = iss.CiMode
	}
	if ciMode != "ci" && ciMode != "none" {
		return sqlc.Run{}, false, errInvalid("invalid_ci_mode", "ci_mode 只能是 ci|none")
	}

	// 不变量：同 agent 同 issue 串行。
	n, err := q.CountActiveRunsByAgentIssue(ctx, sqlc.CountActiveRunsByAgentIssueParams{
		WorkspaceID: wsID, AgentID: ag.ID, IssueID: iss.ID,
	})
	if err != nil {
		return sqlc.Run{}, false, newError(httpStatusInternal, "count_active_runs", err.Error())
	}
	state := domain.RunQueued
	var deferReason *string
	if n > 0 {
		if !in.AllowCoalesce {
			return sqlc.Run{}, false, errConflict("agent_issue_busy", "同一 agent 在同一 issue 上已有未终态 run").
				withDetails("issue_id", iss.ID, "agent_id", ag.ID)
		}
		state = domain.RunCoalesced
		deferReason = strPtr("duplicate_active_run")
	}

	run, err := q.CreateRun(ctx, sqlc.CreateRunParams{
		ID: ids.New(), WorkspaceID: wsID, IssueID: iss.ID, AgentID: ag.ID,
		State: state, Attempt: 0, MaxAttempts: 3, CiMode: ciMode, IdempotencyKey: key,
		RuntimeID:        optStr(in.RuntimeID),
		TriggerCommentID: optStr(in.TriggerCommentID),
		DeferReason:      deferReason,
	})
	if err != nil {
		if isUniqueViolation(err) {
			if existing, gerr := q.GetRunByIdempotencyKey(ctx, sqlc.GetRunByIdempotencyKeyParams{
				WorkspaceID: wsID, IdempotencyKey: key,
			}); gerr == nil {
				return existing, true, nil
			}
			return sqlc.Run{}, false, errConflict("idempotency_key_taken", "idempotency_key 已被占用")
		}
		if isCheckViolation(err) {
			return sqlc.Run{}, false, errInvalid("invalid_run_field", "run 字段取值不在枚举内")
		}
		return sqlc.Run{}, false, newError(httpStatusInternal, "create_run", err.Error())
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub,
		"run.enqueue", "run", run.ID, run.ID, in.Reason,
		map[string]any{
			"issue_id": run.IssueID, "agent_id": run.AgentID,
			"state": run.State, "ci_mode": run.CiMode, "idempotency_key": run.IdempotencyKey,
		}); err != nil {
		return sqlc.Run{}, false, err
	}
	return run, false, nil
}

// TransitionInput 是状态迁移的附加条件。
type TransitionInput struct {
	To       string
	Reason   string
	Evidence *EvidenceInput
	// LeaseEpoch 是 daemon 侧持有的租约代次；占用态的 agent 写必须带。
	LeaseEpoch *int64
	RuntimeID  string
	Retryable  bool
	// CollabDriven 由评论触发路径内部使用（见上），HTTP 请求体里没有这个字段。
	CollabDriven bool
}

// TransitionRun 强制服务端状态机：不在 SPEC-P1-03 §3 边集上的迁移一律 409。
// 进 review 必须过证据核验；从 review 出去只能由 user 触发。
func (s *Service) TransitionRun(ctx context.Context, sub authz.Subject, runID string, in TransitionInput) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	if err := s.authorize(ctx, sub, "update", "run", runID); err != nil {
		return sqlc.Run{}, err
	}
	var (
		out      sqlc.Run
		rejected *Error
	)
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		res, err := s.transitionRunTx(ctx, tx, q, wsID, sub, runID, in)
		if err != nil {
			return err
		}
		out, rejected = res.run, res.rejected
		return nil // 被拒的迁移也要提交：blocked 副作用按 SPEC §3 落库
	})
	if err != nil {
		return sqlc.Run{}, err
	}
	if rejected != nil {
		return out, rejected
	}
	return out, nil
}

// transitionRunTx 是状态机落库的唯一入口（HTTP transition、评论触发、租约回收都走这里）。
// transitionOutcome 是迁移的结果：run 是落库后的行，rejected 非空表示
// "证据门未过"这类被拒的迁移 —— 它仍要提交（run 已按 SPEC 落到 blocked），
// 同时把 409 返回给调用方。两者互斥：真错误一律走 error 并回滚。
type transitionOutcome struct {
	run      sqlc.Run
	rejected *Error
}

func (o transitionOutcome) err() error {
	if o.rejected == nil {
		return nil
	}
	return o.rejected
}

func (s *Service) transitionRunTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject, runID string, in TransitionInput,
) (transitionOutcome, error) {
	run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: runID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return transitionOutcome{}, errNotFound("run", runID)
		}
		return transitionOutcome{}, newError(httpStatusInternal, "get_run", err.Error())
	}
	return s.applyRunTransition(ctx, tx, q, wsID, sub, run, in)
}

func (s *Service) applyRunTransition(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	run sqlc.Run, in TransitionInput,
) (transitionOutcome, error) {
	from := run.State
	to := strings.TrimSpace(in.To)
	if !domain.IsState(to) {
		return transitionOutcome{}, errInvalid("unknown_state", "未知 run 状态: "+to)
	}

	// 1) 先判边：越级迁移（含"从 queued 直接想进 review"）报 illegal_transition，
	// 这样"跳步被拒"与"漏传证据"两类问题在错误码上可区分。
	// 这里把 HasEvidence 置真，只为跳过边判定，证据本身在第 4 步核验。
	guard := domain.Guard(domain.GuardInput{
		From: from, To: to,
		ActorType:   domain.ActorType(sub.ActorType),
		Attempt:     int(run.Attempt),
		MaxAttempts: int(run.MaxAttempts),
		Retryable:   in.Retryable,
		HasEvidence: true,
	})
	if guard != nil {
		code, msg := "illegal_transition", guard.Error()
		var ge *domain.GuardErr
		if errors.As(guard, &ge) {
			code, msg = ge.Code, ge.Msg
		}
		if code == "actor_not_allowed" {
			return transitionOutcome{}, errForbidden(code, msg)
		}
		return transitionOutcome{}, illegalTransition(from, to, code, msg)
	}

	// 2) 占用态的 daemon 进度写必须过租约 fencing。
	// CollabDriven 表示这是协作事件（如 inquire 让 run 进 blocked）而非 daemon 上报进度：
	// 它不主张"我还在跑"，因此不要求 epoch，但只允许该 run 自己的 agent 或人类发起。
	if domain.NeedsLease(from) && sub.ActorType == string(domain.ActorAgent) && !in.CollabDriven {
		if err := s.fence(ctx, tx, run, in.LeaseEpoch); err != nil {
			return transitionOutcome{}, err
		}
	}

	params := sqlc.TransitionRunStateParams{WorkspaceID: wsID, ID: run.ID, State: from, State_2: to}

	// 3) 进 review 前必须过证据核验；漏传或未通过可信核验都按 SPEC 落 blocked
	if domain.NeedsEvidence(to) {
		if in.Evidence == nil {
			blocked, err := s.markBlocked(ctx, tx, q, wsID, sub, run, "missing_evidence")
			if err != nil {
				return transitionOutcome{}, err
			}
			return transitionOutcome{
				run: blocked,
				rejected: errConflict("missing_evidence", "run.done 必须携带证据才能进评审").
					withDetails("reason_code", "missing_evidence", "state", blocked.State, "from", from),
			}, nil
		}
		verdict, verr := s.verify.Verify(ctx, q, run, sub, *in.Evidence)
		if verr != nil {
			return transitionOutcome{}, newError(httpStatusInternal, "evidence_verify", verr.Error())
		}
		if !verdict.Accepted {
			blocked, err := s.markBlocked(ctx, tx, q, wsID, sub, run, verdict.ReasonCode)
			if err != nil {
				return transitionOutcome{}, err
			}
			return transitionOutcome{
				run: blocked,
				rejected: errConflict("evidence_unverified", "证据未通过核验: "+verdict.Detail).
					withDetails("reason_code", verdict.ReasonCode, "state", blocked.State, "from", from),
			}, nil
		}
		ev, err := marshalJSON(map[string]any{
			"head_sha":          in.Evidence.HeadSHA,
			"test_cmd":          in.Evidence.TestCmd,
			"test_exit":         in.Evidence.TestExit,
			"log_hash":          in.Evidence.LogHash,
			"ci_ref":            in.Evidence.CIRef,
			"summary":           in.Evidence.Summary,
			"verified_by":       verdict.VerifiedBy,
			"verified_at":       s.now().UTC().Format(time.RFC3339Nano),
			"verified_by_actor": sub.ActorID,
		})
		if err != nil {
			return transitionOutcome{}, newError(httpStatusInternal, "encode_evidence", err.Error())
		}
		now := s.now().UTC().Truncate(time.Microsecond)
		params.Evidence = ev
		params.EvidenceVerifiedBy = strPtr(verdict.VerifiedBy)
		params.EvidenceHeadSha = strPtr(in.Evidence.HeadSHA)
		params.HeadSha = strPtr(in.Evidence.HeadSHA)
		params.ReviewRequestedAt = &now
		if err := s.RequestIssueReview(ctx, tx, wsID, run.IssueID); err != nil {
			return transitionOutcome{}, err
		}
	}

	// 4) 各条边的落库副作用
	switch {
	case to == domain.RunQueued && (from == domain.RunFailed || from == domain.RunReview):
		a := run.Attempt + 1
		params.Attempt = &a
	case to == domain.RunWorking && run.StartedAt == nil:
		now := s.now().UTC().Truncate(time.Microsecond)
		params.StartedAt = &now
	case to == domain.RunFailed:
		now := s.now().UTC().Truncate(time.Microsecond)
		params.EndedAt = &now
		params.LastErrorCode = optStr(in.Reason)
	case to == domain.RunMerged || to == domain.RunCancelled:
		now := s.now().UTC().Truncate(time.Microsecond)
		params.EndedAt = &now
	case to == domain.RunDeferred:
		params.DeferReason = optStr(in.Reason)
	}
	if in.RuntimeID != "" {
		params.RuntimeID = optStr(in.RuntimeID)
	}

	updated, err := q.TransitionRunState(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return transitionOutcome{}, errConflict("state_changed", "run 状态已被并发修改，请重试")
		}
		return transitionOutcome{}, newError(httpStatusInternal, "transition_run", err.Error())
	}

	// 5) 租约收尾：认领建租约，离开占用态释放（cancelling 仍等 daemon ack，不提前放）
	if to == domain.RunClaimed {
		if _, err := s.acquireLease(ctx, tx, wsID, updated, in.RuntimeID); err != nil {
			return transitionOutcome{}, err
		}
	} else if domain.Occupied(from) && !domain.Occupied(to) && to != domain.RunCancelling {
		if err := s.releaseLease(ctx, tx, run.ID, updated); err != nil {
			return transitionOutcome{}, err
		}
	}

	lease, _ := q.GetLease(ctx, run.ID)
	if _, err := s.appendAudit(ctx, tx, wsID, sub,
		"run.transition", "run", updated.ID, updated.ID, in.Reason,
		map[string]any{
			"from":        from,
			"to":          to,
			"attempt":     updated.Attempt,
			"lease_epoch": lease.Epoch,
			"verified_by": derefStr(updated.EvidenceVerifiedBy),
		}); err != nil {
		return transitionOutcome{}, err
	}
	return transitionOutcome{run: updated}, nil
}

// markBlocked 把"证据缺失/未核验"的 run 落到 blocked（SPEC §3 的 Working→Blocked），
// 返回落库后的行；该状态没有进 blocked 的边时原样返回。
func (s *Service) markBlocked(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject, run sqlc.Run, reasonCode string) (sqlc.Run, error) {
	if !domain.CanTransition(run.State, domain.RunBlocked) {
		return run, nil // 该状态本来就没有进 blocked 的边：保持原状，由调用方拿到 409
	}
	updated, err := q.TransitionRunState(ctx, sqlc.TransitionRunStateParams{
		WorkspaceID: wsID, ID: run.ID, State: run.State, State_2: domain.RunBlocked,
		LastErrorCode: optStr(reasonCode),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return sqlc.Run{}, newError(httpStatusInternal, "mark_blocked", err.Error())
	}
	if errors.Is(err, pgx.ErrNoRows) {
		updated = run
	}
	// blocked 不是占用态：等人答复期间 daemon 不该还握着运行权
	if err := s.releaseLease(ctx, tx, run.ID, updated); err != nil {
		return sqlc.Run{}, err
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub,
		"run.block", "run", run.ID, run.ID, reasonCode,
		map[string]any{"from": run.State, "to": domain.RunBlocked}); err != nil {
		return sqlc.Run{}, err
	}
	return updated, nil
}

// CancelRun 幂等取消：已在 cancelling/cancelled 时直接返回当前状态，不重复写审计。
func (s *Service) CancelRun(ctx context.Context, sub authz.Subject, runID, reason string) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	if err := s.authorize(ctx, sub, "update", "run", runID); err != nil {
		return sqlc.Run{}, err
	}
	var out sqlc.Run
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: runID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", runID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		switch run.State {
		case domain.RunCancelled, domain.RunCancelling:
			out = run // 幂等：取消是意图，不重复落库
			return nil
		case domain.RunMerged:
			return errConflict("already_merged", "已合并的 run 不能取消")
		}
		to := cancelTarget(run.State)
		if to == "" {
			return illegalTransition(run.State, domain.RunCancelled, "illegal_transition", "该状态不能取消")
		}
		if !domain.CanTransition(run.State, to) {
			return illegalTransition(run.State, to, "illegal_transition", "该状态不能直接取消")
		}
		res, err := s.applyRunTransition(ctx, tx, q, wsID, sub, run, TransitionInput{To: to, Reason: reason})
		if err != nil {
			return err
		}
		if res.rejected != nil { // 取消不该触发证据门：真出现就说明边集变了
			return res.rejected
		}
		out = res.run
		return nil
	})
	return out, err
}

// ReviewInput 是评审决策入参（SPEC-P1-03 §1）。
type ReviewInput struct {
	Decision        string // approve | reject
	Reason          string
	ExpectedHeadSHA string
}

// ReviewRun 评审门：只有 user 能把 run 推离 review；打回必须带原因。
func (s *Service) ReviewRun(ctx context.Context, sub authz.Subject, runID string, in ReviewInput) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	if err := s.authorize(ctx, sub, "review", "run", runID); err != nil {
		return sqlc.Run{}, err
	}
	decision := strings.TrimSpace(in.Decision)
	if decision != "approve" && decision != "reject" {
		return sqlc.Run{}, errInvalid("invalid_decision", "decision 只能是 approve|reject")
	}
	if decision == "reject" && strings.TrimSpace(in.Reason) == "" {
		return sqlc.Run{}, errInvalid("reason_required", "打回必须给出原因")
	}

	var out sqlc.Run
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: runID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", runID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if run.State != domain.RunReview {
			return errConflict("not_in_review", "只有待评审的 run 可以做评审决策").
				withDetails("state", run.State)
		}
		if sub.ActorType != string(domain.ActorUser) {
			return errForbidden("actor_not_allowed", "只有 user 可以批准或打回评审")
		}
		headSHA := derefStr(run.EvidenceHeadSha)
		if in.ExpectedHeadSHA != "" && in.ExpectedHeadSHA != headSHA {
			return errConflict("head_sha_mismatch", "评审时的 head 已变，请重新看 diff").
				withDetails("expected", in.ExpectedHeadSHA, "current", headSHA)
		}
		to := domain.RunMerged
		if decision == "reject" {
			to = domain.RunQueued
		}
		res, err := s.applyRunTransition(ctx, tx, q, wsID, sub, run, TransitionInput{
			To: to, Reason: in.Reason, Retryable: true,
		})
		if err != nil {
			return err
		}
		if res.rejected != nil {
			return res.rejected
		}
		if _, err := q.CreateReviewDecision(ctx, sqlc.CreateReviewDecisionParams{
			ID: ids.New(), WorkspaceID: wsID, RunID: runID, ReviewerID: sub.ActorID,
			Decision: decision, Reason: in.Reason, HeadSha: headSHA, CiRef: nil,
		}); err != nil {
			return newError(httpStatusInternal, "review_decision", err.Error())
		}
		out = res.run
		return nil
	})
	return out, err
}

// triggerKey 是同一次触发对同一 agent 的稳定幂等键：
// 重复投递同一条评论不会起两个 run，但不同评论各自独立。
func triggerKey(commentID, agentID string) string {
	sum := sha256.Sum256([]byte("superade:run:" + commentID + ":" + agentID))
	return "ik_" + hex.EncodeToString(sum[:])
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
