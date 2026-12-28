package service

// MISON-39（ADR-019）：验收门分级的服务层编排——关键路径 PR 的第二路评审请求、
// Verifier 结论回流、60 分钟降级留痕与自动返工单。纯判定目录在
// internal/domain/acceptance.go，这里只做「取数 → 判定 → 同事务留痕」的编排。
//
// 口径（ADR-019 决策 1~5）：
//   - standard：证据门（MISON-11 的 head_sha/CI 核验）齐备后实现 agent 可自合并；
//   - critical（含 unknown，fail closed）：合并前必须有被指派 Verifier 对该 head 的
//     「可合并」结论；merge_after_fixes / not_mergeable / 无结论一律阻断终态。
//     Verifier 身份绑定项目配置（project.verifier_agent_id）并核验与实现 agent 的
//     harness 异构；打回类结论由服务端自动把 run 退回队列、落返工上下文；
//   - 降级：请求超 60 分钟无结论允许实现 agent 合并，但同事务必须落四件留痕——
//     请求置 downgraded、原 issue 系统评论、托管侧 PR 评论（合并提交成功后经
//     gate_pr_delivery 队列送达，失败重试留痕——绝不在合并结果未定时先说"已合并"）、
//     自动创建返工 issue（指派给 Verifier，缺口挂回去）；
//   - P0/P1 未清零的「可合并」在写入侧即拒（决策 5 不因自合并放宽）。
// 人类终审口（review/done/human_override）不经这套门：人本身是最高判定。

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
	"github.com/superade/superade/internal/vcs"
)

// GateDowngradeWindowDefault 是 ADR-019 决策 3 的降级窗口：60 分钟无结论逃生门。
const GateDowngradeWindowDefault = 60 * time.Minute

// 验收门审计 verb（事件脊柱；replay.go 有对应 marker 映射，降级在时间线上可见）。
const (
	auditGateRequested = "gate.review_requested"
	auditGateVerdict   = "gate.verdict"
	auditGateDowngrade = "gate.downgraded"
)

// GateMode 标注一次合并凭哪条路过的验收门（进 run.merge 审计 payload，可回查）。
const (
	gateModeHuman     = "human"
	gateModeStandard  = "standard"
	gateModeVerdict   = "verdict"
	gateModeDowngrade = "downgraded"
)

// GateRequestInput 是发起第二路评审的入参（POST /prs/{id}/gate/requests）。
type GateRequestInput struct {
	VerifierAgentID string
	Reason          string
}

// GateVerdictInput 是 Verifier 回写结论的入参。
type GateVerdictInput struct {
	Verdict string // domain.GateVerdict*
	Finding string // domain.GateFinding*，空按 none
	Reason  string
}

// RequestGateReview 由实现方（或人）在 PR 上发起第二路评审请求。
// Verifier 不是调用方可选项：请求必须绑定到项目配置的 project.verifier_agent_id，
// 且实现 agent 与 Verifier 的 harness 都需已配置并互不相同（ADR-019 决策 2 的
// "异构第二视角"在写入侧的可验证形式）。调用方显式传入的 verifier_agent_id 只做
// 一致性核对，不匹配即拒。
// 幂等：同 PR 同 head 的 pending 请求重复发起返回既有行；head 已推进则旧请求置
// stale、开新请求（结论绑定 head_sha，防止"评审旧提交、合并新提交"）。
func (s *Service) RequestGateReview(ctx context.Context, sub authz.Subject, prID string, in GateRequestInput) (sqlc.GateReviewRequest, bool, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.GateReviewRequest{}, false, err
	}
	if err := s.authorize(ctx, sub, authz.VerbGateRequest, "pr", prID); err != nil {
		return sqlc.GateReviewRequest{}, false, err
	}
	var (
		out     sqlc.GateReviewRequest
		replayd bool
	)
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		out, replayd, err = s.requestGateReviewTx(ctx, tx, q, wsID, sub, prID, in)
		return err
	})
	return out, replayd, err
}

