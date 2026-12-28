package service

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// CreateIssueInput 是建需求入参。Status 为空时取 "todo"。
type CreateIssueInput struct {
	ProjectID   string
	Title       string
	Description string
	Status      string
	Priority    string
	Acceptance  string
	CIMode      string
	Assignee    AssigneeInput
	// Source 只允许服务端流程填（MISON-48）：HTTP 请求口不再收这个字段，
	// 建单入口缺省 manual；im/webhook/autopilot 由对应服务端流程在 createIssueInTx
	// 直连时显式传入，任何调用方都不能自报来源换后续按来源收窄的判定与留痕。
	Source string
}

// AssigneeInput 是指派入参；Type 为空或 "none" 表示不指派。
type AssigneeInput struct {
	Type string
	ID   string
}

// CreateIssue 建需求：分配 workspace 内递增 number、校验状态与指派对象、写审计（同事务）。
func (s *Service) CreateIssue(ctx context.Context, sub authz.Subject, in CreateIssueInput) (sqlc.Issue, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Issue{}, err
	}
	if err := s.authorize(ctx, sub, "create", "issue", ""); err != nil {
		return sqlc.Issue{}, err
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return sqlc.Issue{}, errInvalid("title_required", "标题不能为空")
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "todo"
	}
	ciMode := strings.TrimSpace(in.CIMode)
	if ciMode == "" {
		ciMode = "ci"
	}
	if ciMode != "ci" && ciMode != "none" {
		return sqlc.Issue{}, errInvalid("invalid_ci_mode", "ci_mode 只能是 ci|none")
	}
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "manual"
	}

	var out sqlc.Issue
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		iss, err := s.createIssueInTx(ctx, tx, q, wsID, sub, in, status, ciMode, source)
		if err != nil {
			return err
		}
		out = iss
		return nil
	})
	return out, err
}

// createIssueInTx 在调用方已锁链的事务里建需求（number 分配、枚举校验、审计同事务）。
// CreateIssue 与 MISON-35 的 IM 建单共用这份主体，避免两条路径对「什么算合法 issue」
// 出现口径漂移；status/ciMode/source 由调用方完成默认值收敛后传入。
func (s *Service) createIssueInTx(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	in CreateIssueInput, status, ciMode, source string,
) (sqlc.Issue, error) {
	if err := checkIssueStatus(ctx, q, wsID, status, sub); err != nil {
		return sqlc.Issue{}, err
	}
	if in.ProjectID != "" {
		// 私有项目对不可见调用者不存在：挂单只能挂到自己读得到的项目。
		if _, err := guardProject(ctx, q, wsID, sub, in.ProjectID); err != nil {
			return sqlc.Issue{}, err
		}
	}
	assigneeType, assigneeID, err := resolveAssignee(ctx, q, wsID, in.Assignee, sub)
	if err != nil {
		return sqlc.Issue{}, err
	}
	number, err := q.NextIssueNumber(ctx, wsID)
	if err != nil {
		return sqlc.Issue{}, newError(httpStatusInternal, "issue_number", "分配 issue number 失败: "+err.Error())
	}
	iss, err := q.CreateIssue(ctx, sqlc.CreateIssueParams{
		ID: ids.New(), WorkspaceID: wsID, Number: int64(number), Title: strings.TrimSpace(in.Title),
		Description: in.Description, Status: status,
		AssigneeType: assigneeType, AssigneeID: assigneeID,
		ProjectID: optStr(in.ProjectID), Priority: optStr(in.Priority),
		Acceptance: in.Acceptance, CiMode: ciMode, Source: source,
		OriginatorUserID: optStr(sub.ActorID),
	})
	if err != nil {
		if isUniqueViolation(err) {
			return sqlc.Issue{}, errConflict("number_taken", "issue number 冲突，请重试")
		}
		if isCheckViolation(err) {
			return sqlc.Issue{}, errInvalid("invalid_field", "字段取值不在枚举内")
		}
		return sqlc.Issue{}, newError(httpStatusInternal, "create_issue", err.Error())
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub,
		"issue.create", "issue", iss.ID, "", "",
		map[string]any{"number": iss.Number, "status": iss.Status, "title": iss.Title}); err != nil {
		return sqlc.Issue{}, err
	}
	return iss, nil
}

