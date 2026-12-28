package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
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

// Verdict 是服务端对证据的核验结论。CIRef 是可信源回给的流水线引用（仅 ci 来源有）。
type Verdict struct {
	Accepted   bool
	VerifiedBy string // ci | daemon | human_override
	ReasonCode string
	Detail     string
	CIRef      string
}

// EvidenceVerifier 是证据可信源抽象：真实 CI 回读（取 VCS 上该 SHA 的流水线结论）
// 由 DefaultVerifier 在装配了 vcs.Client 时实现（SPEC-P1-03 §4）。
type EvidenceVerifier interface {
	Verify(ctx context.Context, q *sqlc.Queries, run sqlc.Run, sub authz.Subject, ev EvidenceInput) (Verdict, error)
}

// DefaultVerifier 按 SPEC-P1-03 §4 与 SPEC-P1-04 一.7 判定：
//   - 证据字段不全 → incomplete_evidence
//   - human_override → 仅 workspace admin / project owner，且必须走事件脊柱审计
//   - ci_mode=none → daemon 隔离执行且测试通过即放行，来源记 daemon（降级但不永久阻塞）
//   - ci_mode=ci → 以 VCS 该 SHA 的 CI 结论为唯一可信源：
//     1) 该 run 必须有开放 PR（否则 pr_required）；
//     2) 证据 head_sha 必须等于已登记 PR head 与 VCS 上 MR 的实际 tip（否则 head_sha_not_pr_tip）；
//     3) 该 SHA 必须有 success 状态的流水线（否则 ci_pipeline_missing / ci_not_green）。
//     调用方自称的 verified_by 不作为放行依据；未装配 VCS 时显式拒绝（ci_source_unavailable）。
type DefaultVerifier struct {
	VCS    vcs.Client
	Tokens RepoTokenSource
	// Metrics 可选：VCS 回读结算打点（MISON-37「Gitee 回读失败」指标面）。
	// nil 接收者安全，未装配时静默跳过。
	Metrics *observability.Metrics
}

func (v DefaultVerifier) Verify(ctx context.Context, q *sqlc.Queries, run sqlc.Run, sub authz.Subject, ev EvidenceInput) (Verdict, error) {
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
	if v.VCS == nil {
		return Verdict{ReasonCode: "ci_source_unavailable",
			Detail: "未接入 VCS CI 回读，ci_mode=ci 的证据无法核验"}, nil
	}
	return v.verifyWithVCS(ctx, q, run, ev)
}

