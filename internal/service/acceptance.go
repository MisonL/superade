package service

// MISON-39（ADR-019）：验收门分级的服务层编排——关键路径 PR 的第二路评审请求、
// Verifier 结论回流、60 分钟降级留痕与自动返工单。纯判定目录在
// internal/domain/acceptance.go，这里只做「取数 → 判定 → 同事务留痕」的编排。
//
// 口径（ADR-019 决策 1~5）：
//   - standard：证据门（MISON-11 的 head_sha/CI 核验）齐备后实现 agent 可自合并；
//   - critical（含 unknown，fail closed）：合并前必须有被指派 Verifier 对该 head 的
//     「可合并」结论；merge_after_fixes / not_mergeable / 无结论一律阻断终态；
//   - 降级：请求超 60 分钟无结论允许实现 agent 合并，但同事务必须落四件留痕——
//     请求置 downgraded、原 issue 系统评论、托管侧 PR 评论（尽力而为，失败如实记录
//     不静默）、自动创建返工 issue（指派给 Verifier，缺口挂回去）；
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
	verifierID := strings.TrimSpace(in.VerifierAgentID)
	if verifierID == "" {
		return sqlc.GateReviewRequest{}, false, errInvalid("verifier_required", "第二路评审需要指派 verifier_agent_id")
	}
	var (
		out     sqlc.GateReviewRequest
		replayd bool
	)
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		pr, err := q.GetPRRefForUpdate(ctx, sqlc.GetPRRefForUpdateParams{WorkspaceID: wsID, ID: prID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("pr", prID)
			}
			return newError(httpStatusInternal, "get_pr", err.Error())
		}
		if pr.Merged {
			return errConflict("pr_already_merged", "已合并的 PR 不再发起评审请求")
		}
		if pr.RunID == nil {
			return errConflict("pr_unbound", "PR 没有归属 run，无法发起评审请求").withDetails("pr_id", pr.ID)
		}
		run, err := s.lockRunTx(ctx, q, wsID, *pr.RunID)
		if err != nil {
			return err
		}
		if err := guardRun(ctx, q, wsID, sub, run); err != nil {
			return err
		}
		// 产出必须先通过证据门进待评审——第二路评审的对象是"带证据的产出"。
		if run.State != domain.RunReview {
			return errConflict("not_in_review", "run 需先进入待评审再发起第二路评审").
				withDetails("state", run.State, "run_id", run.ID)
		}
		// 实现方核验：agent 只能给自己的 run 开请求；人不受限。
		if sub.ActorType == string(domain.ActorAgent) && sub.ActorID != run.AgentID {
			return errForbidden("not_implementer", "只有该 run 的实现 agent 可以发起第二路评审请求")
		}
		// 同源盲区防线（ADR-019 决策 2）：Verifier 既不能是发起的 agent 自己，
		// 也不能是该产出的实现 agent（人代开时同样拦）。
		if sub.ActorType == string(domain.ActorAgent) && sub.ActorID == verifierID {
			return errInvalid("self_verification", "Verifier 不能是实现 agent 自己（ADR-019：异构第二视角）")
		}
		if verifierID == run.AgentID {
			return errInvalid("self_verification", "Verifier 不能是该产出自己的实现 agent")
		}
		if _, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: verifierID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("agent", verifierID)
			}
			return newError(httpStatusInternal, "get_agent", err.Error())
		}
		if pending, perr := q.GetPendingGateRequest(ctx, sqlc.GetPendingGateRequestParams{
			WorkspaceID: wsID, PrID: pr.ID,
		}); perr == nil {
			if pending.HeadSha == pr.HeadSha {
				out = pending // 幂等重放：同 PR 同 head 不重复建请求
				replayd = true
				return nil
			}
			if err := q.MarkGateRequestStale(ctx, sqlc.MarkGateRequestStaleParams{
				WorkspaceID: wsID, ID: pending.ID,
			}); err != nil {
				return newError(httpStatusInternal, "stale_gate_request", err.Error())
			}
		} else if !errors.Is(perr, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "get_gate_request", perr.Error())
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
				// 与并发重放赛跑：拿既有 pending 返回。
				if again, aerr := q.GetPendingGateRequest(ctx, sqlc.GetPendingGateRequestParams{
					WorkspaceID: wsID, PrID: pr.ID,
				}); aerr == nil && again.HeadSha == pr.HeadSha {
					out = again
					replayd = true
					return nil
				}
				return errConflict("gate_request_exists", "该 PR 已有待处理的评审请求")
			}
			return newError(httpStatusInternal, "create_gate_request", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, auditGateRequested, "gate_request", req.ID, run.ID, req.Reason,
			map[string]any{
				"pr_id": pr.ID, "pr_number": pr.Number, "head_sha": req.HeadSha,
				"gate_class": gateClassOrDefault(pr.GateClass), "categories": categories,
				"verifier_agent_id": verifierID,
			}); err != nil {
			return err
		}
		if err := s.gateCommentTx(ctx, tx, q, wsID, sub, req.IssueID, gateRequestTrace(pr, req, categories)); err != nil {
			return err
		}
		out = req
		return nil
	})
	return out, replayd, err
}