// GetIssue 读需求（带租户过滤）。
func (s *Service) GetIssue(ctx context.Context, sub authz.Subject, id string) (sqlc.Issue, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Issue{}, err
	}
	if err := s.authorize(ctx, sub, "read", "issue", id); err != nil {
		return sqlc.Issue{}, err
	}
	iss, err := s.q().GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Issue{}, errNotFound("issue", id)
		}
		return sqlc.Issue{}, newError(httpStatusInternal, "get_issue", err.Error())
	}
	// MISON-14：私有项目下的 issue 对非成员按不存在处理。
	if err := guardIssue(ctx, s.q(), wsID, sub, iss); err != nil {
		return sqlc.Issue{}, err
	}
	return iss, nil
}

// ListIssues 列需求；projectID/status/assigneeID 为空即不过滤。q 非空时按
// search_text 的 trigram 子串匹配（MISON-27，服务端转义 LIKE 元字符），命中结果按
// 相关度优先、(number DESC, id) 收尾，保证分页稳定。
func (s *Service) ListIssues(ctx context.Context, sub authz.Subject, projectID, status, assigneeID, q string, limit, offset int32) ([]sqlc.Issue, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "issue", ""); err != nil {
		return nil, err
	}
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	qArg, patternArg := searchArgs(q)
	rows, err := s.q().ListIssues(ctx, sqlc.ListIssuesParams{
		WorkspaceID: wsID, Limit: clampLimit(limit), Offset: offset,
		ProjectID: optStr(projectID), Status: optStr(status), AssigneeID: optStr(assigneeID),
		ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
		QPattern: patternArg, Q: qArg,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_issues", err.Error())
	}
	return rows, nil
}

// UpdateIssue 改需求正文类字段（状态与指派走各自端点）。
func (s *Service) UpdateIssue(ctx context.Context, sub authz.Subject, id string, in CreateIssueInput) (sqlc.Issue, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Issue{}, err
	}
	if err := s.authorize(ctx, sub, "update", "issue", id); err != nil {
		return sqlc.Issue{}, err
	}
	if in.Title == "" && in.Description == "" && in.Acceptance == "" && in.Priority == "" && in.CIMode == "" && in.ProjectID == "" {
		return sqlc.Issue{}, errInvalid("empty_update", "没有要改的字段")
	}
	var out sqlc.Issue
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		prev, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", id)
			}
			return newError(httpStatusInternal, "get_issue", err.Error())
		}
		// MISON-14：写路径同样收紧；换项目还要保证目标项目可见。
		if err := guardIssue(ctx, q, wsID, sub, prev); err != nil {
			return err
		}
		if in.ProjectID != "" && in.ProjectID != derefStr(prev.ProjectID) {
			// MISON-48：跨项目移动 = 临场换 Verifier。验收门的第二路评审人按 issue
			// **现行**项目实时解析（acceptance.go projectVerifierFor），实现方把单挪到
			// 另一个项目就能换那边配好的 Verifier——正是 acceptance.go 里写死要禁止的
			// 「临场指派」的另一半（挪 issue 而不是改 verifier_agent_id）。按
			// gate.trust_config 级确认（user-only + owner/admin）；同项目内改正文不受限。
			if err := s.authorize(ctx, sub, authz.VerbGateTrust, "issue", id); err != nil {
				return err
			}
			if _, err := guardProject(ctx, q, wsID, sub, in.ProjectID); err != nil {
				return err
			}
		}
		if in.CIMode != "" && in.CIMode != "ci" && in.CIMode != "none" {
			return errInvalid("invalid_ci_mode", "ci_mode 只能是 ci|none")
		}
		iss, err := q.UpdateIssue(ctx, sqlc.UpdateIssueParams{
			WorkspaceID: wsID, ID: id,
			Title: optStr(in.Title), Description: optStr(in.Description),
			Acceptance: optStr(in.Acceptance), Priority: optStr(in.Priority),
			ProjectID: optStr(in.ProjectID), CiMode: optStr(in.CIMode),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", id)
			}
			if isCheckViolation(err) {
				return errInvalid("invalid_field", "字段取值不在枚举内")
			}
			return newError(httpStatusInternal, "update_issue", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"issue.update", "issue", iss.ID, "", "",
			map[string]any{"title": iss.Title, "ci_mode": iss.CiMode}); err != nil {
			return err
		}
		out = iss
		return nil
	})
	return out, err
}

