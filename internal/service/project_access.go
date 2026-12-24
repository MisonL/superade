// MISON-14（M5-A）：私有项目完整 RBAC 的服务层落点。
//
// 可见性模型（SPEC-P1-01 §4-1、SPEC-P1-02 §1、ADR-014 §2）：
//   - project.visibility=workspace：空间内成员都可读（M1 现状，不变）；
//   - project.visibility=private：只有 project_member（member_type/member_id
//     与调用者匹配）可读其项目、issue、run 与评论；
//   - workspace owner/admin 是管理例外（治理与审计需要看全量数据，与
//     SPEC-P1-04 §1.8 human_override 的收紧主体一致），由服务层回填
//     admin_bypass，SQL 列表同步过滤；
//   - system actor（cron 回收、入站回调重放）不受项目可见性限制——
//     它们本就只能由服务端内部触发，且写操作全部同事务进审计链；
//   - agent 例外只有一条：run 自己的执行 agent 可见自己名下 run 的读路径
//     （租约/状态是它干活必需的），其余一律走 project_member 判定。
//     要在私有项目里跑活的 agent，应由 owner/admin 显式加进 project_member。
//
// 拒绝形态：不可见与不存在一律 404 not_found（不泄露存在性），与
// GetWorkspace 跨空间处理和 M1 的软删处理保持同一条口径。
package service

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// 审计 verb（事件脊柱，命名对齐既有 entity.action 风格）。
const (
	auditProjectMemberAdd    = "project_member.add"
	auditProjectMemberRemove = "project_member.remove"
	auditProjectRepoBind     = "project_repo.bind"
	auditProjectRepoUnbind   = "project_repo.unbind"
)

// canBypassProjects 判定主体是否具备"空间内全项目可见"的管理例外。
func canBypassProjects(sub authz.Subject) bool {
	switch sub.ActorType {
	case string(domain.ActorSys):
		return true
	case string(domain.ActorUser):
		return sub.IsOwner || sub.IsAdmin ||
			sub.ExplicitRole == "owner" || sub.ExplicitRole == "admin"
	}
	return false
}

// viewerArgs 把主体翻译成列表查询的可见性参数。
func viewerArgs(sub authz.Subject) (viewerType, viewerID *string, adminBypass *bool) {
	bypass := canBypassProjects(sub)
	yes := true
	if bypass {
		return nil, nil, &yes
	}
	switch sub.ActorType {
	case string(domain.ActorUser), string(domain.ActorAgent):
		vt, vi := sub.ActorType, sub.ActorID
		return &vt, &vi, nil
	}
	return nil, nil, nil
}

// projectVisible 判定主体对给定项目的可读性（workspace 恒可见；private 见文件头模型）。
func projectVisible(ctx context.Context, q *sqlc.Queries, wsID string, sub authz.Subject, pr sqlc.Project) (bool, error) {
	if pr.WorkspaceID != wsID {
		return false, nil
	}
	if pr.Visibility != "private" {
		return true, nil
	}
	if canBypassProjects(sub) {
		return true, nil
	}
	if sub.ActorType != string(domain.ActorUser) && sub.ActorType != string(domain.ActorAgent) {
		return false, nil
	}
	return q.ExistsProjectMember(ctx, sqlc.ExistsProjectMemberParams{
		WorkspaceID: wsID, ProjectID: pr.ID, MemberType: sub.ActorType, MemberID: sub.ActorID,
	})
}

// guardProject 读项目并判可见性：不可见按不存在（404），不泄露存在性。
func guardProject(ctx context.Context, q *sqlc.Queries, wsID string, sub authz.Subject, projectID string) (sqlc.Project, error) {
	pr, err := q.GetProject(ctx, sqlc.GetProjectParams{WorkspaceID: wsID, ID: projectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Project{}, errNotFound("project", projectID)
		}
		return sqlc.Project{}, newError(httpStatusInternal, "get_project", err.Error())
	}
	ok, err := projectVisible(ctx, q, wsID, sub, pr)
	if err != nil {
		return sqlc.Project{}, newError(httpStatusInternal, "project_visibility", err.Error())
	}
	if !ok {
		return sqlc.Project{}, errNotFound("project", projectID)
	}
	return pr, nil
}

