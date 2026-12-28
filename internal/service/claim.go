package service

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// ClaimResult 是认领结果：daemon 需要 lease_epoch 才能在后续写入里通过 fencing。
type ClaimResult struct {
	Run   sqlc.Run
	Lease sqlc.Lease
}

// ClaimRun 认领 queued 的 run：迁移 queued->claimed 并建/抢租约（同一事务）。
// 同 agent 同 issue 已有其它占用态 run 时拒绝，保证串行不变量在认领这一步也不被绕过。
func (s *Service) ClaimRun(ctx context.Context, sub authz.Subject, runID, runtimeID string, ttlSeconds int32) (ClaimResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return ClaimResult{}, err
	}
	if err := s.authorize(ctx, sub, "update", "run", runID); err != nil {
		return ClaimResult{}, err
	}
	ttl := s.leaseTTL
	if ttlSeconds > 0 {
		ttl = time.Duration(ttlSeconds) * time.Second
		if ttl > maxLeaseTTL {
			ttl = maxLeaseTTL
		}
	}

	var res ClaimResult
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
		// MISON-47：REST 认领与 WS 认领（DaemonClaim）共用同一道归属门——
		// agent 只能认领自己名下的 run。可见 ≠ 可认领：guardRun 只判项目可见性，
		// 没有这条时任何 agent 都能从公开项目的 run 列表接管别人的执行。
		if err := requireAgentOwnsRun(sub, run); err != nil {
			return err
		}
		if err := domain.Guard(domain.GuardInput{
			From: run.State, To: domain.RunClaimed, ActorType: domain.ActorType(sub.ActorType),
			Attempt: int(run.Attempt), MaxAttempts: int(run.MaxAttempts),
		}); err != nil {
			return illegalTransition(run.State, domain.RunClaimed, "illegal_transition", err.Error())
		}
		if runtimeID != "" {
			if _, err := q.GetRuntime(ctx, sqlc.GetRuntimeParams{WorkspaceID: wsID, ID: runtimeID}); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("runtime", runtimeID)
				}
				return newError(httpStatusInternal, "get_runtime", err.Error())
			}
		}
		// 串行不变量：认领时同 agent 在同 issue 上不能有别的占用态 run。
		active, err := q.GetActiveRunByAgentIssue(ctx, sqlc.GetActiveRunByAgentIssueParams{
			WorkspaceID: wsID, AgentID: run.AgentID, IssueID: run.IssueID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "get_active_run", err.Error())
		}
		if err == nil && active.ID != run.ID && domain.Occupied(active.State) {
			return errConflict("agent_issue_busy", "该 agent 在此 issue 上已有占用中的 run").
				withDetails("busy_run_id", active.ID, "state", active.State)
		}

		updated, err := q.TransitionRunState(ctx, sqlc.TransitionRunStateParams{
			WorkspaceID: wsID, ID: run.ID, State: run.State, State_2: domain.RunClaimed,
			RuntimeID: optStr(runtimeID),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errConflict("state_changed", "run 状态已被并发修改，请重试")
		}
		if err != nil {
			return newError(httpStatusInternal, "claim_run", err.Error())
		}
		s.metrics.ObserveRunTransition(run.State, domain.RunClaimed)
		lease, err := s.acquireLeaseWithTTL(ctx, tx, wsID, updated, runtimeID, ttl)
		if err != nil {
			return err
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"run.claim", "run", updated.ID, updated.ID, "",
			map[string]any{
				"from": run.State, "to": updated.State,
				"lease_epoch": lease.Epoch, "runtime_id": derefStr(lease.RuntimeID),
			}); err != nil {
			return err
		}
		// MISON-11：每次认领确保该 run 有独立工作副本（worktree/分支带 run 标识）。
		// 已有 active unit 复用（blocked 续跑/中断续跑），否则新建；同事务写 unit.create 审计。
		unitID, err := s.ensureUnitForClaim(ctx, tx, q, wsID, sub, updated)
		if err != nil {
			return err
		}
		if unitID != nil {
			updated.UnitID = unitID
		}
		res = ClaimResult{Run: updated, Lease: lease}
		return nil
	})
	return res, err
}

// LeaseOf 读当前租约（无租约返回零值 + pgx.ErrNoRows，由调用方决定如何呈现）。
func (s *Service) LeaseOf(ctx context.Context, runID string) (sqlc.Lease, error) {
	return s.q().GetLease(ctx, runID)
}

// ListRunEvents 读 run 转录（run_event 不入哈希链，SPEC-P1-02 §8）。
func (s *Service) ListRunEvents(ctx context.Context, sub authz.Subject, runID string, limit, offset int32) ([]sqlc.RunEvent, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if _, err := s.GetRun(ctx, sub, runID); err != nil {
		return nil, err
	}
	rows, err := s.q().ListRunEvents(ctx, sqlc.ListRunEventsParams{
		WorkspaceID: wsID, RunID: runID, Limit: clampLimit(limit), Offset: offset,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_run_events", err.Error())
	}
	return rows, nil
}

// GetRun 读 run（带租户过滤）。
func (s *Service) GetRun(ctx context.Context, sub authz.Subject, id string) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	if err := s.authorize(ctx, sub, "read", "run", id); err != nil {
		return sqlc.Run{}, err
	}
	run, err := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Run{}, errNotFound("run", id)
		}
		return sqlc.Run{}, newError(httpStatusInternal, "get_run", err.Error())
	}
	// MISON-14：私有项目下别人名下的 run 对非成员按不存在处理；
	// 执行 agent 读自己的 run 不受限（见 project_access.go 可见性模型）。
	if err := guardRun(ctx, s.q(), wsID, sub, run); err != nil {
		return sqlc.Run{}, err
	}
	return run, nil
}

// ListRunsInput 是列 run 的过滤条件。
type ListRunsInput struct {
	IssueID    string
	AgentID    string
	OnlyActive bool
	Limit      int32
	Offset     int32
}

// ListRuns 列 run。
func (s *Service) ListRuns(ctx context.Context, sub authz.Subject, in ListRunsInput) ([]sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "run", ""); err != nil {
		return nil, err
	}
	only := in.OnlyActive
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	var agentSelf *string
	if sub.ActorType == "agent" {
		agentSelf = strPtr(sub.ActorID)
	}
	rows, err := s.q().ListRuns(ctx, sqlc.ListRunsParams{
		WorkspaceID: wsID, Limit: clampLimit(in.Limit), Offset: in.Offset,
		IssueID: optStr(in.IssueID), AgentID: optStr(in.AgentID), OnlyActive: &only,
		AgentSelfID: agentSelf, ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_runs", err.Error())
	}
	return rows, nil
}

// ListReviewDecisions 列某 run 的评审留痕。
func (s *Service) ListReviewDecisions(ctx context.Context, sub authz.Subject, runID string) ([]sqlc.ReviewDecision, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if _, err := s.GetRun(ctx, sub, runID); err != nil {
		return nil, err
	}
	rows, err := s.q().ListReviewDecisionsByRun(ctx, sqlc.ListReviewDecisionsByRunParams{
		WorkspaceID: wsID, RunID: runID,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_review_decisions", err.Error())
	}
	return rows, nil
}