// SetIssueStatus 改需求状态。done 类状态只能由人类推进（SPEC-P1-03 §1）；
// 非法状态 key 直接 400，不静默写入。
func (s *Service) SetIssueStatus(ctx context.Context, sub authz.Subject, id, status, reason string) (sqlc.Issue, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Issue{}, err
	}
	if err := s.authorize(ctx, sub, "update", "issue", id); err != nil {
		return sqlc.Issue{}, err
	}
	status = strings.TrimSpace(status)
	if status == "" {
		return sqlc.Issue{}, errInvalid("status_required", "status 不能为空")
	}
	var out sqlc.Issue
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		st, err := q.GetIssueStatus(ctx, sqlc.GetIssueStatusParams{WorkspaceID: wsID, Key: status})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errInvalid("unknown_status", "该 workspace 没有状态 "+status)
			}
			return newError(httpStatusInternal, "get_issue_status", err.Error())
		}
		if st.Category == "done" && sub.ActorType != string(domain.ActorUser) {
			return errForbidden("actor_not_allowed", "只有 user 可以把需求置为已完成")
		}
		prev, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", id)
			}
			return newError(httpStatusInternal, "get_issue", err.Error())
		}
		if err := guardIssue(ctx, q, wsID, sub, prev); err != nil {
			return err
		}
		iss, err := q.UpdateIssueStatus(ctx, sqlc.UpdateIssueStatusParams{
			WorkspaceID: wsID, ID: id, Status: status,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", id)
			}
			return newError(httpStatusInternal, "update_issue_status", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"issue.status", "issue", iss.ID, "", reason,
			map[string]any{"from": prev.Status, "to": iss.Status, "category": st.Category}); err != nil {
			return err
		}
		// MISON-36：状态变更回推到原群（群派活的人要看得到下文）。只对存在
		// direction='in' 绑定的 issue 生效，未绑定零行；snippet 存 from|to，
		// 中文状态名由投递侧按 workspace 定义实时渲染。
		if prev.Status != iss.Status {
			if err := s.enqueueFeishuChatTx(ctx, q, wsID, iss.ID, iss.Number, iss.Title,
				"", feishuOutboundKindStatus, prev.Status+"|"+iss.Status); err != nil {
				return err
			}
		}
		out = iss
		return nil
	})
	return out, err
}

// AssignIssue 指派/取消指派需求。
func (s *Service) AssignIssue(ctx context.Context, sub authz.Subject, id string, in AssigneeInput, reason string) (sqlc.Issue, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Issue{}, err
	}
	if err := s.authorize(ctx, sub, "update", "issue", id); err != nil {
		return sqlc.Issue{}, err
	}
	var out sqlc.Issue
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		iss0, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", id)
			}
			return newError(httpStatusInternal, "get_issue", err.Error())
		}
		if err := guardIssue(ctx, q, wsID, sub, iss0); err != nil {
			return err
		}
		assigneeType, assigneeID, err := resolveAssignee(ctx, q, wsID, in, sub)
		if err != nil {
			return err
		}
		iss, err := q.UpdateIssueAssignee(ctx, sqlc.UpdateIssueAssigneeParams{
			WorkspaceID: wsID, ID: id, AssigneeType: assigneeType, AssigneeID: assigneeID,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", id)
			}
			if isCheckViolation(err) {
				return errInvalid("invalid_assignee", "assignee_type 只能是 user|agent|squad")
			}
			return newError(httpStatusInternal, "assign_issue", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"issue.assign", "issue", iss.ID, "", reason,
			map[string]any{"assignee_type": derefStr(iss.AssigneeType), "assignee_id": derefStr(iss.AssigneeID)}); err != nil {
			return err
		}
		out = iss
		return nil
	})
	return out, err
}