// guardIssue 沿 issue→project 链判可读性。project_id 为空即通过；软删的私有
// 项目保持 private 约束（删项目不会把历史 issue 反向暴露给非成员），只有
// "项目行从未存在"（悬挂引用）才按普通 issue 放行——与列表 SQL 同步口径。
func guardIssue(ctx context.Context, q *sqlc.Queries, wsID string, sub authz.Subject, iss sqlc.Issue) error {
	if iss.ProjectID == nil || *iss.ProjectID == "" {
		return nil
	}
	pr, err := q.GetProjectAnyState(ctx, sqlc.GetProjectAnyStateParams{WorkspaceID: wsID, ID: *iss.ProjectID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return newError(httpStatusInternal, "get_project", err.Error())
	}
	ok, err := projectVisible(ctx, q, wsID, sub, pr)
	if err != nil {
		return newError(httpStatusInternal, "project_visibility", err.Error())
	}
	if !ok {
		return errNotFound("issue", iss.ID)
	}
	return nil
}

// guardRun 读 run 的可见性：执行 agent 本人豁免（运行期必需），其余沿
// run→issue→project 链收紧。
func guardRun(ctx context.Context, q *sqlc.Queries, wsID string, sub authz.Subject, run sqlc.Run) error {
	if sub.ActorType == string(domain.ActorAgent) && run.AgentID == sub.ActorID {
		return nil
	}
	iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: run.IssueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("run", run.ID)
		}
		return newError(httpStatusInternal, "get_issue", err.Error())
	}
	return guardIssue(ctx, q, wsID, sub, iss)
}

// guardComment 评论可读性：沿 comment→issue→project 链收紧。
func guardComment(ctx context.Context, q *sqlc.Queries, wsID string, sub authz.Subject, cm sqlc.Comment) error {
	iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: cm.IssueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("comment", cm.ID)
		}
		return newError(httpStatusInternal, "get_issue", err.Error())
	}
	return guardIssue(ctx, q, wsID, sub, iss)
}

// ----------------------------------------------------------- project members

// ListProjectMembers 列项目成员。私有项目对非成员不可见（404）。
func (s *Service) ListProjectMembers(ctx context.Context, sub authz.Subject, projectID string) ([]sqlc.ProjectMember, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "project_member", projectID); err != nil {
		return nil, err
	}
	if _, err := guardProject(ctx, s.q(), wsID, sub, projectID); err != nil {
		return nil, err
	}
	rows, err := s.q().ListProjectMembers(ctx, sqlc.ListProjectMembersParams{
		WorkspaceID: wsID, ProjectID: projectID,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_project_members", err.Error())
	}
	return rows, nil
}

// addProjectMemberRow 在调用方事务内 upsert 成员行并写审计（同事务）。
// 返回 (行, 是否新行, 是否产生了写入/审计)：重放（同身份同角色）不产生审计。
// 角色变化按 add 语义留痕并带旧角色。
func addProjectMemberRow(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, s *Service,
	wsID string, sub authz.Subject, projectID, memberType, memberID, role string,
) (sqlc.ProjectMember, bool, bool, error) {
	before, had, err := lookupProjectMember(ctx, q, wsID, projectID, memberType, memberID)
	if err != nil {
		return sqlc.ProjectMember{}, false, false, err
	}
	pm, err := q.UpsertProjectMember(ctx, sqlc.UpsertProjectMemberParams{
		ID: ids.New(), WorkspaceID: wsID, ProjectID: projectID,
		MemberType: memberType, MemberID: memberID, Role: role,
	})
	if err != nil {
		if isCheckViolation(err) {
			return sqlc.ProjectMember{}, false, false, errInvalid("invalid_member_field", "成员字段取值不在枚举内")
		}
		return sqlc.ProjectMember{}, false, false, newError(httpStatusInternal, "upsert_project_member", err.Error())
	}
	if had && before.Role == pm.Role {
		return pm, false, false, nil // 幂等重放：不产生新的审计写
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditProjectMemberAdd, "project_member", pm.ID, "", "",
		map[string]any{
			"project_id": pm.ProjectID, "member_type": pm.MemberType,
			"member_id": pm.MemberID, "role": pm.Role, "previous_role": before.Role,
		}); err != nil {
		return sqlc.ProjectMember{}, false, false, err
	}
	return pm, !had, true, nil
}