// requestGateReviewTx 是第二路评审请求的事务体（RequestGateReview 与 MISON-43 的
// daemon pr.created 自动触发、进 review 补发共用同一颗核心）。调用方必须已处于该
// workspace 的 wsTx 事务内（链锁已持有）；本函数自己按 prID 取行锁——同事务重入
// FOR UPDATE 不阻塞。
func (s *Service) requestGateReviewTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string,
	sub authz.Subject, prID string, in GateRequestInput,
) (sqlc.GateReviewRequest, bool, error) {
	pr, err := q.GetPRRefForUpdate(ctx, sqlc.GetPRRefForUpdateParams{WorkspaceID: wsID, ID: prID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.GateReviewRequest{}, false, errNotFound("pr", prID)
		}
		return sqlc.GateReviewRequest{}, false, newError(httpStatusInternal, "get_pr", err.Error())
	}
	if pr.Merged {
		return sqlc.GateReviewRequest{}, false, errConflict("pr_already_merged", "已合并的 PR 不再发起评审请求")
	}
	if pr.RunID == nil {
		return sqlc.GateReviewRequest{}, false, errConflict("pr_unbound", "PR 没有归属 run，无法发起评审请求").withDetails("pr_id", pr.ID)
	}
	run, err := s.lockRunTx(ctx, q, wsID, *pr.RunID)
	if err != nil {
		return sqlc.GateReviewRequest{}, false, err
	}
	if err := guardRun(ctx, q, wsID, sub, run); err != nil {
		return sqlc.GateReviewRequest{}, false, err
	}
	// 产出必须先通过证据门进待评审——第二路评审的对象是"带证据的产出"。
	// MISON-43 的自动触发正是靠这条既有边界：pr.created 早于 run.done 时不硬发，
	// 置 gate_request_due 在 run 进 review 的事务里补发（见 fireDueGateRequestsTx）。
	if run.State != domain.RunReview {
		return sqlc.GateReviewRequest{}, false, errConflict("not_in_review", "run 需先进入待评审再发起第二路评审").
			withDetails("state", run.State, "run_id", run.ID)
	}
	// 实现方核验：agent 只能给自己的 run 开请求；人不受限。
	if sub.ActorType == string(domain.ActorAgent) && sub.ActorID != run.AgentID {
		return sqlc.GateReviewRequest{}, false, errForbidden("not_implementer", "只有该 run 的实现 agent 可以发起第二路评审请求")
	}
	// Verifier 绑定（Verifier 返修 P1-3）：取项目配置的 Verifier，不接受调用方
	// 自带任意 agent——否则实现方总能"指派"一个不会真评审的同伙。
	verifierID, verr := s.projectVerifierFor(ctx, q, wsID, run.IssueID)
	if verr != nil {
		return sqlc.GateReviewRequest{}, false, verr
	}
	if want := strings.TrimSpace(in.VerifierAgentID); want != "" && want != verifierID {
		return sqlc.GateReviewRequest{}, false, errInvalid("verifier_mismatch", "verifier_agent_id 必须是项目配置的 Verifier，不能由调用方指定").
			withDetails("project_verifier", verifierID)
	}
	// 同源盲区防线（ADR-019 决策 2）：Verifier 既不能是发起的 agent 自己，
	// 也不能是该产出的实现 agent（人代开时同样拦）。
	if sub.ActorType == string(domain.ActorAgent) && sub.ActorID == verifierID {
		return sqlc.GateReviewRequest{}, false, errInvalid("self_verification", "Verifier 不能是实现 agent 自己（ADR-019：异构第二视角）")
	}
	if verifierID == run.AgentID {
		return sqlc.GateReviewRequest{}, false, errInvalid("self_verification", "Verifier 不能是该产出自己的实现 agent")
	}
	verifier, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: verifierID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.GateReviewRequest{}, false, errNotFound("agent", verifierID)
		}
		return sqlc.GateReviewRequest{}, false, newError(httpStatusInternal, "get_agent", err.Error())
	}
	// harness 异构核验（Verifier 返修 P1-3）：两边 harness 都必须是已知配置值且
	// 互不相同——空配置不能算"证明过异构"（fail closed）。这里核的是配置层身份；
	// 运行期 daemon 实际选型漂移的核验属后续 issue。
	runAgent, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: run.AgentID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.GateReviewRequest{}, false, errNotFound("agent", run.AgentID)
		}
		return sqlc.GateReviewRequest{}, false, newError(httpStatusInternal, "get_agent", err.Error())
	}
	if derefStr(verifier.Harness) == "" || derefStr(runAgent.Harness) == "" {
		return sqlc.GateReviewRequest{}, false, errConflict("verifier_harness_unverified",
			"实现 agent 或 Verifier 未配置 harness，无法证明异构评审；先在项目配置里补齐")
	}
	if derefStr(verifier.Harness) == derefStr(runAgent.Harness) {
		return sqlc.GateReviewRequest{}, false, errInvalid("verifier_same_harness", "Verifier 与实现 agent 同 harness，不构成第二视角").
			withDetails("implementer_harness", derefStr(runAgent.Harness), "verifier_harness", derefStr(verifier.Harness))
	}
	if pending, perr := q.GetPendingGateRequest(ctx, sqlc.GetPendingGateRequestParams{
		WorkspaceID: wsID, PrID: pr.ID,
	}); perr == nil {
		// 幂等重放只在「同一个 head + 同一个现行 Verifier」上成立：项目换绑 Verifier
		// 后旧请求要作废（独立评审 F-3），否则换绑不生效，旧 Verifier 的迟到结论
		// 还能替新 head 满足门。
		if pending.HeadSha == pr.HeadSha && pending.VerifierAgentID == verifierID {
			return pending, true, nil // 幂等重放：同 PR 同 head 不重复建请求
		}
		if err := q.MarkGateRequestStale(ctx, sqlc.MarkGateRequestStaleParams{
			WorkspaceID: wsID, ID: pending.ID,
		}); err != nil {
			return sqlc.GateReviewRequest{}, false, newError(httpStatusInternal, "stale_gate_request", err.Error())
		}
	} else if !errors.Is(perr, pgx.ErrNoRows) {
		return sqlc.GateReviewRequest{}, false, newError(httpStatusInternal, "get_gate_request", perr.Error())
	}
	categories := gateCategoriesOf(pr)
	req, err := q.CreateGateRequest(ctx, sqlc.CreateGateRequestParams{
		ID: ids.New(), WorkspaceID: wsID, PrID: pr.ID,
		RunID: run.ID, IssueID: run.IssueID,
		RequesterType: sub.ActorType, RequesterID: sub.ActorID,
		VerifierAgentID: verifierID, HeadSha: pr.HeadSha,
		Categories: gateJSON(categories),
		Reason:     strings.TrimSpace(in.Reason), RequestedAt: s.now(),
	})
	if err != nil {
		if isUniqueViolation(err) {
			// 与并发重放赛跑（对方在同一事务窗口里先插了 pending）。PostgreSQL 里
			// 语句报错即让事务进入 aborted，后续语句一律 25P02，所以这里不能再查
			// 既有行（二轮 P3-A：那段「拿既有 pending 返回」是不可达的死代码，
			// 实测 `current transaction is aborted`）。方向仍是 fail closed：
			// 返回 409，由调用方重放请求，重放会走上面的既有 pending 幂等分支。
			return sqlc.GateReviewRequest{}, false, errConflict("gate_request_exists", "该 PR 已有待处理的评审请求，请重试").
				withDetails("pr_id", pr.ID, "head_sha", pr.HeadSha)
		}
		return sqlc.GateReviewRequest{}, false, newError(httpStatusInternal, "create_gate_request", err.Error())
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditGateRequested, "gate_request", req.ID, run.ID, req.Reason,
		map[string]any{
			"pr_id": pr.ID, "pr_number": pr.Number, "head_sha": req.HeadSha,
			"gate_class": gateClassOrDefault(pr.GateClass), "categories": categories,
			"verifier_agent_id": verifierID,
		}); err != nil {
		return sqlc.GateReviewRequest{}, false, err
	}
	if err := s.gateCommentTx(ctx, tx, q, wsID, sub, req.IssueID, gateRequestTrace(pr, req, categories)); err != nil {
		return sqlc.GateReviewRequest{}, false, err
	}
	return req, false, nil
}

