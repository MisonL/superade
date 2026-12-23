package identity

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/store/sqlc"
)

// IssueAgentToken 为 agent 签发受限访问令牌（SPEC-P1-03 §1：agent token 走同一 Authorizer，
// done/merge/review 会被拒）。仅 workspace owner/admin 的 user 主体可调用（handler 已判 Gate）。
//
// P1a 决策：令牌无状态（TTL 上限 30 天，默认 24h），吊销路径 = 软删 agent
// （ResolveAgent 每次请求复核 agent 存在）；长期设备凭据属 daemon 的 runtime_secret（M4-D）。
func (s *Service) IssueAgentToken(ctx context.Context, actor ActorInfo, workspaceID, agentID string, ttl time.Duration) (string, time.Time, error) {
	if ttl <= 0 || ttl > AgentTokenMax {
		ttl = AgentTokenDefault
	}
	a, err := s.q.GetAgentInWorkspace(ctx, sqlc.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", time.Time{}, ErrNoMembership
		}
		return "", time.Time{}, err
	}
	exp := time.Now().Add(ttl)
	token, err := s.i.Issue(a.ID, TypAgent, workspaceID, ttl)
	if err != nil {
		return "", time.Time{}, err
	}
	err = s.ensureTx(ctx, func(tx pgx.Tx, _ *sqlc.Queries) error {
		_, aerr := s.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: workspaceID, ActorType: "user", ActorID: actor.ID,
			Verb: "agent.token_issue", ObjectType: "agent", ObjectID: a.ID,
			Reason: "ttl=" + ttl.String(),
		})
		return aerr
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return token, exp, nil
}
