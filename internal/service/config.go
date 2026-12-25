package service

// 最小配置 CRUD（MISON-12 Web 闭环所需）：agent 建/列 + runtime 列。
// agent 配置面：技能绑定已交付（MISON-33，见 skills.go 与 /agents/{id}/skills）；
// reach policy / model_provider 绑定属后续 issue，这里仍只补"能派 run"的必要面。

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// CreateAgentInput 是数字员工的最小定义。
type CreateAgentInput struct {
	Name         string
	Model        string
	Instructions string
	Visibility   string // workspace | private（默认 workspace）
	Harness      string // claude-code | codex | qoder-cli …（MISON-39 验收门异构判定依据；空=未配置）
}

// CreateAgent 落一个 agent 行；重名 409（agent 名在空间内唯一）。
func (s *Service) CreateAgent(ctx context.Context, sub authz.Subject, in CreateAgentInput) (sqlc.Agent, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Agent{}, err
	}
	if err := s.authorize(ctx, sub, "create", "agent", ""); err != nil {
		return sqlc.Agent{}, err
	}
	// harness 属于验收门信任根（见 SetAgentHarness）：带 harness 的创建同样收紧到
	// owner/admin 真人，否则实现方可以新建一个「异构 harness」的 agent 来接自己的活。
	if strings.TrimSpace(in.Harness) != "" {
		if err := s.authorize(ctx, sub, authz.VerbGateTrust, "agent", ""); err != nil {
			return sqlc.Agent{}, err
		}
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 64 {
		return sqlc.Agent{}, errInvalid("invalid_name", "agent 名必填且不超过 64 字符")
	}
	vis := strings.TrimSpace(in.Visibility)
	if vis == "" {
		vis = "workspace"
	}
	if vis != "workspace" && vis != "private" {
		return sqlc.Agent{}, errInvalid("invalid_visibility", "visibility 只能是 workspace|private")
	}
	var out sqlc.Agent
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		a, err := q.CreateAgent(ctx, sqlc.CreateAgentParams{
			ID: ids.New(), WorkspaceID: wsID, Name: name,
			Model: optStr(in.Model), Instructions: in.Instructions, Visibility: vis,
			Harness: optStr(strings.TrimSpace(in.Harness)),
		})
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("agent_name_taken", "同名 agent 已存在")
			}
			if isCheckViolation(err) {
				return errInvalid("invalid_agent_field", "agent 字段取值不在枚举内")
			}
			return newError(httpStatusInternal, "create_agent", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, "agent.create", "agent", a.ID, "", "",
			map[string]any{"name": a.Name, "harness": derefStr(a.Harness)}); err != nil {
			return err
		}
		out = a
		return nil
	})
	return out, err
}

// AgentInfo 是列表视图（含 runtime 绑定态，供 UI 判断能否立刻跑）。
type AgentInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Model     string `json:"model,omitempty"`
	RuntimeID string `json:"runtime_id,omitempty"`
	Online    bool   `json:"runtime_online"`
	Harness   string `json:"harness,omitempty"`
}

// ListAgents 列当前空间 agent 及其 runtime 在线态。
func (s *Service) ListAgents(ctx context.Context, sub authz.Subject) ([]AgentInfo, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "agent", ""); err != nil {
		return nil, err
	}
	agents, err := s.q().ListAgentCandidates(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_agents", err.Error())
	}
	rts, err := s.q().ListRuntimes(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_runtimes", err.Error())
	}
	online := map[string]bool{}
	for _, r := range rts {
		online[r.ID] = r.Status == "online"
	}
	out := make([]AgentInfo, 0, len(agents))
	for _, a := range agents {
		info := AgentInfo{ID: a.ID, Name: a.Name}
		if a.RuntimeID != nil && *a.RuntimeID != "" {
			info.RuntimeID = *a.RuntimeID
			info.Online = online[*a.RuntimeID]
		}
		out = append(out, info)
	}
	return out, nil
}

// RuntimeInfo 是 runtime 列表视图。
type RuntimeInfo struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	OS         *string `json:"os,omitempty"`
	Arch       *string `json:"arch,omitempty"`
	Status     string  `json:"status"`
	LastBeatAt *string `json:"last_heartbeat,omitempty"`
}

// ListRuntimes 列当前空间 runtime（daemon 注册态可见性 = 成员可读）。
func (s *Service) ListRuntimes(ctx context.Context, sub authz.Subject) ([]RuntimeInfo, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "runtime", ""); err != nil {
		return nil, err
	}
	rows, err := s.q().ListRuntimes(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_runtimes", err.Error())
	}
	out := make([]RuntimeInfo, 0, len(rows))
	for _, r := range rows {
		info := RuntimeInfo{ID: r.ID, Name: r.Name, OS: r.Os, Arch: r.Arch, Status: r.Status}
		if r.LastHeartbeat != nil {
			v := r.LastHeartbeat.UTC().Format("2006-01-02T15:04:05Z")
			info.LastBeatAt = &v
		}
		out = append(out, info)
	}
	return out, nil
}

// SetAgentHarness 配置/清除 agent 的 harness 标识（MISON-39 返修：验收门异构评审
// 的可验证身份）。harness 传空串=清除；清除后该 agent 不能再担任 Verifier。
// harness 是验收门的信任根，按 authz.VerbGateTrust 收紧：只有 workspace
// owner/admin 的真人可改，实现 agent 不得自己改写自己或他人的异构判定依据。
func (s *Service) SetAgentHarness(ctx context.Context, sub authz.Subject, agentID, harness string) (sqlc.Agent, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Agent{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbGateTrust, "agent", agentID); err != nil {
		return sqlc.Agent{}, err
	}
	h := strings.TrimSpace(harness)
	if len(h) > 64 {
		return sqlc.Agent{}, errInvalid("harness_too_long", "harness 不超过 64 字符")
	}
	var out sqlc.Agent
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		a, err := q.SetAgentHarness(ctx, sqlc.SetAgentHarnessParams{WorkspaceID: wsID, ID: agentID, Harness: optStr(h)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("agent", agentID)
			}
			return newError(httpStatusInternal, "set_agent_harness", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, "agent.harness", "agent", a.ID, "", "",
			map[string]any{"harness": derefStr(a.Harness)}); err != nil {
			return err
		}
		out = a
		return nil
	})
	return out, err
}