// projectVerifierFor 取产出所属项目配置的 Verifier agent id。issue 无项目、项目未配、
// 或配置行拿不到都算 verifier_not_configured（fail closed）：关键路径的第二路评审
// 必须有预先声明的独立评审人，不接受临场指派。
func (s *Service) projectVerifierFor(ctx context.Context, q *sqlc.Queries, wsID, issueID string) (string, error) {
	notConfigured := errConflict("verifier_not_configured",
		"项目未配置 Verifier（project.verifier_agent_id），关键路径评审无法发起")
	if issueID == "" {
		return "", notConfigured
	}
	iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: issueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", notConfigured
		}
		return "", newError(httpStatusInternal, "get_issue", err.Error())
	}
	projectID := derefStr(iss.ProjectID)
	if projectID == "" {
		return "", notConfigured
	}
	proj, err := q.GetProject(ctx, sqlc.GetProjectParams{WorkspaceID: wsID, ID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", notConfigured
		}
		return "", newError(httpStatusInternal, "get_project", err.Error())
	}
	verifierID := derefStr(proj.VerifierAgentID)
	if verifierID == "" {
		return "", notConfigured
	}
	return verifierID, nil
}

// isVerifierNotConfigured 判定 projectVerifierFor 的错误是否为「未配置/配置行读不到」
// （verifier_not_configured，fail closed 的业务冲突），区别于真正的内部错
// （get_issue / get_project 非 ErrNoRows 故障——那该 500 重试，不得并入换绑 409）。
func isVerifierNotConfigured(err error) bool {
	var se *Error
	return errors.As(err, &se) && se.Code == "verifier_not_configured"
}

// RecordGateVerdict 由被指派的 Verifier agent 回写第二路结论：
// 「可合并 / 修后可合并 / 不可合并」+ 最高发现级别 + 理由。结论与请求的 head_sha 绑定，
// 同时回流三处：请求行（服务端状态）、原 issue 评论与 issue_context 决策（留痕）、
// 事件脊柱（审计与回放时间线）。
// Verifier 返修 P1-5：打回类结论（merge_after_fixes / not_mergeable）在服务端直接
// 把 run 退回 queued 并落返工上下文——实现 agent 从自己的队列接活，不经过人转告。
func (s *Service) RecordGateVerdict(ctx context.Context, sub authz.Subject, requestID string, in GateVerdictInput) (sqlc.GateReviewRequest, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.GateReviewRequest{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbGateVerdict, "gate_request", requestID); err != nil {
		return sqlc.GateReviewRequest{}, err
	}
	if !domain.ValidGateVerdict(in.Verdict) {
		return sqlc.GateReviewRequest{}, errInvalid("gate_verdict_invalid",
			"verdict 只能是 mergeable|merge_after_fixes|not_mergeable")
	}
	finding := strings.TrimSpace(in.Finding)
	if finding == "" {
		finding = domain.GateFindingNone
	}
	if !domain.ValidGateFinding(finding) {
		return sqlc.GateReviewRequest{}, errInvalid("gate_finding_invalid", "finding 只能是 none|P0|P1|P2|P3")
	}
	// ADR-019 决策 5：P0/P1 清零仍是合并前置——带阻断级发现的「可合并」写入侧即拒。
	if in.Verdict == domain.GateVerdictMergeable && domain.BlocksMerge(finding) {
		return sqlc.GateReviewRequest{}, errInvalid("p0_p1_open", "存在 P0/P1 发现时不能给出「可合并」结论")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return sqlc.GateReviewRequest{}, errInvalid("reason_required", "评审结论必须附理由（打回要能指导返工）")
	}
	var out sqlc.GateReviewRequest
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		// 锁序与合并/请求路径一致：pr → run → gate_request。先无锁探一次拿归属 pr，
		// 锁完 pr/run 后再 FOR UPDATE 重读——反向锁序会与并发合并死锁。
		probe, err := q.GetGateRequest(ctx, sqlc.GetGateRequestParams{WorkspaceID: wsID, ID: requestID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("gate_request", requestID)
			}
			return newError(httpStatusInternal, "get_gate_request", err.Error())
		}
		pr, err := q.GetPRRefForUpdate(ctx, sqlc.GetPRRefForUpdateParams{WorkspaceID: wsID, ID: probe.PrID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("pr", probe.PrID)
			}
			return newError(httpStatusInternal, "get_pr", err.Error())
		}
		var run sqlc.Run
		haveRun := false
		if pr.RunID != nil {
			run, err = s.lockRunTx(ctx, q, wsID, *pr.RunID)
			if err != nil {
				return err
			}
			if err := guardRun(ctx, q, wsID, sub, run); err != nil {
				return err
			}
			haveRun = true
		}
		req, err := q.GetGateRequestForUpdate(ctx, sqlc.GetGateRequestForUpdateParams{WorkspaceID: wsID, ID: requestID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("gate_request", requestID)
			}
			return newError(httpStatusInternal, "get_gate_request", err.Error())
		}
		// 结论只能由被指派的 Verifier agent 提交（矩阵已限 agent actor，这里收身份）。
		if req.RequesterType == string(domain.ActorAgent) && req.RequesterID == sub.ActorID {
			return errForbidden("self_verification", "实现方不能给自己的请求下结论")
		}
		if sub.ActorID != req.VerifierAgentID {
			return errForbidden("not_designated_verifier", "只有被指派的 Verifier agent 可以回写该请求")
		}
		// 换绑即撤销（独立评审 F-3）：上面的比对用的是请求行里的旧值，只看它的话，人把
		// 项目 Verifier 换掉之后，被撤的 agent 仍能凭旧 pending 行交结论满足门（含
		// mergeable），撤销就成了摆设。这里再核一次项目现行配置，不符即拒。
		if cur, verr := s.projectVerifierFor(ctx, q, wsID, req.IssueID); verr != nil {
			return verr
		} else if cur != req.VerifierAgentID {
			return errForbidden("gate_verifier_rebounded",
				"该请求绑定的 Verifier 已不是项目现行配置，结论不予采信，请按现行 Verifier 重新发起").
				withDetails("project_verifier", cur, "request_verifier", req.VerifierAgentID)
		}
		if req.State != "pending" {
			return errConflict("gate_request_not_pending", "该评审请求已有结局或被作废").
				withDetails("state", req.State)
		}
		now := s.now()
		updated, err := q.SetGateRequestVerdict(ctx, sqlc.SetGateRequestVerdictParams{
			WorkspaceID: wsID, ID: req.ID, State: in.Verdict,
			Finding: &finding, Reason: reason, DecidedAt: &now,
		})
		if err != nil {
			return newError(httpStatusInternal, "set_gate_verdict", err.Error())
		}
		if err := s.recordGateVerdictContextTx(ctx, tx, q, wsID, sub, req, updated.State, finding, reason); err != nil {
			return err
		}
		// 打回类结论 → 服务端自动返工派发（见函数注释）。业务拒绝记进审计可见，
		// 500 类故障直接反滚整笔结论（宁可 Verifier 重提，不可"结论有、返工无"）。
		reworkNote := "not_required"
		if in.Verdict != domain.GateVerdictMergeable {
			if !haveRun {
				reworkNote = "skipped:pr_unbound"
			} else if run.State != domain.RunReview {
				reworkNote = "skipped:state_" + run.State
			} else if note, derr := s.dispatchGateRework(ctx, tx, q, wsID, sub, run, req, reason); derr != nil {
				return derr
			} else {
				reworkNote = note
			}
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, auditGateVerdict, "gate_request", updated.ID, req.RunID, reason,
			map[string]any{
				"verdict": updated.State, "finding": finding, "head_sha": updated.HeadSha,
				"pr_id": updated.PrID, "requester_agent_id": updated.RequesterID,
				"rework_dispatch": reworkNote,
			}); err != nil {
			return err
		}
		if err := s.gateCommentTx(ctx, tx, q, wsID, sub, req.IssueID, gateVerdictTrace(updated, finding, reworkNote)); err != nil {
			return err
		}
		out = updated
		return nil
	})
	return out, err
}