// RecordGateVerdict 由被指派的 Verifier agent 回写第二路结论：
// 「可合并 / 修后可合并 / 不可合并」+ 最高发现级别 + 理由。结论与请求的 head_sha 绑定，
// 同时回流三处：请求行（服务端状态）、原 issue 评论与 issue_context 决策（留痕）、
// 事件脊柱（审计与回放时间线）。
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
		if _, err := s.appendAudit(ctx, tx, wsID, sub, auditGateVerdict, "gate_request", updated.ID, req.RunID, reason,
			map[string]any{
				"verdict": updated.State, "finding": finding, "head_sha": updated.HeadSha,
				"pr_id": updated.PrID, "requester_agent_id": updated.RequesterID,
			}); err != nil {
			return err
		}
		if err := s.gateCommentTx(ctx, tx, q, wsID, sub, req.IssueID, gateVerdictTrace(updated, finding)); err != nil {
			return err
		}
		out = updated
		return nil
	})
	return out, err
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
func (s *Service) classifyPRGateAtRegister(ctx context.Context, q *sqlc.Queries, wsID string, repo sqlc.Repo, pr sqlc.PrRef) (class string, categories []string, note string) {
	class = domain.GateClassUnknown
	if s.vcs == nil {
		note = "vcs_unassembled"
	} else if dp, ok := s.vcs.(vcs.DiffProvider); !ok {
		note = "host_diff_unsupported"
	} else {
		ref, rerr := s.vcsRefFor(ctx, q, repo)
		if rerr != nil {
			note = "repo_ref_unresolved"
		} else if files, derr := dp.MergeRequestDiff(ctx, ref, pr.Number); derr != nil {
			note = "diff_fetch_failed"
			s.logf("gate: PR diff 取回失败，按 unknown 分级 fail closed pr=%s err=%v", pr.ID, derr)
		} else {
			paths := make([]string, 0, len(files))
			for _, f := range files {
				paths = append(paths, f.Path)
			}
			class, categories = domain.ClassGateFromPaths(paths)
		}
	}
	classifiedAt := s.now()
	if err := q.SetPRGateClass(ctx, sqlc.SetPRGateClassParams{
		WorkspaceID: wsID, ID: pr.ID, GateClass: &class,
		GateCategories: gateJSON(categories), GateClassifiedAt: &classifiedAt,
	}); err != nil {
		// 快照落库失败不反滚 PR 登记（登记本身已审计）；合并门会把缺快照当 unknown。
		s.logf("gate: 分级快照落库失败 pr=%s err=%v", pr.ID, err)
	}
	return class, categories, note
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
			if r.HeadSha == pr.HeadSha {
				return gateModeVerdict, nil
			}
			return "", errConflict("gate_verdict_stale", "「可合并」结论对应旧 head，需修复后重新评审").
				withDetails("verdict_head_sha", r.HeadSha, "pr_head_sha", pr.HeadSha)
		case domain.GateVerdictMergeAfterFixes, domain.GateVerdictNotMergeable:
			if r.HeadSha != pr.HeadSha {
				continue // 针对旧 head 的历史结论不阻断修复后的新请求
			}
			return "", errConflict("gate_verdict_blocked", "第二路评审未通过，不能进终态").
				withDetails("verdict", r.State, "finding", derefStr(r.Finding))
		case "downgraded":
			// 已降级过一次（例如下载中断后重试合并）：留痕已在链上，允许幂等重入。
			return gateModeDowngrade, nil
		}
	}
	if pending != nil {
		elapsed := s.now().Sub(pending.RequestedAt)
		if elapsed < s.gateWindow {
			return "", errConflict("gate_pending", "关键路径 PR 等待 Verifier 结论中，降级窗口未到").
				withDetails("requested_at", pending.RequestedAt.UTC().Format(time.RFC3339),
					"remaining_seconds", int64((s.gateWindow-elapsed)/time.Second))
		}
		// 逃生门：降级合并 + 留痕（请求置 downgraded、返工单、PR 评论、issue 评论）。
		return s.applyGateDowngrade(ctx, tx, q, wsID, sub, pr, run, pending, elapsed, reason)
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
	// 2) 托管侧 PR 评论：尽力而为；失败如实记进审计 payload，不静默、也不反滚合并。
	prComment := s.postGatePRComment(ctx, q, pr, fmt.Sprintf(
		"[SuperADE] 未经独立评审 + 已跑证据（验收门降级合并，ADR-019）。关键路径变更等待 Verifier 结论超 %d 分钟，"+
			"实现方按逃生门合并；返工单 #%d 已自动创建，补评审后关闭。head_sha=%s。", minutes, rework.Number, pr.HeadSha))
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
			"返工单 #%d 已自动创建指派 Verifier；托管侧 PR 评论状态：%s。",
		pr.Number, minutes, rework.Number, prComment)
	if err := s.gateCommentTx(ctx, tx, q, wsID, sub, req.IssueID, trace); err != nil {
		return "", err
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditGateDowngrade, "gate_request", updated.ID, run.ID, reason,
		map[string]any{
			"pr_id": pr.ID, "pr_number": pr.Number, "head_sha": pr.HeadSha,
			"request_id": req.ID, "waited_minutes": minutes,
			"rework_issue_id": rework.ID, "rework_issue_number": rework.Number,
			"verifier_agent_id": req.VerifierAgentID, "pr_comment": prComment,
			"evidence": map[string]any{
				"head_sha_verified": pr.HeadShaVerified,
				"verified_by":       derefStr(run.EvidenceVerifiedBy),
			},
		}); err != nil {
		return "", err
	}
	return gateModeDowngrade, nil
}

