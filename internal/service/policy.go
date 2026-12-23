package service

import (
	"context"

	"github.com/superade/superade/internal/authz"
)

// allowAllGate 只给测试用：当要单独证明"状态机自己也挡住了人的专属动作"时，
// 用它绕过授权门（生产默认门是 authz.RBAC，见 New）。
type allowAllGate struct{}

func (allowAllGate) Decide(context.Context, authz.Subject, authz.Action) (authz.Decision, error) {
	return authz.Decision{Allowed: true}, nil
}