// dispatchGateRework 把被验收门打回的 run 退回 queued 并落返工上下文
// （镜像 ReviewRun 的 reject 主体，评审人记 Verifier）。返回给审计的状态串。
func (s *Service) dispatchGateRework(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	run sqlc.Run, req sqlc.GateReviewRequest, reason string) (string, error) {
	headSHA := derefStr(run.EvidenceHeadSha)
	res, err := s.applyRunTransition(ctx, tx, q, wsID, sub, run, TransitionInput{
		To: domain.RunQueued, Reason: reason, Retryable: true, GateRejectAuthorized: true,
	})
	if err != nil {
		var se *Error
		if errors.As(err, &se) && se.Status < httpStatusInternal {
			// 业务拒绝（如 attempt 超限落 blocked 的路径之外还有 guard 拒绝）：
			// 结论仍成立，失败必须显形——审计 payload + 日志，不静默吞。
			s.logf("gate: 自动返工派发被拒 run=%s err=%v", run.ID, err)
			return "failed:" + se.Code, nil
		}
		return "", err
	}
	if res.rejected != nil {
		s.logf("gate: 自动返工迁移被拒 run=%s code=%s", run.ID, res.rejected.Code)
		return "failed:" + res.rejected.Code, nil
	}
	if _, err := q.CreateReviewDecision(ctx, sqlc.CreateReviewDecisionParams{
		ID: ids.New(), WorkspaceID: wsID, RunID: run.ID, ReviewerID: sub.ActorID,
		Decision: "reject", Reason: reason, HeadSha: headSHA,
		CiRef: optStr(evidenceCIRef(run)),
		// MISON-49：同 ReviewRun 口径——服务时钟落 decided_at，attempt 记被打回的那一轮。
		DecidedAt: s.now().UTC().Truncate(time.Microsecond),
		Attempt:   run.Attempt,
	}); err != nil {
		return "", newError(httpStatusInternal, "review_decision", err.Error())
	}
	if err := s.recordReworkTx(ctx, tx, q, wsID, sub, run.IssueID, "gate", reason, ContextRework{
		RunID: run.ID, Attempt: int(run.Attempt) + 1, Source: "gate",
		Reason: reason, HeadSHA: headSHA,
	}); err != nil {
		return "", err
	}
	if err := s.notifyRunTx(ctx, q, wsID, sub, run, domain.NotifyRejected, reason); err != nil {
		return "", err
	}
	return "queued", nil
}

// GateStatus 是某 PR 验收门状态快照（CLI/Web/实现方自查）。
type GateStatus struct {
	PRID       string                   `json:"pr_id"`
	GateClass  string                   `json:"gate_class"`
	Categories []string                 `json:"categories"`
	Requests   []sqlc.GateReviewRequest `json:"requests"`
}

func (s *Service) GetGateStatus(ctx context.Context, sub authz.Subject, prID string) (GateStatus, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return GateStatus{}, err
	}
	if err := s.authorize(ctx, sub, "read", "pr", prID); err != nil {
		return GateStatus{}, err
	}
	pr, err := s.q().GetPRRef(ctx, sqlc.GetPRRefParams{WorkspaceID: wsID, ID: prID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return GateStatus{}, errNotFound("pr", prID)
		}
		return GateStatus{}, newError(httpStatusInternal, "get_pr", err.Error())
	}
	if pr.RunID != nil {
		if run, rerr := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: *pr.RunID}); rerr == nil {
			if gerr := guardRun(ctx, s.q(), wsID, sub, run); gerr != nil {
				return GateStatus{}, gerr
			}
		}
	}
	rows, err := s.q().ListGateRequestsByPR(ctx, sqlc.ListGateRequestsByPRParams{WorkspaceID: wsID, PrID: pr.ID})
	if err != nil {
		return GateStatus{}, newError(httpStatusInternal, "list_gate_requests", err.Error())
	}
	return GateStatus{
		PRID: pr.ID, GateClass: gateClassOrDefault(pr.GateClass),
		Categories: gateCategoriesOf(pr), Requests: rows,
	}, nil
}