// AddProjectMember 加/更新项目成员（member_type+member_id 幂等 upsert，可改角色）。
// 仅 workspace owner/admin（Gate 单点），每次实际写入都进审计链。
func (s *Service) AddProjectMember(ctx context.Context, sub authz.Subject, projectID, memberType, memberID, role string) (sqlc.ProjectMember, bool, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.ProjectMember{}, false, err
	}
	if err := s.authorize(ctx, sub, authz.VerbProjectMember, "project", projectID); err != nil {
		return sqlc.ProjectMember{}, false, err
	}
	memberType = strings.TrimSpace(memberType)
	if memberType != string(domain.ActorUser) && memberType != string(domain.ActorAgent) {
		return sqlc.ProjectMember{}, false, errInvalid("invalid_member_type", "member_type 只能是 user|agent")
	}
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return sqlc.ProjectMember{}, false, errInvalid("member_id_required", "member_id 不能为空")
	}
	role = strings.TrimSpace(role)
	if role == "" {
		role = "member"
	}
	switch role {
	case "owner", "member", "readonly":
	default:
		return sqlc.ProjectMember{}, false, errInvalid("invalid_member_role", "role 只能是 owner|member|readonly")
	}

	var out sqlc.ProjectMember
	var created bool
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		// 项目必须存在且属于当前空间；不可见按 404（成员管理属写路径）。
		if _, err := guardProject(ctx, q, wsID, sub, projectID); err != nil {
			return err
		}
		if err := validateProjectMemberSubject(ctx, q, wsID, memberType, memberID); err != nil {
			return err
		}
		pm, isNew, _, err := addProjectMemberRow(ctx, tx, q, s, wsID, sub, projectID, memberType, memberID, role)
		if err != nil {
			return err
		}
		created = isNew
		out = pm
		return nil
	})
	return out, created, err
}

func lookupProjectMember(ctx context.Context, q *sqlc.Queries, wsID, projectID, memberType, memberID string) (sqlc.ProjectMember, bool, error) {
	pm, err := q.GetProjectMember(ctx, sqlc.GetProjectMemberParams{
		WorkspaceID: wsID, ProjectID: projectID, MemberType: memberType, MemberID: memberID,
	})
	if err == nil {
		return pm, true, nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.ProjectMember{}, false, nil
	}
	return sqlc.ProjectMember{}, false, newError(httpStatusInternal, "get_project_member", err.Error())
}

// validateProjectMemberSubject 被引用的成员必须真实存在于当前空间：
// user 要求 membership（不是空间成员就不能进项目），agent 要求未被软删。
func validateProjectMemberSubject(ctx context.Context, q *sqlc.Queries, wsID, memberType, memberID string) error {
	switch memberType {
	case string(domain.ActorUser):
		members, err := q.ListMembershipsByWorkspace(ctx, wsID)
		if err != nil {
			return newError(httpStatusInternal, "list_memberships", err.Error())
		}
		for _, m := range members {
			if m.UserID == memberID {
				return nil
			}
		}
		return errNotFound("membership", memberID)
	case string(domain.ActorAgent):
		if _, err := q.GetAgentInWorkspace(ctx, sqlc.GetAgentInWorkspaceParams{ID: memberID, WorkspaceID: wsID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("agent", memberID)
			}
			return newError(httpStatusInternal, "get_agent", err.Error())
		}
		return nil
	}
	return errInvalid("invalid_member_type", "member_type 只能是 user|agent")
}

