package authz

import (
	"context"
	"errors"

	"github.com/superade/superade/internal/store/sqlc"
)

// agent_reach_policy 语义（SPEC-P1-03 §9：agent 可达范围强制于 run.prepare；
// 这里提供唯一求值入口，任何端点/daemon 复用同一函数）。
// 约定（P1a 自定义并文档化）：
//   - 缺省拒绝：agent 没有任何策略行时不可达任何资源。
//   - repo：必须存在 repo_id 精确命中的行（不支持通配）。
//   - env_scope：行内取值 "secrets" 授予密钥访问；"network"/"runtime:<name>" 为后续扩展，
//     求值按精确字符串匹配。
//   - 命令：allow_commands 精确匹配才放行；任一行的 deny_commands 命中即否决（deny 优先）。

var ErrNoReach = errors.New("authz: agent reach denied by policy")

// ReachRepo 判断 agent 是否可访问指定仓库。
func ReachRepo(rows []sqlc.AgentReachPolicy, repoID string) (Decision, error) {
	if repoID == "" {
		return Decision{}, errors.New("authz: empty repo id")
	}
	for _, r := range rows {
		if r.RepoID != nil && *r.RepoID == repoID {
			return allow("repo grant"), nil
		}
	}
	return deny("no repo grant"), nil
}

// ReachEnvScope 判断 agent 是否被授予某个环境能力域（如 "secrets"）。
func ReachEnvScope(rows []sqlc.AgentReachPolicy, scope string) (Decision, error) {
	if scope == "" {
		return Decision{}, errors.New("authz: empty env scope")
	}
	for _, r := range rows {
		if r.EnvScope != nil && *r.EnvScope == scope {
			return allow("env scope grant"), nil
		}
	}
	return deny("no env scope grant"), nil
}

// ReachCommand 判断 agent 能否执行某命令。deny 优先于 allow。
func ReachCommand(rows []sqlc.AgentReachPolicy, cmd string) (Decision, error) {
	if cmd == "" {
		return Decision{}, errors.New("authz: empty command")
	}
	granted := false
	for _, r := range rows {
		for _, d := range r.DenyCommands {
			if MatchCommand(d, cmd) {
				return deny("command denied by policy"), nil
			}
		}
	}
	for _, r := range rows {
		for _, a := range r.AllowCommands {
			if MatchCommand(a, cmd) {
				granted = true
				break
			}
		}
	}
	if !granted {
		return deny("no command grant"), nil
	}
	return allow("command grant"), nil
}

// MatchCommand 是命令匹配规则：精确匹配，或策略写 "git:*" 形式做前缀匹配
// （匹配 "git" 与 "git push ..."）。
func MatchCommand(pattern, cmd string) bool {
	if pattern == cmd {
		return true
	}
	if len(pattern) > 2 && pattern[len(pattern)-2:] == ":*" {
		prefix := pattern[:len(pattern)-2]
		return cmd == prefix || (len(cmd) > len(prefix)+1 && cmd[:len(prefix)] == prefix && cmd[len(prefix)] == ' ')
	}
	return false
}

// LoadReachPolicies 是 DB 侧装载入口：单一查询点，防止各调用方各写一份过滤。
func LoadReachPolicies(ctx context.Context, q *sqlc.Queries, workspaceID, agentID string) ([]sqlc.AgentReachPolicy, error) {
	if workspaceID == "" || agentID == "" {
		return nil, errors.New("authz: reach requires workspace and agent")
	}
	return q.ListReachPoliciesByAgent(ctx, sqlc.ListReachPoliciesByAgentParams{
		WorkspaceID: workspaceID,
		AgentID:     agentID,
	})
}