// classifyPRGateAtRegister 在 PR 登记/更新时向 VCS 取变更清单，按 CriticalPathCatalog
// 落判定快照。拿不到清单不是"免检"，是 unknown（合并门按 critical fail closed）——
// 判定失败要能被看见：原因进返回值（调用方写进 pr.create 审计）与日志。
// 快照写不进库就以真实原因失败返回（独立自查 F4）：登记与分级快照同成同败，调用方拿到
// 的是 `gate_class_snapshot`，不是下一条语句那个不相干的 500。
// Verifier 返修 P1-1 的两条口径：
//   - 走 ChangeFilesProvider（含 rename 旧路径），不是只看新路径的 DiffProvider——
//     `git mv internal/authz/gate.go internal/whatever/x.go` 只读新路径会判成 standard；
//   - 清单被截断（GitLab changes overflow / Gitee 分页触顶）时按 unknown fail closed，
//     巨型 diff 恰恰是最该盯的情形；
//   - 清单为空同样按 unknown（二轮 P2-A）：`Complete=true, Paths=[]` 是托管侧自报的
//     完整，没有任何文件被核对过，判 standard 就是 fail open。
func (s *Service) classifyPRGateAtRegister(ctx context.Context, q *sqlc.Queries, wsID string, repo sqlc.Repo, pr sqlc.PrRef) (class string, categories []string, note string, err error) {
	class = domain.GateClassUnknown
	if !repo.EvidenceTrusted {
		// MISON-45：未受信 repo（agent 在 PR 登记时自建、未经管理员核验）的 host
		// 不是可信分级 oracle——不再向它取变更清单，直接 unknown fail closed
		// （合并门按 critical 口径处理）。假 host 把清单说成"只改了非关键文件"
		// 也换不来 standard。
		note = "repo_untrusted"
	} else if s.vcs == nil {
		note = "vcs_unassembled"
	} else if dp, ok := s.vcs.(vcs.ChangeFilesProvider); !ok {
		note = "host_changefiles_unsupported"
	} else {
		ref, rerr := s.vcsRefFor(ctx, q, repo)
		if rerr != nil {
			note = "repo_ref_unresolved"
		} else if changes, derr := dp.MergeRequestChangeFiles(ctx, ref, pr.Number); derr != nil {
			note = "diff_fetch_failed"
			s.logf("gate: PR 变更清单取回失败，按 unknown 分级 fail closed pr=%s err=%v", pr.ID, derr)
		} else if !changes.Complete {
			note = "diff_incomplete"
			s.logf("gate: PR 变更清单被截断（overflow/分页触顶），按 unknown 分级 fail closed pr=%s", pr.ID)
		} else if len(changes.Paths) == 0 {
			// Verifier 二轮 P2-A：托管侧返回 200 但清单为空（字段改名、版本差异、未认证
			// 返回空对象）时，`Complete=true` 是它自己声明的，不是我们核过的。空清单进
			// ClassGateFromPaths 会得到 standard，等于把「不知道改了什么」当成「没改关键
			// 文件」——分级门就此 fail open。这里按 unknown fail closed，与截断同一条路。
			note = "empty_changefiles"
			s.logf("gate: PR 变更清单为空但被声明完整，按 unknown 分级 fail closed pr=%s", pr.ID)
		} else {
			class, categories = domain.ClassGateFromPaths(changes.Paths)
		}
	}
	classifiedAt := s.now()
	if werr := q.SetPRGateClass(ctx, sqlc.SetPRGateClassParams{
		WorkspaceID: wsID, ID: pr.ID, GateClass: &class,
		GateCategories: gateJSON(categories), GateClassifiedAt: &classifiedAt,
	}); werr != nil {
		// 快照写失败要如实冒泡（独立自查 F4）。注：在 PostgreSQL 里语句级报错会让整个
		// 事务进入 aborted 状态，后续语句一律失败，所以旧写法"只记日志继续"并不会真的
		// 留下"head 已推进、分级还是旧值"的组合——它真正的毛病是把真实原因吞掉，让调用
		// 方拿到一个不相干的错误码（下一条语句的 500），排查时看不出是分级快照写挂了。
		// 现在直接以 gate_class_snapshot 失败返回，登记与快照同成同败的意图也写在签名上。
		s.logf("gate: 分级快照落库失败，反滚 PR 登记 pr=%s err=%v", pr.ID, werr)
		return "", nil, "", newError(httpStatusInternal, "gate_class_snapshot", werr.Error())
	}
	return class, categories, note, nil
}

