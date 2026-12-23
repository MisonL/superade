package identity

import (
	"context"
	"errors"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/tenancy"
)

// Principal 是已通过签名校验的调用主体（用户或 agent），带每请求回源的角色信息。
// 注意：角色永远以 membership 表现值为准，不信任 token 内嵌快照。
type Principal struct {
	ActorType   string // user | agent
	ActorID     string
	Email       string
	Name        string
	Memberships []MembershipView
	// Workspace 为请求选定的 workspace；agent 恒为其归属空间。
	WorkspaceID   string
	WorkspaceSlug string
	Role          string
}

// Subject 把 Principal 转成 authz.Subject（Gate 唯一入口的输入）。
func (p *Principal) Subject() authz.Subject {
	return authz.Subject{
		ActorType:    p.ActorType,
		ActorID:      p.ActorID,
		WorkspaceID:  p.WorkspaceID,
		IsAdmin:      p.Role == "admin" || p.Role == "owner",
		IsOwner:      p.Role == "owner",
		ExplicitRole: p.Role,
	}
}

// ActorInfo 服务层二次防线用。
func (p *Principal) ActorInfo() ActorInfo {
	return ActorInfo{ID: p.ActorID, IsOwner: p.Role == "owner", IsAdmin: p.Role == "admin" || p.Role == "owner"}
}

// ErrAgentGone agent 已删除/禁用，其 token 立即失效。
var ErrAgentGone = errors.New("identity: agent not found or deleted")

// ResolveUser 据 user id 装载 Principal（不含 workspace 选择）。
func (s *Service) ResolveUser(ctx context.Context, userID string) (*Principal, error) {
	u, err := s.q.GetUser(ctx, userID)
	if err != nil {
		return nil, ErrInvalidCredentials
	}
	m, err := s.Memberships(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &Principal{
		ActorType: "user", ActorID: u.ID, Email: u.Email, Name: u.Name,
		Memberships: m,
	}, nil
}

// ResolveAgent 据 agent id + workspace 装载 Principal，并复核 agent 未被软删。
func (s *Service) ResolveAgent(ctx context.Context, agentID, workspaceID string) (*Principal, error) {
	a, err := s.q.GetAgentInWorkspace(ctx, sqlc.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID})
	if err != nil {
		return nil, ErrAgentGone
	}
	return &Principal{
		ActorType: "agent", ActorID: a.ID, Name: a.Name,
		WorkspaceID: workspaceID,
	}, nil
}

// ErrWorkspaceChoice 多空间用户未显式指定 workspace。
var ErrWorkspaceChoice = errors.New("identity: multiple workspaces, set X-Workspace-ID")

// SelectWorkspace 确定请求的 workspace 作用域：
//   - 显式请求（header/path）：必须在成员关系内，否则 ErrNoMembership（跨租户读取的入口拒绝点）；
//   - 未显式：恰好一个成员关系则自动选用；零个或多个分别报无成员/需选择。
func (p *Principal) SelectWorkspace(requested string) error {
	if p.ActorType == "agent" {
		if requested != "" && requested != p.WorkspaceID {
			return ErrNoMembership
		}
		p.Role = "member" // agent 恒为 member 基线，可达范围由 reach policy 收紧
		return nil
	}
	if requested != "" {
		for _, m := range p.Memberships {
			if m.WorkspaceID == requested {
				p.WorkspaceID, p.Role = m.WorkspaceID, m.Role
				return nil
			}
		}
		return ErrNoMembership
	}
	switch len(p.Memberships) {
	case 1:
		p.WorkspaceID, p.Role = p.Memberships[0].WorkspaceID, p.Memberships[0].Role
		return nil
	case 0:
		return ErrNoMembership
	default:
		return ErrWorkspaceChoice
	}
}

// InWorkspace 判断主体是否属于指定 workspace（handler 对路径带 id 的端点使用）。
func (p *Principal) InWorkspace(workspaceID string) bool {
	if p.ActorType == "agent" {
		return p.WorkspaceID == workspaceID
	}
	for _, m := range p.Memberships {
		if m.WorkspaceID == workspaceID {
			p.WorkspaceID, p.Role = workspaceID, m.Role
			return true
		}
	}
	return false
}

// ScopeCtx 把已确定的 workspace 注入 ctx（tenancy 强制过滤的前置条件）。
func ScopeCtx(ctx context.Context, p *Principal) (context.Context, error) {
	if p.WorkspaceID == "" {
		return ctx, tenancy.ErrNoWorkspace
	}
	return tenancy.WithWorkspace(ctx, p.WorkspaceID), nil
}

// RequireWorkspaceCtx 直接对 ctx 检查作用域存在（store 层调用的入口守卫）。
func RequireWorkspaceCtx(ctx context.Context) (string, error) {
	return tenancy.Workspace(ctx)
}
