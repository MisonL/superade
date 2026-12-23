package service

import (
	"context"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
)

// WorkspaceGate 是 M1 的最小授权入口（ADR-014 §2：判定入口化，矩阵后置）。
// 规则刻意保持粗粒度并且 fail-closed：作用域缺失一律拒；
// agent 一律不能做终态类动作（review/merge/done/override）。
// MISON-9 会把角色矩阵与 JWT 接进来替换掉这里，接口形状不变。
type WorkspaceGate struct{}

// terminalVerbs 是"把人拉回决策点"的动作，只有 user（或内部 system 流程）可做。
var terminalVerbs = map[string]bool{
	"review":   true,
	"merge":    true,
	"done":     true,
	"override": true,
}

func (WorkspaceGate) Decide(_ context.Context, s authz.Subject, a authz.Action) (authz.Decision, error) {
	if s.WorkspaceID == "" || a.WorkspaceID != "" && s.WorkspaceID != a.WorkspaceID {
		return authz.Decision{Reason: "跨 workspace 调用被拒"}, nil
	}
	switch s.ActorType {
	case string(domain.ActorSys):
		return authz.Decision{Allowed: true}, nil
	case string(domain.ActorUser):
		return authz.Decision{Allowed: true}, nil
	case string(domain.ActorAgent):
		if terminalVerbs[a.Verb] {
			return authz.Decision{Reason: "agent 不能执行终态类动作: " + a.Verb}, nil
		}
		if a.Verb == "delete" && (a.ObjectType == "workspace" || a.ObjectType == "project") {
			return authz.Decision{Reason: "agent 不能删除 workspace/project"}, nil
		}
		return authz.Decision{Allowed: true}, nil
	default:
		return authz.Decision{Reason: "未知 actor_type: " + s.ActorType}, nil
	}
}

// allowAllGate 仅供测试：验证"即使授权门放宽，状态机守卫仍然拒绝非人类终态迁移"。
type allowAllGate struct{}

func (allowAllGate) Decide(context.Context, authz.Subject, authz.Action) (authz.Decision, error) {
	return authz.Decision{Allowed: true}, nil
}
