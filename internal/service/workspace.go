package service

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$`)

// defaultIssueStatuses 是新建 workspace 时铺的默认状态集（SPEC-P1-02 §5 issue_status）。
// category=done 决定"完成"只能由人类推进（SPEC-P1-03 §1 端点级鉴权）。
var defaultIssueStatuses = []struct{ key, name, category string }{
	{"backlog", "Backlog", "unstarted"},
	{"todo", "待办", "unstarted"},
	{"in_progress", "进行中", "started"},
	{"in_review", "待评审", "started"},
	{"blocked", "阻塞", "started"},
	{"done", "已完成", "done"},
	{"cancelled", "已取消", "cancelled"},
}

// CreateWorkspaceInput 是建空间入参。
type CreateWorkspaceInput struct {
	Slug        string
	DisplayName string
	Settings    map[string]any
}

// CreateWorkspace 建空间 + 铺默认状态集 + 写审计（同事务）。
// 这是唯一一条"还没有 workspace 作用域"的写路径：审计链在这里首次建头。
func (s *Service) CreateWorkspace(ctx context.Context, sub authz.Subject, in CreateWorkspaceInput) (sqlc.Workspace, error) {
	if sub.ActorType != string(domain.ActorUser) && sub.ActorType != string(domain.ActorSys) {
		return sqlc.Workspace{}, errForbidden("actor_not_allowed", "只有 user 或 system 可以创建 workspace")
	}
	slug := strings.ToLower(strings.TrimSpace(in.Slug))
	if !slugRe.MatchString(slug) {
		return sqlc.Workspace{}, errInvalid("invalid_slug", "slug 需为 3-64 位小写字母/数字/连字符，且首尾不是连字符")
	}
	name := strings.TrimSpace(in.DisplayName)
	if name == "" {
		return sqlc.Workspace{}, errInvalid("display_name_required", "display_name 不能为空")
	}
	wsID := ids.New()
	settings := []byte("{}")
	if in.Settings != nil {
		b, err := marshalJSON(in.Settings)
		if err != nil {
			return sqlc.Workspace{}, errInvalid("invalid_settings", err.Error())
		}
		settings = b
	}

	var out sqlc.Workspace
	err := s.tx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		ws, err := q.CreateWorkspace(ctx, sqlc.CreateWorkspaceParams{
			ID: wsID, Slug: slug, DisplayName: name, Settings: settings,
		})
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("slug_taken", "slug 已被占用: "+slug)
			}
			return newError(httpStatusInternal, "create_workspace", "建 workspace 失败: "+err.Error())
		}
		if err := ensureIssueStatuses(ctx, q, ws.ID); err != nil {
			return err
		}
		if _, err := s.appendAudit(ctx, tx, ws.ID, sub,
			"workspace.create", "workspace", ws.ID, "", "",
			map[string]any{"slug": ws.Slug, "display_name": ws.DisplayName}); err != nil {
			return err
		}
		out = ws
		return nil
	})
	if err != nil {
		return sqlc.Workspace{}, err
	}
	return out, nil
}

// ensureIssueStatuses 在调用方事务内铺默认状态目录（幂等）。
//
// 它是"每个空间都有一致的状态集"的兜底：空间的创建入口不止一个（M4-C 的 identity
// 也会建空间），把 seeding 绑在某一个入口上就会漏。这是内部目录数据而非用户动作，
// 因此不进审计链——业务写仍一律同事务留痕。
func ensureIssueStatuses(ctx context.Context, q *sqlc.Queries, wsID string) error {
	for _, st := range defaultIssueStatuses {
		if err := q.CreateIssueStatus(ctx, sqlc.CreateIssueStatusParams{
			ID: ids.New(), WorkspaceID: wsID, Key: st.key, Name: st.name, Category: st.category,
		}); err != nil {
			return newError(httpStatusInternal, "seed_status", "铺默认状态集失败: "+err.Error())
		}
	}
	return nil
}

// GetWorkspace 读空间。作用域外的空间按不存在处理，不泄露存在性。
func (s *Service) GetWorkspace(ctx context.Context, sub authz.Subject, id string) (sqlc.Workspace, error) {
	if _, err := s.requireScope(sub); err != nil {
		return sqlc.Workspace{}, err
	}
	if err := s.authorize(ctx, sub, "read", "workspace", id); err != nil {
		return sqlc.Workspace{}, err
	}
	ws, err := s.q().GetWorkspace(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Workspace{}, errNotFound("workspace", id)
		}
		return sqlc.Workspace{}, newError(httpStatusInternal, "get_workspace", err.Error())
	}
	return ws, nil
}

// ListWorkspaces 只回调用者所在空间（跨租户枚举不在本期能力内）。
func (s *Service) ListWorkspaces(ctx context.Context, sub authz.Subject, limit, offset int32) ([]sqlc.Workspace, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "workspace", wsID); err != nil {
		return nil, err
	}
	ws, err := s.q().GetWorkspace(ctx, wsID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound("workspace", wsID)
		}
		return nil, newError(httpStatusInternal, "list_workspaces", err.Error())
	}
	out := []sqlc.Workspace{ws}
	if offset >= 1 {
		out = nil
	}
	_ = clampLimit(limit)
	return out, nil
}

// UpdateWorkspaceInput 是可改字段（nil 表示不改）。
type UpdateWorkspaceInput struct {
	DisplayName *string
	Settings    map[string]any
}

// UpdateWorkspace 改空间名/配置并留痕。
// MISON-48：写侧按 workspace.config_manage 判定——user-only（agent token 一律 403）。
// display_name 改写是伪装成人的界面手段，settings 目前虽无消费方，将来任何由
// settings 驱动的策略都默认继承了这里的口径，不能在收口前留 agent 可达面。
func (s *Service) UpdateWorkspace(ctx context.Context, sub authz.Subject, in UpdateWorkspaceInput) (sqlc.Workspace, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Workspace{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbWorkspaceConfig, "workspace", wsID); err != nil {
		return sqlc.Workspace{}, err
	}
	if in.DisplayName == nil && in.Settings == nil {
		return sqlc.Workspace{}, errInvalid("empty_update", "没有要改的字段")
	}
	var out sqlc.Workspace
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		p := sqlc.UpdateWorkspaceParams{ID: wsID}
		if in.DisplayName != nil {
			v := strings.TrimSpace(*in.DisplayName)
			if v == "" {
				return errInvalid("display_name_required", "display_name 不能为空")
			}
			p.DisplayName = &v
		}
		if in.Settings != nil {
			b, err := marshalJSON(in.Settings)
			if err != nil {
				return errInvalid("invalid_settings", err.Error())
			}
			p.Settings = b
		}
		ws, err := q.UpdateWorkspace(ctx, p)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("workspace", wsID)
			}
			return newError(httpStatusInternal, "update_workspace", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"workspace.update", "workspace", wsID, "", "",
			map[string]any{"display_name": ws.DisplayName}); err != nil {
			return err
		}
		out = ws
		return nil
	})
	return out, err
}

// DeleteWorkspace 软删空间（SPEC-P1-02 §0：软删用 deleted_at）。
func (s *Service) DeleteWorkspace(ctx context.Context, sub authz.Subject) (sqlc.Workspace, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Workspace{}, err
	}
	if sub.ActorType != string(domain.ActorUser) {
		return sqlc.Workspace{}, errForbidden("actor_not_allowed", "只有 user 可以删除 workspace")
	}
	if err := s.authorize(ctx, sub, "delete", "workspace", wsID); err != nil {
		return sqlc.Workspace{}, err
	}
	var out sqlc.Workspace
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		ws, err := q.SoftDeleteWorkspace(ctx, wsID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("workspace", wsID)
			}
			return newError(httpStatusInternal, "delete_workspace", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"workspace.delete", "workspace", wsID, "", "", nil); err != nil {
			return err
		}
		out = ws
		return nil
	})
	return out, err
}

// CreateProject 在调用者作用域内建项目；slug 为空时由 name 推导。
func (s *Service) CreateProject(ctx context.Context, sub authz.Subject, name, slug, visibility string) (sqlc.Project, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Project{}, err
	}
	if err := s.authorize(ctx, sub, "create", "project", ""); err != nil {
		return sqlc.Project{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return sqlc.Project{}, errInvalid("name_required", "项目名不能为空")
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" {
		// 中文名（本项目主场景）派生不出 ASCII slug：退回 id 前缀，保证 URL 可寻址，
		// 而不是要求用户为了建项目再想一个英文名。
		if derived := deriveSlug(name); len(derived) >= 3 {
			slug = derived
		} else {
			slug = strings.ToLower("p-" + ids.New())
		}
	}
	if !slugRe.MatchString(slug) {
		return sqlc.Project{}, errInvalid("invalid_slug", "slug 需为 3-64 位小写字母/数字/连字符: "+slug)
	}
	if visibility == "" {
		visibility = "workspace"
	}
	if visibility != "workspace" && visibility != "private" {
		return sqlc.Project{}, errInvalid("invalid_visibility", "visibility 只能是 workspace|private")
	}

	var out sqlc.Project
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		pr, err := q.CreateProject(ctx, sqlc.CreateProjectParams{
			ID: ids.New(), WorkspaceID: wsID, Name: name, Slug: slug,
			Visibility: visibility, CreatedBy: optStr(sub.ActorID),
		})
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("slug_taken", "项目 slug 已存在: "+slug)
			}
			return newError(httpStatusInternal, "create_project", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"project.create", "project", pr.ID, "", "",
			map[string]any{"name": pr.Name, "slug": pr.Slug}); err != nil {
			return err
		}
		// 建项目者自动成为 project owner 成员：否则普通成员建了 private
		// 项目会把自己锁在外面（成员管理写仍仅 workspace owner/admin）。
		if sub.ActorType == string(domain.ActorUser) || sub.ActorType == string(domain.ActorAgent) {
			if _, _, _, err := addProjectMemberRow(ctx, tx, q, s, wsID, sub, pr.ID, sub.ActorType, sub.ActorID, "owner"); err != nil {
				return err
			}
		}
		out = pr
		return nil
	})
	return out, err
}

// GetProject 读项目（带租户过滤 + MISON-14 私有收紧：不可见即 404，不泄露存在性）。
func (s *Service) GetProject(ctx context.Context, sub authz.Subject, id string) (sqlc.Project, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Project{}, err
	}
	if err := s.authorize(ctx, sub, "read", "project", id); err != nil {
		return sqlc.Project{}, err
	}
	return guardProject(ctx, s.q(), wsID, sub, id)
}

// ListProjects 列项目（私有项目按 MISON-14 收紧：非成员不可见）。
func (s *Service) ListProjects(ctx context.Context, sub authz.Subject, limit, offset int32) ([]sqlc.Project, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "project", ""); err != nil {
		return nil, err
	}
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	rows, err := s.q().ListProjects(ctx, sqlc.ListProjectsParams{
		WorkspaceID: wsID, Limit: clampLimit(limit), Offset: offset,
		ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_projects", err.Error())
	}
	return rows, nil
}

// UpdateProject 改项目名/可见性/Verifier 指派。verifier 三态：nil=不动，
// 指向空串=清除，指向 agent id=设置（须是本空间现存 agent）。
// MISON-39 返修（Verifier P1-3）：project.verifier_agent_id 是验收门评审人的
// 唯一合法来源，请求侧不再接受调用方自带 verifier。
func (s *Service) UpdateProject(ctx context.Context, sub authz.Subject, id string, name, visibility, verifier *string) (sqlc.Project, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Project{}, err
	}
	if err := s.authorize(ctx, sub, "update", "project", id); err != nil {
		return sqlc.Project{}, err
	}
	if name == nil && visibility == nil && verifier == nil {
		return sqlc.Project{}, errInvalid("empty_update", "没有要改的字段")
	}
	// 项目 Verifier 指派决定「谁是第二路评审者」，属验收门信任根（ADR-019 返修）：
	// 按 authz.VerbGateTrust 收紧到 owner/admin 真人。普通 update 面（改名）
	// 不受影响，但实现 agent 不得把 Verifier 改成自己可控的 agent 来伪造第二路结论。
	if verifier != nil {
		if err := s.authorize(ctx, sub, authz.VerbGateTrust, "project", id); err != nil {
			return sqlc.Project{}, err
		}
	}
	// MISON-48：可见性切换单列 project.visibility_manage（user-only + owner/admin）。
	// private→workspace 会把其下 issue/run/PR 上下文摊给所有成员与 agent（含评审证据），
	// 反向改 private 让评审者看不见证据——都不是实现 agent 该按的按钮。改名照旧走 update。
	if visibility != nil {
		if err := s.authorize(ctx, sub, authz.VerbProjectVisibility, "project", id); err != nil {
			return sqlc.Project{}, err
		}
	}
	var out sqlc.Project
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		// 写路径同样收紧：不可见（不存在或私有不可读）一律 404。
		if _, err := guardProject(ctx, q, wsID, sub, id); err != nil {
			return err
		}
		p := sqlc.UpdateProjectParams{WorkspaceID: wsID, ID: id}
		if name != nil {
			v := strings.TrimSpace(*name)
			if v == "" {
				return errInvalid("name_required", "项目名不能为空")
			}
			p.Name = &v
		}
		if visibility != nil {
			v := *visibility
			if v != "workspace" && v != "private" {
				return errInvalid("invalid_visibility", "visibility 只能是 workspace|private")
			}
			p.Visibility = &v
		}
		if verifier != nil {
			v := strings.TrimSpace(*verifier)
			p.SetVerifier = &[]bool{true}[0]
			if v == "" {
				p.VerifierAgentID = nil // 清除指派
			} else {
				if _, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: v}); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errInvalid("verifier_agent_unknown", "verifier_agent_id 不是本空间现存 agent")
					}
					return newError(httpStatusInternal, "get_agent", err.Error())
				}
				p.VerifierAgentID = &v
			}
		}
		pr, err := q.UpdateProject(ctx, p)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("project", id)
			}
			return newError(httpStatusInternal, "update_project", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"project.update", "project", pr.ID, "", "",
			map[string]any{"name": pr.Name, "visibility": pr.Visibility,
				"verifier_agent_id": derefStr(pr.VerifierAgentID)}); err != nil {
			return err
		}
		out = pr
		return nil
	})
	return out, err
}

// DeleteProject 软删项目。
func (s *Service) DeleteProject(ctx context.Context, sub authz.Subject, id string) (sqlc.Project, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Project{}, err
	}
	if err := s.authorize(ctx, sub, "delete", "project", id); err != nil {
		return sqlc.Project{}, err
	}
	var out sqlc.Project
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := guardProject(ctx, q, wsID, sub, id); err != nil {
			return err
		}
		pr, err := q.SoftDeleteProject(ctx, sqlc.SoftDeleteProjectParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("project", id)
			}
			return newError(httpStatusInternal, "delete_project", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"project.delete", "project", pr.ID, "", "", nil); err != nil {
			return err
		}
		out = pr
		return nil
	})
	return out, err
}

func (s *Service) q() *sqlc.Queries { return sqlc.New(s.pool) }

func deriveSlug(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_' || r == '.':
			b.WriteRune('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	s = strings.Join(collapse(strings.Split(s, "-")), "-")
	if len(s) > 64 {
		s = strings.Trim(s[:64], "-")
	}
	return s
}

func collapse(parts []string) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