// RemoveProjectMember 移除项目成员；对不存在的成员幂等成功（不重复留痕）。
func (s *Service) RemoveProjectMember(ctx context.Context, sub authz.Subject, projectID, memberType, memberID string) (bool, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return false, err
	}
	if err := s.authorize(ctx, sub, authz.VerbProjectMember, "project", projectID); err != nil {
		return false, err
	}
	memberType = strings.TrimSpace(memberType)
	if memberType != string(domain.ActorUser) && memberType != string(domain.ActorAgent) {
		return false, errInvalid("invalid_member_type", "member_type 只能是 user|agent")
	}
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return false, errInvalid("member_id_required", "member_id 不能为空")
	}
	var removed bool
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := guardProject(ctx, q, wsID, sub, projectID); err != nil {
			return err
		}
		pm, had, err := lookupProjectMember(ctx, q, wsID, projectID, memberType, memberID)
		if err != nil {
			return err
		}
		if !had {
			return nil // 幂等：本来就不是成员
		}
		if err := q.DeleteProjectMember(ctx, sqlc.DeleteProjectMemberParams{
			WorkspaceID: wsID, ProjectID: projectID, MemberType: memberType, MemberID: memberID,
		}); err != nil {
			return newError(httpStatusInternal, "delete_project_member", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, auditProjectMemberRemove, "project_member", pm.ID, "", "",
			map[string]any{
				"project_id": pm.ProjectID, "member_type": pm.MemberType,
				"member_id": pm.MemberID, "role": pm.Role,
			}); err != nil {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}

// UpdateProjectMemberRole 是 PATCH /projects/{id}/members/{type}/{mid} 的落点
// （MISON-29 别名）：仅改已有成员的角色，写路径复用 AddProjectMember 的 upsert +
// 审计单点。成员不存在按 404（加人走 POST，PATCH 不隐式建员）。
func (s *Service) UpdateProjectMemberRole(ctx context.Context, sub authz.Subject,
	projectID, memberType, memberID, role string,
) (sqlc.ProjectMember, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.ProjectMember{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbProjectMember, "project", projectID); err != nil {
		return sqlc.ProjectMember{}, err
	}
	memberType = strings.TrimSpace(memberType)
	if memberType != string(domain.ActorUser) && memberType != string(domain.ActorAgent) {
		return sqlc.ProjectMember{}, errInvalid("invalid_member_type", "member_type 只能是 user|agent")
	}
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return sqlc.ProjectMember{}, errInvalid("member_id_required", "member_id 不能为空")
	}
	role = strings.TrimSpace(role)
	switch role {
	case "owner", "member", "readonly":
	default:
		return sqlc.ProjectMember{}, errInvalid("invalid_member_role", "role 只能是 owner|member|readonly")
	}
	var out sqlc.ProjectMember
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := guardProject(ctx, q, wsID, sub, projectID); err != nil {
			return err
		}
		_, had, err := lookupProjectMember(ctx, q, wsID, projectID, memberType, memberID)
		if err != nil {
			return err
		}
		if !had {
			return errNotFound("project_member", memberType+":"+memberID)
		}
		pm, _, _, err := addProjectMemberRow(ctx, tx, q, s, wsID, sub, projectID, memberType, memberID, role)
		if err != nil {
			return err
		}
		out = pm
		return nil
	})
	return out, err
}

// ------------------------------------------------------------- project repos

// ListProjectRepos 列项目绑定的仓库。私有项目对非成员不可见（404）。
func (s *Service) ListProjectRepos(ctx context.Context, sub authz.Subject, projectID string) ([]sqlc.Repo, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "project_repo", projectID); err != nil {
		return nil, err
	}
	if _, err := guardProject(ctx, s.q(), wsID, sub, projectID); err != nil {
		return nil, err
	}
	rows, err := s.q().ListProjectRepos(ctx, sqlc.ListProjectReposParams{
		WorkspaceID: wsID, ProjectID: projectID,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_project_repos", err.Error())
	}
	return rows, nil
}

// BindProjectRepo 绑定仓库：同 (project, repo) 重复绑定幂等成功、不重复留痕。
// 仅 workspace owner/admin（Gate 单点），实际写入进审计链。
func (s *Service) BindProjectRepo(ctx context.Context, sub authz.Subject, projectID, repoID string) (bool, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return false, err
	}
	if err := s.authorize(ctx, sub, authz.VerbProjectRepo, "project", projectID); err != nil {
		return false, err
	}
	repoID = strings.TrimSpace(repoID)
	if repoID == "" {
		return false, errInvalid("repo_id_required", "repo_id 不能为空")
	}
	var created bool
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := guardProject(ctx, q, wsID, sub, projectID); err != nil {
			return err
		}
		if _, err := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: wsID, ID: repoID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("repo", repoID)
			}
			return newError(httpStatusInternal, "get_repo", err.Error())
		}
		bound, err := q.ExistsProjectRepo(ctx, sqlc.ExistsProjectRepoParams{
			WorkspaceID: wsID, ProjectID: projectID, RepoID: repoID,
		})
		if err != nil {
			return newError(httpStatusInternal, "exists_project_repo", err.Error())
		}
		if bound {
			return nil // 幂等重放：不写不审计
		}
		if _, err := q.BindProjectRepo(ctx, sqlc.BindProjectRepoParams{
			ProjectID: projectID, RepoID: repoID, WorkspaceID: wsID,
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "bind_project_repo", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, auditProjectRepoBind, "project_repo",
			projectID+":"+repoID, "", "",
			map[string]any{"project_id": projectID, "repo_id": repoID}); err != nil {
			return err
		}
		created = true
		return nil
	})
	return created, err
}