// evaluateGateForAgentMerge 是 agent 自合并前的验收门判定（mergePRTx 调用，
// 此时 pr/run 已锁、状态与证据一致性已过）。返回 gateMode；拒绝即 409。
func (s *Service) evaluateGateForAgentMerge(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	pr sqlc.PrRef, run sqlc.Run, reason string) (string, error) {
	if gateClassOrDefault(pr.GateClass) == domain.GateClassStandard {
		return gateModeStandard, nil
	}
	// critical / unknown：找该 PR 的请求历史（requested_at 降序）。
	rows, err := q.ListGateRequestsByPR(ctx, sqlc.ListGateRequestsByPRParams{WorkspaceID: wsID, PrID: pr.ID})
	if err != nil {
		return "", newError(httpStatusInternal, "list_gate_requests", err.Error())
	}
	var pending *sqlc.GateReviewRequest
	// 旧 head 的「可合并」结论只记标志、不立刻返回：本 PR 之后的 head 可能已经另开了
	// pending 请求（返修后 head 推进会让旧 pending 作废并重新登记），若在这里直接返回，
	// 新 head 的降级窗口永远走不到——60 分钟逃生门对「评审通过后又推了修复提交、
	// Verifier 从此失联」的 PR 直接失效，而这恰恰是最需要它的情形。
	staleMergeable := false
	// 同 head 的「可合并」结论，但项目现行 Verifier 已经换人/清空（二轮 P3-B）。
	// 也先记标志：没有可用 pending 时才拒绝，避免把另一条合法的降级路径提前顶掉。
	var (
		reboundedMergeable bool
		reboundSeen        sqlc.GateReviewRequest
	)
	for i := range rows {
		r := rows[i]
		if r.State == "pending" {
			if pending == nil {
				pending = &rows[i]
			}
			continue
		}
		switch r.State {
		case domain.GateVerdictMergeable:
			if r.HeadSha != pr.HeadSha {
				staleMergeable = true
				continue
			}
			// 换绑即撤销对「已记录的结论」同样生效（独立评审 F-3 的收口处）：人在评审
			// 期间把项目 Verifier 换掉，旧那位的「可合并」就不再是现行配置授权的结论。
			// 未配置（查不到现行配置）按不信任处理；但真正的内部错必须冒泡（MISON-50
			// P3-4，与下面 pending 分支同口径）：get_issue / get_project 的非 ErrNoRows
			// 故障若被并入「换绑」报 409，gate_verifier_rebounded 会把可重试的 5xx
			// 带偏成排障方向。查得到且不一致才走换绑撤销。
			cur, verr := s.projectVerifierFor(ctx, q, wsID, r.IssueID)
			if verr != nil {
				if !isVerifierNotConfigured(verr) {
					return "", verr
				}
				reboundedMergeable = true
				reboundSeen = r
				continue
			}
			if cur != r.VerifierAgentID {
				reboundedMergeable = true
				reboundSeen = r
				continue
			}
			return gateModeVerdict, nil
		case domain.GateVerdictMergeAfterFixes, domain.GateVerdictNotMergeable:
			if r.HeadSha != pr.HeadSha {
				continue // 针对旧 head 的历史结论不阻断修复后的新请求
			}
			return "", errConflict("gate_verdict_blocked", "第二路评审未通过，不能进终态").
				withDetails("verdict", r.State, "finding", derefStr(r.Finding))
		case "downgraded":
			// 降级留痕同样绑定 head（Verifier 返修 P1-2 同源问题）：旧 head 降级过
			// 不能替新 head 免评审；同 head 的重试合并才幂等重入。
			if r.HeadSha != pr.HeadSha {
				continue
			}
			return gateModeDowngrade, nil
		}
	}
	if pending != nil {
		// Verifier 返修 P1-2：降级窗口属于登记时的 head。pending 绑的 head 与 PR
		// 当前 head 不一致（绕过 RegisterPR 的陈旧行兜底）→ 旧窗口作废，必须对新
		// head 重开请求、重新计时。绝不复用旧 requested_at 给新 head 降级。
		if pending.HeadSha != pr.HeadSha {
			return "", errConflict("gate_request_stale",
				"待处理的评审请求绑定的是旧 head，新 head 需重新发起 gate 请求").
				withDetails("request_head_sha", pending.HeadSha, "pr_head_sha", pr.HeadSha)
		}
		// 换绑即撤销（独立评审 F-3）：人把项目 Verifier 换掉（或清空）后，旧 Verifier
		// 名下的 pending 请求不能再当降级依据——降级留痕要写的是「被谁晾了」，
		// 挂在一个已不被项目信任的 agent 上等于用撤销掉的资格免评审。
		if cur, verr := s.projectVerifierFor(ctx, q, wsID, pending.IssueID); verr != nil {
			return "", verr
		} else if cur != pending.VerifierAgentID {
			return "", errConflict("gate_verifier_rebounded",
				"待处理请求绑定的 Verifier 已不是项目现行配置，需按现行 Verifier 重新发起").
				withDetails("project_verifier", cur, "request_verifier", pending.VerifierAgentID)
		}
		elapsed := s.now().Sub(pending.RequestedAt)
		if elapsed < s.gateWindow {
			return "", errConflict("gate_pending", "关键路径 PR 等待 Verifier 结论中，降级窗口未到").
				withDetails("requested_at", pending.RequestedAt.UTC().Format(time.RFC3339),
					"remaining_seconds", int64((s.gateWindow-elapsed)/time.Second))
		}
		// 逃生门：降级合并 + 留痕（请求置 downgraded、返工单、PR 评论入队、issue 评论）。
		return s.applyGateDowngrade(ctx, tx, q, wsID, sub, pr, run, pending, elapsed, reason)
	}
	if reboundedMergeable {
		// 「可合并」是真评过的，但授权主体已被换绑撤销——按现行配置重评，不走降级。
		return "", errConflict("gate_verifier_rebounded",
			"给出「可合并」结论的 Verifier 已不是项目现行配置，需按现行 Verifier 重新评审").
			withDetails("pr_head_sha", pr.HeadSha, "request_verifier", reboundSeen.VerifierAgentID)
	}
	if staleMergeable {
		// 没有可用 pending 时，旧 head 的「可合并」结论仍要说清为什么不算数。
		return "", errConflict("gate_verdict_stale", "「可合并」结论对应旧 head，需修复后重新评审").
			withDetails("pr_head_sha", pr.HeadSha)
	}
	// "未评审就合并"的正向防线：没有请求就没有降级计时，任何 agent 合并都被拒。
	return "", errConflict("gate_verdict_missing",
		"关键路径 PR 未经第二路评审，不能由实现 agent 直接合并（先发起 gate 评审请求）").
		withDetails("gate_class", gateClassOrDefault(pr.GateClass), "pr_id", pr.ID)
}

// applyGateDowngrade 落 ADR-019 决策 3 要求的全部痕迹，并把返工单挂回 Verifier。
func (s *Service) applyGateDowngrade(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	pr sqlc.PrRef, run sqlc.Run, req *sqlc.GateReviewRequest, elapsed time.Duration, reason string) (string, error) {
	minutes := int64(elapsed / time.Minute)
	iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: run.IssueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errNotFound("issue", run.IssueID)
		}
		return "", newError(httpStatusInternal, "get_issue", err.Error())
	}
	// 1) 返工 issue：把缺口挂回去（ADR-019 决策 3），指派给被晾的 Verifier agent。
	reworkDesc := fmt.Sprintf(
		"由验收门降级自动开单（ADR-019）。关键路径 PR !%d（head %s）在 Verifier 超 %d 分钟无结论后由实现方降级合并，"+
			"按「未经独立评审 + 已跑证据」口径留痕，需要补一次独立评审。\n\n"+
			"- 原 issue: #%d %s\n- run: %s\n- 评审请求: %s（发起于 %s）\n- 合并理由: %s\n\n"+
			"处置：补评审；有问题按返工/修复跟进，评审完关单。",
		pr.Number, pr.HeadSha, minutes, iss.Number, iss.Title, run.ID, req.ID,
		req.RequestedAt.UTC().Format(time.RFC3339), gateOrFallback(reason, "（未填）"))
	rework, err := s.createIssueInTx(ctx, tx, q, wsID, sub, CreateIssueInput{
		ProjectID:   derefStr(iss.ProjectID),
		Title:       fmt.Sprintf("返工：关键路径 PR !%d 未经独立评审降级合并，需补 Verifier 评审", pr.Number),
		Description: reworkDesc,
		Status:      "todo",
		Priority:    derefStr(iss.Priority),
		Assignee:    AssigneeInput{Type: "agent", ID: req.VerifierAgentID},
		Source:      "autopilot",
	}, "todo", iss.CiMode, "autopilot")
	if err != nil {
		return "", err
	}
	// 2) 托管侧 PR 评论（Verifier 返修 P2-4）：不再在合并事务里同步外呼——
	//    VCS merge 失败回滚后评论会留下"已合并"的假留痕。改为同事务落 gate_pr_delivery
	//    投递行，合并事务提交成功后由投递循环发送；失败退避重试、触顶 failed 留痕。
	prBody := fmt.Sprintf(
		"[SuperADE] 未经独立评审 + 已跑证据（验收门降级合并，ADR-019）。关键路径变更等待 Verifier 结论超 %d 分钟，"+
			"实现方按逃生门合并；返工单 #%d 已自动创建，补评审后关闭。head_sha=%s。", minutes, rework.Number, pr.HeadSha)
	if err := q.InsertGateDelivery(ctx, sqlc.InsertGateDeliveryParams{
		ID: ids.New(), WorkspaceID: wsID, GateRequestID: req.ID, PrID: pr.ID, Body: prBody,
	}); err != nil {
		return "", newError(httpStatusInternal, "queue_gate_delivery", err.Error())
	}
	// 3) 请求置 downgraded（计时与返工单指回）。
	downgradedAt := s.now()
	updated, err := q.SetGateRequestDowngraded(ctx, sqlc.SetGateRequestDowngradedParams{
		WorkspaceID: wsID, ID: req.ID, DowngradedAt: &downgradedAt,
		ReworkIssueID: &rework.ID,
		Reason:        fmt.Sprintf("超 %d 分钟无结论，降级合并；返工单 #%d", minutes, rework.Number),
	})
	if err != nil {
		return "", newError(httpStatusInternal, "downgrade_gate_request", err.Error())
	}
	// 4) 原 issue 评论留痕（降级在协作面可见，不只是库里一行）。
	trace := fmt.Sprintf(
		"验收门降级合并（ADR-019）：关键路径 PR !%d 等待第二路评审 %d 分钟无结论，实现方已合并，标注「未经独立评审 + 已跑证据」。"+
			"返工单 #%d 已自动创建指派 Verifier；托管侧 PR 评论已入投递队列（异步送达，失败会重试并留痕）。",
		pr.Number, minutes, rework.Number)
	if err := s.gateCommentTx(ctx, tx, q, wsID, sub, req.IssueID, trace); err != nil {
		return "", err
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditGateDowngrade, "gate_request", updated.ID, run.ID, reason,
		map[string]any{
			"pr_id": pr.ID, "pr_number": pr.Number, "head_sha": pr.HeadSha,
			"request_id": req.ID, "waited_minutes": minutes,
			"rework_issue_id": rework.ID, "rework_issue_number": rework.Number,
			"verifier_agent_id": req.VerifierAgentID, "pr_comment": "queued",
			"evidence": map[string]any{
				"head_sha_verified": pr.HeadShaVerified,
				"verified_by":       derefStr(run.EvidenceVerifiedBy),
			},
		}); err != nil {
		return "", err
	}
	return gateModeDowngrade, nil
}

