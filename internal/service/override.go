// Package service 是业务用例编排层（SPEC-P1-04 §三骨架）。当前包含 M4-C 的
// human_override：证据核验的人工旁路，仅 workspace admin/owner（项目锁定决策），
// 且强制写审计链（SPEC-P1-03 §4/§6）。状态机推进本身由 M4-E 接线到这里。
package service

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/tenancy"
)

// ErrNotFound 对象不存在（或不在本租户，等价不可见）。
var ErrNotFound = errors.New("service: not found")

// ErrInvalidInput 请求参数不合法（handler 映射 400）。
var ErrInvalidInput = errors.New("service: invalid input")

// OverrideService 提供 human_override 用例。
type OverrideService struct {
	pool  *pgxpool.Pool
	q     *sqlc.Queries
	gate  authz.Gate
	chain *audit.Appender
	// ctxSink 把 override 结论落到 issue_context（MISON-22）。未接线时不阻断旁路
	// （override 是止损通道），但会 WARN 一条：那等于 Must#13 少一个写入方，属装配缺失。
	ctxSink IssueContextSink
}

// IssueContextSink 是 human_override 的上下文回写口，由 *Service 实现
// （两者同包，方法不导出，避免变成对外可实现的旁路）。
type IssueContextSink interface {
	recordOverrideTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
		issueID, runID, reason, headSHA string) error
}

// SetIssueContextSink 接线上下文回写（cmd/server 在领域服务建好后调用一次）。
func (o *OverrideService) SetIssueContextSink(sink IssueContextSink) { o.ctxSink = sink }

func NewOverride(pool *pgxpool.Pool, gate authz.Gate, chain *audit.Appender) (*OverrideService, error) {
	if pool == nil || gate == nil || chain == nil {
		return nil, errors.New("service: incomplete override dependencies")
	}
	return &OverrideService{pool: pool, q: sqlc.New(pool), gate: gate, chain: chain}, nil
}

type OverrideInput struct {
	RunID  string
	Reason string
	// HeadSHA 可选：管理员声明其人工核验过的 commit。
	HeadSHA string
}

type OverrideResult struct {
	RunID      string `json:"run_id"`
	VerifiedBy string `json:"evidence_verified_by"`
	Seq        int64  `json:"audit_seq"`
}

// HumanOverride 判定（Gate 唯一入口）→ CAS 更新 run → 同事务 append 审计事件。
// 幂等：对已是 human_override 的 run 再次调用等价成功（reason 变化会追加新事件）。
func (o *OverrideService) HumanOverride(ctx context.Context, s authz.Subject, in OverrideInput) (*OverrideResult, error) {
	wsID, err := tenancy.Workspace(ctx)
	if err != nil {
		return nil, err
	}
	if s.WorkspaceID != "" && s.WorkspaceID != wsID {
		return nil, authz.ErrDenied
	}
	dec, err := o.gate.Decide(ctx, s, authz.Action{
		Verb: authz.VerbOverride, ObjectType: "run", ObjectID: in.RunID, WorkspaceID: wsID,
	})
	if err != nil {
		return nil, err
	}
	if !dec.Allowed {
		return nil, authz.ErrDenied
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return nil, ErrInvalidInput
	}

	var out *OverrideResult
	err = o.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: in.RunID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		var headSHA *string
		if in.HeadSHA != "" {
			headSHA = &in.HeadSHA
		}
		updated, err := q.SetRunEvidenceOverride(ctx, sqlc.SetRunEvidenceOverrideParams{
			WorkspaceID: wsID, ID: in.RunID, EvidenceHeadSha: headSHA,
		})
		if err != nil {
			return err
		}
		ev, err := o.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: wsID,
			ActorType:   s.ActorType, ActorID: s.ActorID,
			Verb: "run.human_override", ObjectType: "run", ObjectID: run.ID,
			RunID:  run.ID,
			Reason: reason,
			Payload: map[string]string{
				"previous_verified_by": derefStr(run.EvidenceVerifiedBy),
				"new_verified_by":      derefStr(updated.EvidenceVerifiedBy),
				"head_sha":             derefStr(updated.EvidenceHeadSha),
			},
		})
		if err != nil {
			return err
		}
		// MISON-22：override 是"人已确认"的结论，与审计同事务写进 issue_context，
		// 后续返工/续跑的 run 才继承得到这条旁路。未接线时不阻断旁路（override 是
		// 止损通道），但那等于 Must#13 少一个写入方，属于装配缺失——必须喊出来。
		if o.ctxSink == nil {
			observability.Logger(ctx).Warn("service: human_override 未接 issue_context 回写，"+
				"这条人已确认的结论不会进入后续 run 的上下文（检查 cmd/server 的 SetIssueContextSink 装配）",
				"run_id", run.ID, "issue_id", run.IssueID)
		} else if err := o.ctxSink.recordOverrideTx(ctx, tx, q, wsID, s, run.IssueID, run.ID,
			reason, derefStr(updated.EvidenceHeadSha)); err != nil {
			return err
		}
		out = &OverrideResult{RunID: run.ID, VerifiedBy: derefStr(updated.EvidenceVerifiedBy), Seq: ev.Seq}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReachDecide 是 agent 可达范围的唯一求值入口（SPEC-P1-03 §9；run.prepare 与各端点共用）。
// user/system 主体由 workspace 成员资格与 Gate 控制；此函数专治 agent 越权：
// 无 agent_reach_policy 授权行 = 一切外部资源不可达。
func ReachDecide(ctx context.Context, q *sqlc.Queries, s authz.Subject, kind, resourceID string) (authz.Decision, error) {
	if s.ActorType != "agent" {
		return authz.Decision{Allowed: true, Reason: "non-agent subject: membership gate applies"}, nil
	}
	rows, err := authz.LoadReachPolicies(ctx, q, s.WorkspaceID, s.ActorID)
	if err != nil {
		return authz.Decision{}, err
	}
	switch kind {
	case "repo":
		return authz.ReachRepo(rows, resourceID)
	case "secret":
		return authz.ReachEnvScope(rows, "secrets")
	case "command":
		return authz.ReachCommand(rows, resourceID)
	default:
		return authz.Decision{}, errors.New("service: unknown reach kind " + kind)
	}
}

func (o *OverrideService) inTx(ctx context.Context, fn func(tx pgx.Tx, q *sqlc.Queries) error) error {
	tx, err := o.pool.Begin(ctx)
	if err != nil {
		return err
	}
	if err := fn(tx, sqlc.New(tx)); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