// UnbindProjectRepo 解绑仓库：对未绑定的 repo 幂等成功（不重复留痕）。
func (s *Service) UnbindProjectRepo(ctx context.Context, sub authz.Subject, projectID, repoID string) (bool, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return false, err
	}
	if err := s.authorize(ctx, sub, authz.VerbProjectRepo, "project", projectID); err != nil {
		return false, err
	}
	var removed bool
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := guardProject(ctx, q, wsID, sub, projectID); err != nil {
			return err
		}
		bound, err := q.ExistsProjectRepo(ctx, sqlc.ExistsProjectRepoParams{
			WorkspaceID: wsID, ProjectID: projectID, RepoID: repoID,
		})
		if err != nil {
			return newError(httpStatusInternal, "exists_project_repo", err.Error())
		}
		if !bound {
			return nil // 幂等：本来就没绑
		}
		if err := q.UnbindProjectRepo(ctx, sqlc.UnbindProjectRepoParams{
			WorkspaceID: wsID, ProjectID: projectID, RepoID: repoID,
		}); err != nil {
			return newError(httpStatusInternal, "unbind_project_repo", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, auditProjectRepoUnbind, "project_repo",
			projectID+":"+repoID, "", "",
			map[string]any{"project_id": projectID, "repo_id": repoID}); err != nil {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}

// ------------------------------------------------- run repo × project/reach 交汇

// enforcePreparedRepoAccess 把 run 当前工作副本挂着的仓库送进交汇校验；
// 尚未建副本或副本未挂仓库时没有可校验对象（放行）。
func (s *Service) enforcePreparedRepoAccess(ctx context.Context, wsID string, run sqlc.Run) error {
	if run.UnitID == nil || *run.UnitID == "" {
		return nil
	}
	u, err := s.q().GetWorkspaceUnit(ctx, sqlc.GetWorkspaceUnitParams{WorkspaceID: wsID, ID: *run.UnitID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // 副本已回收：不阻断幂等重放
		}
		return newError(httpStatusInternal, "get_unit", err.Error())
	}
	if u.RepoID == nil || *u.RepoID == "" {
		return nil
	}
	return s.enforceRunRepoAccess(ctx, s.q(), wsID, run, *u.RepoID)
}

// enforceRunRepoAccess 是"run 涉及的 repo 必须在 project_repo 内才放行"的唯一
// 服务层落点（SPEC-P1-03 §9：agent 可达范围强制于 run.prepare；
// RegisterPR 登记证据时复用同一函数）。
//
// 规则（对齐 authz.reach 的默认拒绝语义与既有 reach 测试）：
//   - issue 未挂项目、或项目尚未声明任何仓库绑定：维持 P1a 现状放行
//     （最小 RBAC 不阻断没有 project_repo 数据的存量流程）；
//   - 项目声明了绑定：repo 必须命中 project_repo，否则 403 repo_not_in_project；
//   - 同时 run 的执行 agent 必须经 agent_reach_policy 被授予该 repo
//     （ReachDecide 单点求值），否则 403 repo_reach_denied。
func (s *Service) enforceRunRepoAccess(ctx context.Context, q *sqlc.Queries, wsID string, run sqlc.Run, repoID string) error {
	if strings.TrimSpace(repoID) == "" {
		return nil
	}
	iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: run.IssueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("run", run.ID)
		}
		return newError(httpStatusInternal, "get_issue", err.Error())
	}
	if iss.ProjectID == nil || *iss.ProjectID == "" {
		return nil
	}
	n, err := q.CountProjectRepos(ctx, sqlc.CountProjectReposParams{
		WorkspaceID: wsID, ProjectID: *iss.ProjectID,
	})
	if err != nil {
		return newError(httpStatusInternal, "count_project_repos", err.Error())
	}
	if n == 0 {
		return nil
	}
	bound, err := q.ExistsProjectRepo(ctx, sqlc.ExistsProjectRepoParams{
		WorkspaceID: wsID, ProjectID: *iss.ProjectID, RepoID: repoID,
	})
	if err != nil {
		return newError(httpStatusInternal, "exists_project_repo", err.Error())
	}
	if !bound {
		return newError(http.StatusForbidden, "repo_not_in_project",
			"run 涉及的仓库未绑定到该 issue 所属项目（project_repo 白名单默认拒绝）")
	}
	dec, err := ReachDecide(ctx, q, authz.Subject{
		ActorType: string(domain.ActorAgent), ActorID: run.AgentID, WorkspaceID: wsID,
	}, "repo", repoID)
	if err != nil {
		return newError(httpStatusInternal, "reach_decide", err.Error())
	}
	if !dec.Allowed {
		return newError(http.StatusForbidden, "repo_reach_denied",
			"run 的执行 agent 未被 agent_reach_policy 授予该仓库")
	}
	return nil
}
