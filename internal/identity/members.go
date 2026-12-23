package identity

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/store/sqlc"
)

// MemberView 是成员列表项。
type MemberView struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Name   string `json:"name"`
	Role   string `json:"role"`
}

// ActorInfo 携带服务层二次校验所需的主体信息（handler 已过 Gate，这里是纵深防御）。
type ActorInfo struct {
	ID      string
	IsOwner bool // workspace role == owner
	IsAdmin bool // role owner 或 admin
}

// ErrPermission 表示服务层策略二次防线拒绝（handler 映射 403）。
var ErrPermission = errors.New("identity: permission denied by policy")

// ListMembers 列出租户成员。
func (s *Service) ListMembers(ctx context.Context, workspaceID string) ([]MemberView, error) {
	if workspaceID == "" {
		return nil, ErrInvalidInput
	}
	rows, err := s.q.ListMembershipsByWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	out := make([]MemberView, 0, len(rows))
	for _, m := range rows {
		u, err := s.q.GetUser(ctx, m.UserID)
		if err != nil {
			continue // membership 指向不存在用户属脏数据，跳过但不中断列表
		}
		out = append(out, MemberView{UserID: m.UserID, Email: u.Email, Name: u.Name, Role: m.Role})
	}
	return out, nil
}

// UpdateMemberRole 调整成员角色。规则（P1a 最小 RBAC 不变量，服务层二次防线）：
//   - 目标角色必须在枚举内；
//   - owner 的授予/撤销仅 owner 可为；
//   - 不能让 workspace 失去最后一个 owner。
func (s *Service) UpdateMemberRole(ctx context.Context, actor ActorInfo, workspaceID, targetUserID, newRole string) error {
	if !validMemberRole(newRole) {
		return ErrInvalidInput
	}
	return s.ensureTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		cur, err := q.GetMembershipForUpdate(ctx, sqlc.GetMembershipForUpdateParams{WorkspaceID: workspaceID, UserID: targetUserID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNoMembership
			}
			return err
		}
		// 涉及 owner 的任一方向都要求 actor 是 owner。
		if (cur.Role == "owner" || newRole == "owner") && !actor.IsOwner {
			return ErrPermission
		}
		if !actor.IsAdmin && !actor.IsOwner {
			return ErrPermission
		}
		if cur.Role == "owner" && newRole != "owner" {
			n, err := q.CountOwners(ctx, workspaceID)
			if err != nil {
				return err
			}
			if n <= 1 {
				return ErrLastOwner
			}
		}
		if _, err := q.UpdateMembershipRole(ctx, sqlc.UpdateMembershipRoleParams{
			WorkspaceID: workspaceID, UserID: targetUserID, Role: newRole,
		}); err != nil {
			return err
		}
		_, aerr := s.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: workspaceID, ActorType: "user", ActorID: actor.ID,
			Verb: "membership.role_change", ObjectType: "membership", ObjectID: cur.ID,
			Reason: cur.Role + "->" + newRole,
		})
		return aerr
	})
}

// RemoveMember 移除成员；owner 仅 owner 可移除，且不能移除最后一个 owner。
func (s *Service) RemoveMember(ctx context.Context, actor ActorInfo, workspaceID, targetUserID string) error {
	return s.ensureTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		cur, err := q.GetMembershipForUpdate(ctx, sqlc.GetMembershipForUpdateParams{WorkspaceID: workspaceID, UserID: targetUserID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNoMembership
			}
			return err
		}
		if cur.Role == "owner" && !actor.IsOwner {
			return ErrPermission
		}
		if !actor.IsAdmin && !actor.IsOwner {
			return ErrPermission
		}
		if cur.Role == "owner" {
			n, err := q.CountOwners(ctx, workspaceID)
			if err != nil {
				return err
			}
			if n <= 1 {
				return ErrLastOwner
			}
		}
		if _, err := q.DeleteMembership(ctx, sqlc.DeleteMembershipParams{WorkspaceID: workspaceID, UserID: targetUserID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNoMembership
			}
			return err
		}
		_, aerr := s.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: workspaceID, ActorType: "user", ActorID: actor.ID,
			Verb: "membership.remove", ObjectType: "membership", ObjectID: cur.ID,
			Reason: "role=" + cur.Role,
		})
		return aerr
	})
}