// postGatePRComment 尽力向托管侧 PR 写降级说明评论；返回可入审计的状态串。
func (s *Service) postGatePRComment(ctx context.Context, q *sqlc.Queries, pr sqlc.PrRef, body string) string {
	if s.vcs == nil {
		return "skipped:vcs_unassembled"
	}
	c, ok := s.vcs.(vcs.MergeRequestCommenter)
	if !ok {
		return "skipped:host_comment_unsupported"
	}
	repo, err := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: pr.WorkspaceID, ID: pr.RepoID})
	if err != nil {
		s.logf("gate: PR 评论取仓库失败 pr=%s err=%v", pr.ID, err)
		return "failed:repo_unresolved"
	}
	ref, rerr := s.vcsRefFor(ctx, q, repo)
	if rerr != nil {
		return "failed:repo_ref_unresolved"
	}
	if cerr := c.CommentMergeRequest(ctx, ref, pr.Number, body); cerr != nil {
		s.logf("gate: PR 降级评论失败（不阻断合并，已记审计）pr=%s err=%v", pr.ID, cerr)
		return "failed:vcs_error"
	}
	return "ok"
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

func gateVerdictTrace(req sqlc.GateReviewRequest, finding string) string {
	label := map[string]string{
		domain.GateVerdictMergeable:       "可合并",
		domain.GateVerdictMergeAfterFixes: "修后可合并",
		domain.GateVerdictNotMergeable:    "不可合并",
	}[req.State]
	if label == "" {
		label = req.State
	}
	return fmt.Sprintf("第二路评审结论：%s（最高发现 %s，head %s）。%s", label, finding, shortSHA(req.HeadSha), req.Reason)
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