// verifyWithVCS 走真实 VCS 回读：head_sha == PR tip 且该 SHA 的流水线 success。
func (v DefaultVerifier) verifyWithVCS(ctx context.Context, q *sqlc.Queries, run sqlc.Run, ev EvidenceInput) (Verdict, error) {
	if q == nil {
		return Verdict{ReasonCode: "ci_source_unavailable", Detail: "缺少查询上下文"}, nil
	}
	pr, err := q.GetLatestOpenPRRefByRun(ctx, sqlc.GetLatestOpenPRRefByRunParams{
		WorkspaceID: run.WorkspaceID, RunID: &run.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Verdict{ReasonCode: "pr_required",
			Detail: "ci_mode=ci：需先登记 PR（POST /runs/{id}/pr）并核验 head_sha==PR tip"}, nil
	}
	if err != nil {
		return Verdict{}, err
	}
	if pr.HeadSha != ev.HeadSHA {
		return Verdict{ReasonCode: "head_sha_not_pr_tip",
			Detail: "证据 head_sha 与已登记 PR 的 head 不一致"}, nil
	}
	repo, err := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: run.WorkspaceID, ID: pr.RepoID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Verdict{ReasonCode: "pr_repo_missing", Detail: "PR 指向的仓库不存在"}, nil
		}
		return Verdict{}, err
	}
	// MISON-45：CI 证据只认受信源。agent 在 PR 登记时自建的 repo 行（host 由 agent
	// 自带 URL 决定、无凭据、未经管理员核验）不得产出 verified_by=ci——假 host 可以
	// 按 GitLab API 形状自报 pipeline=success。管理员 verify 转正前一律按未核验拒绝。
	if !repo.EvidenceTrusted {
		return Verdict{ReasonCode: "repo_untrusted",
			Detail: "PR 指向的仓库未经管理员受信（agent 自建 repo 行），不能作为 CI 证据源；verify 转正后再提交证据"}, nil
	}
	ref, err := v.vcsRef(ctx, q, repo)
	if err != nil {
		return Verdict{}, err
	}
	mr, err := v.VCS.MergeRequestForIID(ctx, ref, pr.Number)
	v.Metrics.ObserveVCSReadback(ref.HostKind, "pr_tip", err)
	if err != nil {
		return vcsFailureVerdict(err, "读取 PR tip 失败"), nil
	}
	if mr.SHA != ev.HeadSHA {
		return Verdict{ReasonCode: "head_sha_not_pr_tip",
			Detail: "VCS 上 PR 的实际 tip 与证据 head_sha 不一致"}, nil
	}
	pl, err := v.VCS.PipelineForSHA(ctx, ref, ev.HeadSHA)
	v.Metrics.ObserveVCSReadback(ref.HostKind, "ci_pipeline", err)
	if err != nil {
		return vcsFailureVerdict(err, "回读流水线失败"), nil
	}
	if pl.SHA != "" && pl.SHA != ev.HeadSHA {
		return Verdict{ReasonCode: "ci_sha_mismatch", Detail: "流水线结论不属于证据 head_sha"}, nil
	}
	if pl.Status != "success" {
		return Verdict{ReasonCode: "ci_not_green", Detail: "流水线状态为 " + pl.Status}, nil
	}
	ciRef := strings.TrimSpace(pl.WebURL)
	if ciRef == "" {
		// MISON-30：Gitee check run 等适配器可能不回页面 URL，稳定引用按实际 host_kind 生成。
		kind := ref.HostKind
		if kind == "" {
			kind = "gitlab"
		}
		ciRef = fmt.Sprintf("%s:pipeline:%d", kind, pl.ID)
	}
	return Verdict{Accepted: true, VerifiedBy: domain.VerifiedByCI, CIRef: ciRef,
		Detail: "VCS CI 结论 success（head_sha==PR tip）"}, nil
}

func (v DefaultVerifier) vcsRef(ctx context.Context, q *sqlc.Queries, repo sqlc.Repo) (vcs.RepoRef, error) {
	base, err := vcs.BaseURLFromCloneURL(repo.CloneUrl)
	if err != nil {
		return vcs.RepoRef{}, newError(httpStatusInternal, "repo_clone_url", err.Error())
	}
	ref := vcs.RepoRef{HostKind: repo.HostKind, BaseURL: base, ProjectID: repo.ExternalID}
	if v.Tokens != nil {
		tok, err := v.Tokens.RepoToken(ctx, q, repo)
		if err != nil {
			return vcs.RepoRef{}, newError(httpStatusInternal, "repo_token", err.Error())
		}
		ref.Token = tok
	}
	return ref, nil
}