// 降级 PR 留痕的投递预算：5 次尝试、指数退避封顶 2h；"host 不支持评论"这类
// 配置性问题不烧重试预算（长 hold 等修复），与 feishu_outbound 的 Hold 口径一致。
const (
	gateDeliveryMaxAttempts = 5
	gateDeliveryHoldSecs    = 600
	gateDeliveryStaleGrace  = 10 * time.Minute
)

// DrainGatePRDeliveries 执行一轮降级 PR 留痕的认领与发送（事务外；导出给测试
// 确定性驱动，返回本轮结算行数）。发送失败绝不反滚已提交的合并——留痕晚到
// 好于留痕说谎；attempts 触顶落 failed，last_error 可查。
func (s *Service) DrainGatePRDeliveries(ctx context.Context, limit int) (int, error) {
	if s.vcs == nil {
		return 0, nil // VCS 未装配：行留在库里等装配（不清算，不烧预算）
	}
	q := s.q()
	if _, err := q.ReclaimStaleGateDelivery(ctx, int32(gateDeliveryStaleGrace/time.Second)); err != nil {
		return 0, newError(httpStatusInternal, "gate_delivery_reclaim", err.Error())
	}
	wsIDs, err := q.ListDueGateDeliveryWorkspaces(ctx)
	if err != nil {
		return 0, newError(httpStatusInternal, "gate_delivery_list_ws", err.Error())
	}
	if limit <= 0 {
		limit = 20
	}
	settled := 0
	for _, wsID := range wsIDs {
		rows, err := q.ClaimGateDeliveryBatch(ctx, sqlc.ClaimGateDeliveryBatchParams{
			WorkspaceID: wsID, BatchLimit: int32(limit),
		})
		if err != nil {
			s.logf("gate-delivery: claim ws=%s err=%v", wsID, err)
			continue
		}
		for _, row := range rows {
			if s.deliverGatePRComment(ctx, q, row) {
				settled++
			}
		}
	}
	return settled, nil
}

// deliverGatePRComment 发送单条留痕评论并结算状态；返回是否已出结果
// （sent/failed 为 true，仍留在队列的重试为 false）。
func (s *Service) deliverGatePRComment(ctx context.Context, q *sqlc.Queries, row sqlc.GatePrDelivery) bool {
	commenter, ok := s.vcs.(vcs.MergeRequestCommenter)
	if !ok {
		// host 整体不支持评论：长 hold 等配置/版本升级，不烧 5 次预算。
		if _, err := q.DeferGateDelivery(ctx, sqlc.DeferGateDeliveryParams{
			ID: row.ID, MaxAttempts: gateDeliveryMaxAttempts * 1000,
			BackoffSecs: gateDeliveryHoldSecs, LastError: strPtr("host_comment_unsupported"),
		}); err != nil {
			s.logf("gate-delivery: defer id=%s err=%v", row.ID, err)
		}
		return false
	}
	pr, err := q.GetPRRef(ctx, sqlc.GetPRRefParams{WorkspaceID: row.WorkspaceID, ID: row.PrID})
	if err != nil {
		s.settleGateDeliveryFail(ctx, q, row, truncateErr(err))
		return true
	}
	repo, err := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: pr.WorkspaceID, ID: pr.RepoID})
	if err != nil {
		s.settleGateDeliveryFail(ctx, q, row, truncateErr(err))
		return true
	}
	ref, err := s.vcsRefFor(ctx, q, repo)
	if err != nil {
		s.settleGateDeliveryFail(ctx, q, row, truncateErr(err))
		return true
	}
	if cerr := commenter.CommentMergeRequest(ctx, ref, pr.Number, row.Body); cerr != nil {
		backoff := gateDeliveryBackoff(row.Attempts)
		if _, err := q.DeferGateDelivery(ctx, sqlc.DeferGateDeliveryParams{
			ID: row.ID, MaxAttempts: gateDeliveryMaxAttempts,
			BackoffSecs: backoff, LastError: strPtr(truncateErr(cerr)),
		}); err != nil {
			s.logf("gate-delivery: defer id=%s err=%v", row.ID, err)
		}
		s.logf("gate-delivery: PR 评论发送失败（退避重试）id=%s pr=%s attempts=%d err=%v",
			row.ID, pr.ID, row.Attempts, cerr)
		return false
	}
	tag, err := q.MarkGateDeliverySent(ctx, row.ID)
	if err != nil {
		s.logf("gate-delivery: 结算 sent 失败 id=%s err=%v", row.ID, err)
		return false
	}
	if tag.RowsAffected() == 0 {
		// 结算语句带 `state='inflight'` 条件：0 行说明发送期间该行已被回收重投
		// （超过 inflight 宽限）。本次评论确实发出去了，按 outbox 的「至少一次」口径
		// 视为完成，不再重发；重复留痕无害，静默掩盖竞态才有害，所以留日志。
		s.logf("gate-delivery: 行已被回收重投，本次按至少一次口径结算 id=%s pr=%s", row.ID, pr.ID)
	}
	return true
}

