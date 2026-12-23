package authz

import (
	"context"
	"errors"
)

// Subject 是被判定的调用者：actor 类型 + 身份 + 当前 workspace。
type Subject struct {
	ActorType    string // user | agent | system
	ActorID      string
	WorkspaceID  string
	IsAdmin      bool
	IsOwner      bool   // project owner（用于 human_override）
	ExplicitRole string // membership 角色原值（owner|admin|member|readonly），middleware 回源填充
}

// Action 是被判定的操作。
type Action struct {
	Verb        string // read | write | create | done | merge | override | invoke ...
	ObjectType  string
	ObjectID    string
	WorkspaceID string
}

// Decision 是授权判定结果。可见 ≠ 可调用，遵 ADR-014 §2 / SPEC-P1-03 §6。
type Decision struct {
	Allowed bool
	Reason  string
}

// ErrDenied 表示被拒绝。
var ErrDenied = errors.New("authz: denied")

// Gate 是"每个写操作都经由它"的授权入口；M1 落地最小 RBAC，Phase 3 补矩阵不返工。
type Gate interface {
	Decide(ctx context.Context, s Subject, a Action) (Decision, error)
}

// RequireDone 校验只有人类可把 run 推进到终态/合并（核心不变量）。
func RequireDone(s Subject) error {
	if s.ActorType != "user" {
		return ErrDenied
	}
	return nil
}

// RequireOverride 校验 human_override 仅 admin / project owner。
func RequireOverride(s Subject) error {
	if !(s.IsAdmin || s.IsOwner) {
		return ErrDenied
	}
	return nil
}