// vcsFailureVerdict 把 VCS 调用失败归成"未核验"（不是放行，也不是 500）：
// 缺/不匹配 → Blocked 是 SPEC-P1-03 §4 的规定；detail 不含凭据。
func vcsFailureVerdict(err error, prefix string) Verdict {
	switch {
	case errors.Is(err, vcs.ErrPipelineNotFound):
		return Verdict{ReasonCode: "ci_pipeline_missing", Detail: "该 head_sha 没有流水线记录"}
	case errors.Is(err, vcs.ErrMergeRequestNotFound):
		return Verdict{ReasonCode: "pr_not_found_on_vcs", Detail: "VCS 上找不到该 MR"}
	case errors.Is(err, vcs.ErrUnauthorized):
		return Verdict{ReasonCode: "vcs_unauthorized", Detail: "VCS 凭证被拒"}
	default:
		return Verdict{ReasonCode: "vcs_unavailable", Detail: prefix + ": " + err.Error()}
	}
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
// MISON-48（MISON-47 评审 F5 补项）：这是 HTTP 派 run 面，按 run.dispatch 判定——
// 仅 user 真人。此前任何 agent 不经评论/指派就能把 run 入队到别的 agent 名下
// （探针实证 agent-1 替 agent-2 建 queued run），等于替他人占用执行位、伪造触发面；
// 协作起 run 的正路是评论触发的 wake/pass_on（enqueueRunTx 事务内直连，留
// trigger comment 归属），不经这个口。
func (s *Service) EnqueueRun(ctx context.Context, sub authz.Subject, in EnqueueInput) (EnqueueResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return EnqueueResult{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRunDispatch, "run", ""); err != nil {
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
		// 重放也要过可见性（MISON-14）：拿别人的 run 的幂等键探不到内容。
		if err := guardRun(ctx, q, wsID, sub, existing); err != nil {
			return sqlc.Run{}, false, err
		}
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
	// MISON-14：入队要求调用者读得到该 issue（私有项目对非成员不可见）。
	if err := guardIssue(ctx, q, wsID, sub, iss); err != nil {
		return sqlc.Run{}, false, err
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
	// GateSatisfied = ADR-019 验收门判定通过（mergePRTx 在服务层算好后传入），
	// 仅影响 agent 的 review->merged 边；进库前的最终判定仍由 domain.Guard 收口。
	GateSatisfied bool
	// GateRejectAuthorized = 第二路评审阻断结论后的服务端自动返修派发
	// （RecordGateVerdict 内部路径专用，请求体拿不到）。
	GateRejectAuthorized bool
	// CancelSource / CancelEscalation / CancelTreeGone 是取消/打断落库时的来源与
	// 收口结果（MISON-41；只有服务端内部路径填，HTTP 请求体没有这些字段）。
	// CancelSource 会写进 run.transition 审计载荷；CancelTreeGone 为 false 时
	// 落 cancelled 会同时写 last_error_code=cancel_residual_process（残留要看得见）。
	CancelSource     string
	CancelEscalation string
	CancelTreeGone   *bool
	// InterruptIntentRecorded 标明本次进 interrupted 的 `interrupt_requested` 界标事件
	// 已由控制面（requestRunStop）自落，applyRunTransition 不再补写（MISON-51 返修 P1）。
	InterruptIntentRecorded bool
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
	// MISON-23：迁移落到完成态（review/merged/cancelled/failed）时补一次终态成本核验，
	// 单点挂在状态机出口，覆盖 daemon done/failed、人工 override、取消 ack 等全部路径。
	// 核验故障不拖累状态机结论：warn 日志可见，管理员可经 POST /runs/{id}/cost-check 重核。
	if costCompleteStates(out.State) {
		if _, cerr := s.FinalRunCostCheck(ctx, wsID, runID); cerr != nil {
			s.logCostCheckWarn(ctx, runID, cerr)
		}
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
	// MISON-14：迁移入口同样走 run 可见性链（执行 agent 本人豁免，见 guardRun）。
	if err := guardRun(ctx, q, wsID, sub, run); err != nil {
		return transitionOutcome{}, err
	}
	// MISON-47：REST/daemon 状态机入口统一核归属——agent 只能迁移自己名下的 run。
	// 服务端协作路径（inquire/pass-on/门返工/取消下达）走 applyRunTransition 直连，
	// 各自的授权门自证；这里挡的是"以 agent 身份驱动他人 run"（推状态、伪造证据、报 failed）。
	if err := requireAgentOwnsRun(sub, run); err != nil {
		return transitionOutcome{}, err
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
		ActorType:            domain.ActorType(sub.ActorType),
		Attempt:              int(run.Attempt),
		MaxAttempts:          int(run.MaxAttempts),
		Retryable:            in.Retryable,
		HasEvidence:          true,
		GateSatisfied:        in.GateSatisfied,
		GateRejectAuthorized: in.GateRejectAuthorized,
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
	// CollabDriven 表示这是协作/控制面事件（如 inquire 让 run 进 blocked、服务端下达
	// cancel/interrupt）而非 daemon 上报进度：它不主张"我还在跑"，所以跳过 epoch 围栏，
	// 也就**不会顺带核归属**——谁有权发起由调用方自己收口（取消/打断的占用态由
	// runcontrol.go 的 not_your_run 门核"agent 只能动自家名下的 run"，comment/move 路径
	// 由各自的 issue 写权限检查兜住）。改这里的调用方要先确认这条。
	if (domain.NeedsLease(from) || from == domain.RunCancelling) &&
		sub.ActorType == string(domain.ActorAgent) && !in.CollabDriven {
		if to == domain.RunCancelled {
			// 取消 ack（cancelling → cancelled）：只比代次不比过期——租约到期后
			// 进程才被收干净也是有效确认；epoch 不符照样拒（MISON-41）。
			if err := fenceEpochOnly(ctx, q, run, in.LeaseEpoch); err != nil {
				return transitionOutcome{}, err
			}
		} else if err := s.fence(ctx, tx, sub, run, in.LeaseEpoch, in.RuntimeID); err != nil {
			return transitionOutcome{}, err
		}
	}

	params := sqlc.TransitionRunStateParams{WorkspaceID: wsID, ID: run.ID, State: from, State_2: to}

	// 3) 进 review 前必须过证据核验；漏传或未通过可信核验都按 SPEC 落 blocked
	var ciVerifiedHead string
	if domain.NeedsEvidence(to) {
		if in.Evidence == nil {
			blocked, err := s.markBlocked(ctx, tx, q, wsID, sub, run, "missing_evidence")
			if err != nil {
				return transitionOutcome{}, err
			}
			// MISON-22：证据缺失也是一条返工要求，返工 run 的 prompt 要看得见原因。
			if err := s.recordReworkTx(ctx, tx, q, wsID, sub, run.IssueID, "evidence", "missing_evidence",
				ContextRework{
					RunID: run.ID, Attempt: int(run.Attempt), Source: "evidence",
					Reason: "run.done 必须携带证据才能进评审", ReasonCode: "missing_evidence",
				}); err != nil {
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
			// MISON-22：核验失败与打回同性质（这一轮不算交付）。带 reason_code 与被拒的
			// head_sha 进上下文，下一轮才不会再拿同一个 head 顶回来。
			if err := s.recordReworkTx(ctx, tx, q, wsID, sub, run.IssueID, "evidence", verdict.ReasonCode,
				ContextRework{
					RunID: run.ID, Attempt: int(run.Attempt), Source: "evidence",
					Reason: verdict.Detail, ReasonCode: verdict.ReasonCode,
					HeadSHA: strings.TrimSpace(in.Evidence.HeadSHA),
				}); err != nil {
				return transitionOutcome{}, err
			}
			return transitionOutcome{
				run: blocked,
				rejected: errConflict("evidence_unverified", "证据未通过核验: "+verdict.Detail).
					withDetails("reason_code", verdict.ReasonCode, "state", blocked.State, "from", from),
			}, nil
		}
		ciRef := strings.TrimSpace(in.Evidence.CIRef)
		if strings.TrimSpace(verdict.CIRef) != "" {
			ciRef = verdict.CIRef // 可信源回的流水线引用优先（调用方的 ci_ref 只是自称）
		}
		ev, err := marshalJSON(map[string]any{
			"head_sha":          in.Evidence.HeadSHA,
			"test_cmd":          in.Evidence.TestCmd,
			"test_exit":         in.Evidence.TestExit,
			"log_hash":          in.Evidence.LogHash,
			"ci_ref":            ciRef,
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
		if verdict.VerifiedBy == domain.VerifiedByCI {
			ciVerifiedHead = in.Evidence.HeadSHA
		}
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
	case to == domain.RunBlocked:
		// MISON-26：inquire 这类协作阻塞边把原因写进行内（trigger_outcome 与
		// issue_context 早就带同一 reason），看板归因于是能只靠 run 行自证；
		// 证据门落 blocked 走 markBlocked 自带 last_error_code，不经这条边。
		params.LastErrorCode = optStr(in.Reason)
	case to == domain.RunMerged || to == domain.RunCancelled:
		now := s.now().UTC().Truncate(time.Microsecond)
		params.EndedAt = &now
		if to == domain.RunCancelled && in.CancelTreeGone != nil && !*in.CancelTreeGone {
			// 取消执行了、进程树没确认收干净：终态照落，但残留必须落在行里可见
			// （MISON-41：不静默吞掉没收掉的子进程）。
			params.LastErrorCode = optStr("cancel_residual_process")
		}
	case to == domain.RunDeferred:
		params.DeferReason = optStr(in.Reason)
	case to == domain.RunCancelling:
		// MISON-51：进 cancelling 即立 ack 兜底窗口的计时锚点（与租约无关）。
		// 所有入态路径（取消控制面、REST transitions）都从这里过，锚点不会缺。
		now := s.now().UTC().Truncate(time.Microsecond)
		params.CancelRequestedAt = &now
	}
	if in.RuntimeID != "" {
		// MISON-47：agent 主体的 runtime_id 只是"当前绑定的回执"，不接受改绑——
		// WS 数据面传的本来就是行内值，REST 请求体想借迁移把 run 重绑到别的 runtime
		// 一律拒。比对口径与 fence 的 runtime 维度同源（评审返修 F3）：有租约行时比
		// 租约上记的持有者，否则比 run 行。user/system 保留运维语义，但改绑会把租约行
		// 一并刷新（见步骤 5），两行不再漂移。
		claimed := in.RuntimeID
		holder := run.RuntimeID
		if l, lerr := q.GetLease(ctx, run.ID); lerr == nil && l.RuntimeID != nil {
			holder = l.RuntimeID
		}
		if sub.ActorType == string(domain.ActorAgent) && holder != nil &&
			*holder != "" && claimed != *holder {
			return transitionOutcome{}, errForbidden("runtime_mismatch",
				"agent 迁移不能重绑 run 的 runtime，只能回执当前绑定").
				withDetails("lease_runtime", *holder, "claimed_runtime", claimed)
		}
		params.RuntimeID = optStr(claimed)
	}

	updated, err := q.TransitionRunState(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return transitionOutcome{}, errConflict("state_changed", "run 状态已被并发修改，请重试")
		}
		return transitionOutcome{}, newError(httpStatusInternal, "transition_run", err.Error())
	}
	s.metrics.ObserveRunTransition(from, to)

	// MISON-51 返修（Verifier P1）：打断轮次的 `request_id` 界标必须对**所有**入
	// interrupted 的路径成立。控制面（requestRunStop）自落事件；通用 transitions
	// 端点直推 `working → interrupted`（这条边不在 UserOnly 里）不经控制面、原来不留
	// 任何 run_event——取消扫尾的"打断确认复用"按最新一轮 request_id 配对判定，缺一
	// 条界标就会拿上一轮 `tree_gone=true` 的旧确认去收一个被重启过的执行体（终态
	// 不可逆，正是返修 F2 的谎报形态）。这里补写一条新 request_id 的界标事件：配对
	// 自然失效，回放与补投也第一次看得见"人工直推的打断"。
	if to == domain.RunInterrupted && !in.InterruptIntentRecorded {
		source := sub.ActorType
		if source == "" {
			source = cancelSourceUnknown
		}
		if err := s.appendServerEventTx(ctx, q, updated.ID, runEventInterruptRequested, stopIntentEvent{
			RequestID: "rc_" + ids.New(), Source: source, Reason: in.Reason,
			ActorType: sub.ActorType, ActorID: sub.ActorID, From: from, To: to,
		}); err != nil {
			return transitionOutcome{}, err
		}
	}

	// 证据经 VCS CI 核验通过时，把同一 head 的开放 PR 行标 head_sha_verified（评审/合并门的展示依据）。
	if ciVerifiedHead != "" {
		if pr, perr := q.GetLatestOpenPRRefByRun(ctx, sqlc.GetLatestOpenPRRefByRunParams{
			WorkspaceID: wsID, RunID: &run.ID,
		}); perr == nil && pr.HeadSha == ciVerifiedHead && !pr.HeadShaVerified {
			if _, merr := q.MarkPRRefHeadVerified(ctx, sqlc.MarkPRRefHeadVerifiedParams{
				WorkspaceID: wsID, ID: pr.ID,
			}); merr != nil {
				return transitionOutcome{}, newError(httpStatusInternal, "mark_pr_verified", merr.Error())
			}
		} else if perr != nil && !errors.Is(perr, pgx.ErrNoRows) {
			return transitionOutcome{}, newError(httpStatusInternal, "get_pr", perr.Error())
		}
	}
	// MISON-43：进 review 的事务里兑现 pr.created 落库时记下的关键路径评审请求
	// （第二路评审绑定"带证据的产出"——证据门刚过就自动接线，不等实现方手工发起）。
	if to == domain.RunReview {
		if gerr := s.fireDueGateRequestsTx(ctx, tx, q, wsID, sub, updated); gerr != nil {
			return transitionOutcome{}, gerr
		}
	}

	// 5) 租约收尾：认领建租约，离开占用态释放（cancelling 仍等 daemon ack，不提前放）
	if to == domain.RunClaimed {
		if _, err := s.acquireLease(ctx, tx, wsID, updated, in.RuntimeID); err != nil {
			return transitionOutcome{}, err
		}
	} else {
		// MISON-47（评审返修 F3）：user/system 携带 runtime 的迁移（改绑）把租约行的
		// 持有者一并刷新，run/lease 两行保持同源——fence 与改绑判定的比对口径不再漂移，
		// daemon 按原 runtime 上报不会被误围栏到 TTL 过期。无租约行时 :exec 空落。
		if in.RuntimeID != "" && sub.ActorType != string(domain.ActorAgent) {
			if err := q.UpdateLeaseRuntime(ctx, sqlc.UpdateLeaseRuntimeParams{
				RunID: run.ID, RuntimeID: optStr(in.RuntimeID),
			}); err != nil {
				return transitionOutcome{}, newError(httpStatusInternal, "update_lease_runtime", err.Error())
			}
		}
		if domain.Occupied(from) && !domain.Occupied(to) && to != domain.RunCancelling {
			if err := s.releaseLease(ctx, tx, run.ID, updated); err != nil {
				return transitionOutcome{}, err
			}
		} else if to == domain.RunCancelled {
			// cancelling → cancelled 的 ack 落终态：cancelling 不在 Occupied 集合里
			// （上一条分支覆盖不到），但取消执行完必须把租约收掉，不给后来者留有效代次
			// 可以续用的窗口（MISON-41）。
			if err := s.releaseLease(ctx, tx, run.ID, updated); err != nil {
				return transitionOutcome{}, err
			}
		}
	}
	// 6) 工作副本回收（MISON-11）：按目标态把 active unit 标 merged/abandoned/dirty。
	// blocked 不回收（人答复后续跑复用同一副本）；同事务写 unit.recycle 审计。
	if err := s.recycleUnitForTransition(ctx, tx, q, wsID, sub, run, from, to); err != nil {
		return transitionOutcome{}, err
	}
	// 6b) MISON-22：人答复后续跑（blocked -> queued）时把待确认项收成已答复，
	// 续跑的 run.start 才继承得到"人已答过"。没有待确认项时不写不审计。
	// 只认 user actor：blocked -> queued 不在 domain.UserOnly 里，执行中的 agent
	// 也能自推这条边（VerbWrite 放 agent、blocked 不占租约），不按 actor 收口就等于
	// 让 agent 把自填的 reason 写成"人已答复"再喂回下一轮 prompt。
	if from == domain.RunBlocked && to == domain.RunQueued && sub.ActorType == string(domain.ActorUser) {
		if err := s.answerOpenQuestionTx(ctx, tx, q, wsID, sub, run.IssueID, run.ID, in.Reason, "resume"); err != nil {
			return transitionOutcome{}, err
		}
	}

	lease, _ := q.GetLease(ctx, run.ID)
	auditPayload := map[string]any{
		"from":        from,
		"to":          to,
		"attempt":     updated.Attempt,
		"lease_epoch": lease.Epoch,
		"verified_by": derefStr(updated.EvidenceVerifiedBy),
	}
	// 取消/打断的落库带上来源与收口结果（MISON-41）：脊柱审计要能自证"谁取消的、
	// 信号收到哪一级、进程树有没有收干净"，不必回读 run_event。
	if in.CancelSource != "" {
		auditPayload["cancel_source"] = in.CancelSource
	}
	if in.CancelEscalation != "" {
		auditPayload["cancel_escalation"] = in.CancelEscalation
	}
	if in.CancelTreeGone != nil {
		auditPayload["cancel_tree_gone"] = *in.CancelTreeGone
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub,
		"run.transition", "run", updated.ID, updated.ID, in.Reason, auditPayload); err != nil {
		return transitionOutcome{}, err
	}
	// 7) MISON-17：进评审 / 阻塞 / 合并完成三类人要知情的落点，同事务投站内通知
	// （受众与静音见 notifyRunTx；失败即随迁移回滚，不静默漏通知）。
	// 打回（rejected）不在这里——它的判定依据是 review_decision，挂在 ReviewRun。
	var notifyKind string
	switch to {
	case domain.RunReview:
		notifyKind = domain.NotifyReview
	case domain.RunBlocked:
		notifyKind = domain.NotifyBlocked
	case domain.RunMerged:
		notifyKind = domain.NotifyMerged
	}
	if notifyKind != "" {
		if err := s.notifyRunTx(ctx, q, wsID, sub, updated, notifyKind, in.Reason); err != nil {
			return transitionOutcome{}, err
		}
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
	} else if err == nil {
		s.metrics.ObserveRunTransition(run.State, domain.RunBlocked)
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
	// MISON-17：证据缺失/未核验落到 blocked 也要人知情。只在行确实迁移成功时投——
	// 并发下 0 行更新（ErrNoRows 分支）说明状态早已不是当初的 from，事件并未发生。
	if err == nil && updated.State == domain.RunBlocked {
		if err := s.notifyRunTx(ctx, q, wsID, sub, updated, domain.NotifyBlocked, reasonCode); err != nil {
			return sqlc.Run{}, err
		}
	}
	return updated, nil
}

// CancelRun 幂等取消：已在 cancelling/cancelled 时直接返回当前状态，不重复写审计。
// 占用态落 cancelling 并把 run.cancel 下发给持有它的 daemon（MISON-41）；
// 未被运行时占用的（queued/deferred/blocked）直接落 cancelled 终态。
func (s *Service) CancelRun(ctx context.Context, sub authz.Subject, runID, reason string) (sqlc.Run, error) {
	return s.runStop(ctx, sub, runID, stopKindCancel, reason)
}

// ReviewInput 是评审决策入参（SPEC-P1-03 §1）。
type ReviewInput struct {
	Decision        string // approve | reject
	Reason          string
	ExpectedHeadSHA string
	// Requirements 是打回时附带的返工要求（可选，进 issue_context 供下一轮继承）。
	Requirements []string
}

// ReviewRun 评审门：只有 user 能把 run 推离 review；打回必须带原因。
//
// MISON-11 起：
//   - approve：若该 run 有未合并 PR，走合并门（mergePRTx：核 head==PR tip、调 VCS 合并、
//     标 PR merged、同事务留 review_decision 与审计）；无 PR（例如 ci_mode=none 的降级仓库）
//     则按原路直接进 merged。两种路径都只允许 user。
//   - reject：run 退回 queued，attempt+1（返工/新 attempt，受 max_attempts 约束），
//     写入带原因的 review_decision，工作副本标 abandoned（下次认领新建）。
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
		if err := guardRun(ctx, q, wsID, sub, run); err != nil {
			return err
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
		if decision == "approve" {
			// 有未合并 PR → 走合并门（PR 必须存在且 tip 与证据 head 一致才放行）。
			pr, perr := q.GetLatestOpenPRRefByRun(ctx, sqlc.GetLatestOpenPRRefByRunParams{
				WorkspaceID: wsID, RunID: &run.ID,
			})
			if perr == nil {
				pr2, run2, merr := s.mergePRTx(ctx, tx, q, wsID, sub, pr, run, in.ExpectedHeadSHA, in.Reason)
				if merr != nil {
					return merr
				}
				out = run2
				_ = pr2
				return nil
			}
			if !errors.Is(perr, pgx.ErrNoRows) {
				return newError(httpStatusInternal, "get_pr", perr.Error())
			}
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
			Decision: decision, Reason: in.Reason, HeadSha: headSHA,
			CiRef: optStr(evidenceCIRef(run)),
			// MISON-49：decided_at 与 review_requested_at 同钟源（s.now()），
			// attempt 记被评审的那一轮（applyRunTransition 打回时已 +1，run 仍是旧值）。
			DecidedAt: s.now().UTC().Truncate(time.Microsecond),
			Attempt:   run.Attempt,
		}); err != nil {
			return newError(httpStatusInternal, "review_decision", err.Error())
		}
		// MISON-22：打回必须把原因与要求写进上下文（Must#13 的"二次 run 继承"就靠这条）；
		// 批准且没走 PR 合并门（ci_mode=none 降级等）时，把已核验的 head 记成产出。
		if decision == "reject" {
			if err := s.recordReworkTx(ctx, tx, q, wsID, sub, run.IssueID, "review", in.Reason, ContextRework{
				RunID: runID, Attempt: int(run.Attempt) + 1, Source: "review",
				Reason: in.Reason, Requirements: in.Requirements, HeadSHA: headSHA,
			}); err != nil {
				return err
			}
			// MISON-17：打回对创建人/项目成员是关键事件（返工开始了），同事务投
			// kind=rejected 站内通知；打回人自己不再收一份。
			if err := s.notifyRunTx(ctx, q, wsID, sub, run, domain.NotifyRejected, in.Reason); err != nil {
				return err
			}
		} else if headSHA != "" {
			if err := s.recordMergeTx(ctx, tx, q, wsID, sub, run.IssueID, in.Reason, ContextArtifact{
				Kind: "commit", HeadSHA: headSHA, State: "merged", RunID: runID, Note: "评审批准，无 PR 直合",
			}, ""); err != nil {
				return err
			}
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