// RequestIssueReview 标记需求进入待评审（run 进 review 时由服务端调用）。
func (s *Service) RequestIssueReview(ctx context.Context, tx pgx.Tx, ws, issueID string) error {
	q := sqlc.New(tx)
	_, err := q.IssueRequestReview(ctx, sqlc.IssueRequestReviewParams{WorkspaceID: ws, ID: issueID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return newError(httpStatusInternal, "issue_review", err.Error())
	}
	return nil
}

// DeleteIssue 软删需求。
func (s *Service) DeleteIssue(ctx context.Context, sub authz.Subject, id string) (sqlc.Issue, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Issue{}, err
	}
	if err := s.authorize(ctx, sub, "delete", "issue", id); err != nil {
		return sqlc.Issue{}, err
	}
	var out sqlc.Issue
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		iss0, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", id)
			}
			return newError(httpStatusInternal, "get_issue", err.Error())
		}
		if err := guardIssue(ctx, q, wsID, sub, iss0); err != nil {
			return err
		}
		iss, err := q.SoftDeleteIssue(ctx, sqlc.SoftDeleteIssueParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", id)
			}
			return newError(httpStatusInternal, "delete_issue", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"issue.delete", "issue", iss.ID, "", "", nil); err != nil {
			return err
		}
		out = iss
		return nil
	})
	return out, err
}

// ListIssueStatuses 返回该空间的可用状态 key。
func (s *Service) ListIssueStatuses(ctx context.Context, sub authz.Subject) ([]sqlc.IssueStatus, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	rows, err := s.q().ListIssueStatuses(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_issue_statuses", err.Error())
	}
	return rows, nil
}

func checkIssueStatus(ctx context.Context, q *sqlc.Queries, ws, status string, sub authz.Subject) error {
	// 状态目录可能还没铺（空间由 identity 侧创建）：先幂等补齐再判定，
	// 否则第一个建需求的请求会因为目录缺失被误判成 unknown_status。
	if err := ensureIssueStatuses(ctx, q, ws); err != nil {
		return err
	}
	st, err := q.GetIssueStatus(ctx, sqlc.GetIssueStatusParams{WorkspaceID: ws, Key: status})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errInvalid("unknown_status", "该 workspace 没有状态 "+status)
		}
		return newError(httpStatusInternal, "get_issue_status", err.Error())
	}
	if st.Category == "done" && sub.ActorType != string(domain.ActorUser) {
		return errForbidden("actor_not_allowed", "只有 user 可以把需求建成已完成")
	}
	return nil
}

// resolveAssignee 校验指派对象存在，返回可写库的指针字段。
func resolveAssignee(ctx context.Context, q *sqlc.Queries, ws string, in AssigneeInput, sub authz.Subject) (*string, *string, error) {
	typ := strings.TrimSpace(in.Type)
	id := strings.TrimSpace(in.ID)
	if typ == "" || typ == "none" {
		if id != "" {
			return nil, nil, errInvalid("assignee_unexpected", "assignee_type=none 时不能带 assignee_id")
		}
		return nil, nil, nil
	}
	switch typ {
	case "agent":
		ag, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: ws, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, errNotFound("agent", id)
			}
			return nil, nil, newError(httpStatusInternal, "get_agent", err.Error())
		}
		return &typ, &ag.ID, nil
	case "user":
		u, err := q.GetUser(ctx, id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, errNotFound("user", id)
			}
			return nil, nil, newError(httpStatusInternal, "get_user", err.Error())
		}
		return &typ, &u.ID, nil
	case "squad":
		// squad 是团队编队占位（P2 才建实体），这里只接受形态正确的 id，不校验存在性。
		if id == "" {
			return nil, nil, errInvalid("assignee_required", "assignee_id 不能为空")
		}
		return &typ, &id, nil
	default:
		return nil, nil, errInvalid("invalid_assignee_type", "assignee_type 只能是 none|user|agent|squad")
	}
}