// settleGateDeliveryFail 用于不可恢复的解析类失败（PR/仓库行都没了，重试无意义）：
// max_attempts=0 让本轮 defer 直接落 failed 终态，last_error 留原因。
func (s *Service) settleGateDeliveryFail(ctx context.Context, q *sqlc.Queries, row sqlc.GatePrDelivery, reason string) {
	if _, err := q.DeferGateDelivery(ctx, sqlc.DeferGateDeliveryParams{
		ID: row.ID, MaxAttempts: 0, BackoffSecs: gateDeliveryHoldSecs, LastError: strPtr(reason),
	}); err != nil {
		// 连失败留痕都写不进，只剩日志这一条通道——必须大声。
		s.logf("gate-delivery: 失败结算写入失败 id=%s reason=%s err=%v", row.ID, reason, err)
	}
}

// gateDeliveryBackoff 指数退避 30s*2^(n-1)，封顶 2h（与 SPEC 的有界重试口径一致）。
func gateDeliveryBackoff(attempts int32) int32 {
	secs := int64(30) << min(int(attempts-1), 12)
	if secs > 7200 {
		secs = 7200
	}
	return int32(secs)
}

// RunGateDeliveryLoop 随进程 ctx 收尾的周期投递（cmd/server 装载，同 feishu sender）。
func (s *Service) RunGateDeliveryLoop(ctx context.Context, poll time.Duration) {
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.DrainGatePRDeliveries(ctx, 20); err != nil {
				s.logf("gate-delivery: pump: %v", err)
			}
		}
	}
}

func truncateErr(err error) string {
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

// recordGateVerdictContextTx 把 Verifier 结论作为服务端权威决策写进 issue_context。
// source=gate 进 ctxServerOnlySources：agent/成员的 PATCH 不能伪造这条标签。
func (s *Service) recordGateVerdictContextTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	req sqlc.GateReviewRequest, verdict, finding, reason string) error {
	if req.IssueID == "" {
		return nil
	}
	now := s.now().UTC().Format(time.RFC3339)
	text := fmt.Sprintf("第二路评审结论：%s（最高发现 %s，head %s）：%s",
		verdict, finding, shortSHA(req.HeadSha), reason)
	return s.applyContextEditTx(ctx, tx, q, wsID, sub, req.IssueID, "gate", reason, func(st *IssueContextState) {
		ctxAddDecision(st, ContextDecision{
			Text: text, Source: "gate", UserID: sub.ActorID, RunID: req.RunID, At: now,
		})
	})
}

// gateCommentTx 在既有事务内给 issue 写一条留痕评论（走底层 insert，不触发 mentions
// 唤醒——验收门留痕不是新活指派；返工单才是跟进载体）。
func (s *Service) gateCommentTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	issueID, content string) error {
	if issueID == "" {
		return nil // 无归属 issue（异常形状）：审计仍在，评论跳过但可观测
	}
	if _, err := q.CreateComment(ctx, sqlc.CreateCommentParams{
		ID: ids.New(), WorkspaceID: wsID, IssueID: issueID,
		AuthorType: sub.ActorType, AuthorID: sub.ActorID,
		Content: content, Source: "manual", Intent: nil, Mentions: []byte("[]"),
	}); err != nil {
		return newError(httpStatusInternal, "gate_comment", err.Error())
	}
	return nil
}

// gateRequestTrace / gateVerdictTrace 是回流 issue 的两类留痕文案。
func gateRequestTrace(pr sqlc.PrRef, req sqlc.GateReviewRequest, categories []string) string {
	return fmt.Sprintf("发起第二路评审（ADR-019 关键路径）：PR !%d，head %s，命中类别 [%s]，指派 Verifier agent %s。60 分钟无结论则允许降级合并并自动开返工单。",
		pr.Number, shortSHA(req.HeadSha), strings.Join(categories, ","), req.VerifierAgentID)
}

func gateVerdictTrace(req sqlc.GateReviewRequest, finding, reworkNote string) string {
	label := map[string]string{
		domain.GateVerdictMergeable:       "可合并",
		domain.GateVerdictMergeAfterFixes: "修后可合并",
		domain.GateVerdictNotMergeable:    "不可合并",
	}[req.State]
	if label == "" {
		label = req.State
	}
	suffix := ""
	switch reworkNote {
	case "queued":
		suffix = " 已自动把 run 退回队列并登记返工要求，实现 agent 将从队列接活（无需人工转告）。"
	case "not_required":
	default:
		if reworkNote != "" {
			suffix = "（返工派发：" + reworkNote + "）"
		}
	}
	return fmt.Sprintf("第二路评审结论：%s（最高发现 %s，head %s）。%s%s", label, finding, shortSHA(req.HeadSha), req.Reason, suffix)
}

// gateCategoriesOf 读 pr_ref 快照 JSONB；坏值按空处理（分类快照不是安全边界，
// 最终判定在合并门重读请求历史）。
func gateCategoriesOf(pr sqlc.PrRef) []string {
	var out []string
	if len(pr.GateCategories) > 0 {
		_ = json.Unmarshal(pr.GateCategories, &out)
	}
	return out
}

func gateClassOrDefault(p *string) string {
	if v := derefStr(p); v != "" {
		return v
	}
	return domain.GateClassUnknown
}

func gateJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return []byte("[]")
	}
	return b
}

func gateOrFallback(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
