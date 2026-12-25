package service

// MISON-18（M5-C）：软性预算告警（SPEC-P1-03 §1 GET/PUT /budget、SPEC-P1-01 §6 度量）。
//
// 三条钉死的口径：
//   - 软性：预算不参与任何 run 门禁——超限只进台账（budget_alert）+ 发通知，
//     run 照常排队、上报、走状态机；本文件没有任何读路径被触发/执行链引用。
//   - 恰好一次：告警以 (budget_id, period_start, level) 唯一台账占位，
//     插入成功才发通知；同一期同一阈值的后续用量、重放上报都不会二次打扰。
//   - 未知价不折算：spent = SUM(run_usage.cost_microusd)，cost 为 NULL 的
//     未知价用量不进聚合，has_unknown_cost 只透出标记（与成本归因同口径）。
//
// 触发点在 daemon 用量上报事务内（daemonio.go ReportRunUsage → evaluateBudgetAlertsTx）：
// 消耗只在 run_usage 累加时增长，这是唯一不漏计量的挂点；与通知同事务，
// 告警写失败整体回滚，不存在"钱超了却没人知道"的静默中间态。
//
// 受众 = workspace owner/admin（预算是治理配置，超支先由拍板的人知道）；
// 复用 MISON-17 的投递规矩：按 user_notify_pref(channel=inapp, kind) 判静音。
//
// 金额口径：limit_microusd 有上限 CHECK（≤9e15 微美元），limit*warn_pct 在
// int64 内不溢出；spent 侧不做乘法（over 直接比 spent>=limit），故比较全程安全。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

const (
	budgetPeriodMonthly = "monthly"
	budgetPeriodTotal   = "total"

	budgetStateNormal = "normal"
	budgetStateWarn   = "warn"
	budgetStateOver   = "over"

	auditBudgetUpdate = "budget.update"
	auditBudgetDelete = "budget.delete"

	// budgetLimitMax 与迁移 0007 的 CHECK 对齐；budgetWarnDefault 是 SPEC 的 80%。
	budgetLimitMax    = int64(9_000_000_000_000_000)
	budgetWarnDefault = int32(80)
	budgetWarnPctMax  = int32(100)
)

// totalPeriodStart 是 total 期的台账周期键：全量只有一个期，固定用 epoch。
var totalPeriodStart = time.Unix(0, 0).UTC()

// BudgetInput 是 PUT /budget 的归一化入参（空值按默认补齐，非法值显式 400）。
type BudgetInput struct {
	Scope         string
	ProjectID     string
	Period        string
	LimitMicrousd int64
	WarnPct       int32
	Enabled       *bool
}

// BudgetView 是预算行 + 当期消耗与状态（Web 进度条直接读这个）。
type BudgetView struct {
	ID             string `json:"id"`
	Scope          string `json:"scope"`
	ProjectID      string `json:"project_id,omitempty"`
	ProjectName    string `json:"project_name,omitempty"`
	Period         string `json:"period"`
	LimitMicrousd  int64  `json:"limit_microusd"`
	WarnPct        int32  `json:"warn_pct"`
	Enabled        bool   `json:"enabled"`
	SpentMicrousd  int64  `json:"spent_microusd"`
	HasUnknownCost bool   `json:"has_unknown_cost"`
	// State 取 normal|warn|over：由当期消耗推导；本期台账已发过更高级别时
	// 只升不降（告警是事实，不因后续统计口径变化被回收）。
	State string `json:"state"`
}

// budgetPeriodStart 返回预算当期的时间下界：monthly = 当期 UTC 月初，
// total = epoch 常量（同时用作台账 period_start 键）。
func budgetPeriodStart(period string, now time.Time) time.Time {
	if period == budgetPeriodTotal {
		return totalPeriodStart
	}
	y, m, _ := now.UTC().Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
}

// budgetCrossedLevel 返回当期消耗已触达的最高阈值级别（空串 = 未触达）。
// 一次上报哪怕从 0 直接冲过 limit，也只按最高级 over 告一次警——
// over 的文案含超支金额，不需要再补一条 warn 重复打扰。
func budgetCrossedLevel(spent, limitMicrousd int64, warnPct int32) string {
	warnAmount := limitMicrousd * int64(warnPct) / 100
	switch {
	case spent >= limitMicrousd:
		return budgetStateOver
	case spent >= warnAmount:
		return budgetStateWarn
	}
	return ""
}

func budgetLevelRank(level string) int {
	switch level {
	case budgetStateOver:
		return 2
	case budgetStateWarn:
		return 1
	}
	return 0
}

// SetBudget upsert workspace 级或项目级预算。仅 owner/admin 的真人（Gate 收口），
// 与审计同事务；PUT 语义 = 存在即整体覆盖阈值配置，不存在即创建。
func (s *Service) SetBudget(ctx context.Context, sub authz.Subject, in BudgetInput) (BudgetView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return BudgetView{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbBudgetManage, "budget", ""); err != nil {
		return BudgetView{}, err
	}
	scope := in.Scope
	if scope != "workspace" && scope != "project" {
		return BudgetView{}, errInvalid("invalid_scope", "scope 只能是 workspace|project")
	}
	period := in.Period
	if period == "" {
		period = budgetPeriodMonthly
	}
	if period != budgetPeriodMonthly && period != budgetPeriodTotal {
		return BudgetView{}, errInvalid("invalid_period", "period 只能是 monthly|total")
	}
	if in.LimitMicrousd < 1 || in.LimitMicrousd > budgetLimitMax {
		return BudgetView{}, errInvalid("invalid_limit",
			"limit_microusd 需在 1..9000000000000000（微美元）")
	}
	warnPct := in.WarnPct
	if warnPct == 0 {
		warnPct = budgetWarnDefault
	}
	if warnPct < 1 || warnPct > budgetWarnPctMax {
		return BudgetView{}, errInvalid("invalid_warn_pct", "warn_pct 需在 1..100")
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	projectID := in.ProjectID
	if scope == "workspace" {
		projectID = ""
	}

	var view BudgetView
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		var row sqlc.Budget
		projectName := ""
		switch scope {
		case "workspace":
			created, uerr := q.UpsertWorkspaceBudget(ctx, sqlc.UpsertWorkspaceBudgetParams{
				ID: ids.New(), WorkspaceID: wsID, Period: period,
				LimitMicrousd: in.LimitMicrousd, WarnPct: warnPct, Enabled: enabled,
				CreatedBy: optStr(sub.ActorID),
			})
			if uerr != nil {
				return newError(httpStatusInternal, "upsert_workspace_budget", uerr.Error())
			}
			row = created
		case "project":
			if projectID == "" {
				return errInvalid("project_required", "project 级预算必须带 project_id")
			}
			prj, perr := q.GetProjectAnyState(ctx, sqlc.GetProjectAnyStateParams{
				WorkspaceID: wsID, ID: projectID,
			})
			if errors.Is(perr, pgx.ErrNoRows) {
				// 不存在与跨空间同报 404，不泄露他空间项目存在性（MISON-14 口径）。
				return errNotFound("project", projectID)
			}
			if perr != nil {
				return newError(httpStatusInternal, "get_project", perr.Error())
			}
			if prj.DeletedAt != nil {
				return errNotFound("project", projectID)
			}
			created, uerr := q.UpsertProjectBudget(ctx, sqlc.UpsertProjectBudgetParams{
				ID: ids.New(), WorkspaceID: wsID, ProjectID: optStr(projectID), Period: period,
				LimitMicrousd: in.LimitMicrousd, WarnPct: warnPct, Enabled: enabled,
				CreatedBy: optStr(sub.ActorID),
			})
			if uerr != nil {
				return newError(httpStatusInternal, "upsert_project_budget", uerr.Error())
			}
			row = created
			projectName = prj.Name
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub, auditBudgetUpdate, "budget", row.ID, "", "",
			map[string]any{
				"scope": row.Scope, "project_id": derefStr(row.ProjectID), "period": row.Period,
				"limit_microusd": row.LimitMicrousd, "warn_pct": row.WarnPct, "enabled": row.Enabled,
			}); aerr != nil {
			return aerr
		}
		v, verr := s.budgetView(ctx, q, wsID, row, projectName)
		if verr != nil {
			return verr
		}
		view = v
		return nil
	})
	if err != nil {
		return BudgetView{}, err
	}
	return view, nil
}

// ListBudgets 读当前空间全部预算 + 当期消耗与状态。读取面收窄私有项目
// （MISON-29 谓词）：非成员看不到私有项目的预算行，workspace 级全员可读。
func (s *Service) ListBudgets(ctx context.Context, sub authz.Subject) ([]BudgetView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "budget", ""); err != nil {
		return nil, err
	}
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	rows, err := s.q().ListBudgetsVisible(ctx, sqlc.ListBudgetsVisibleParams{
		WorkspaceID: wsID, ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_budgets", err.Error())
	}
	ledger, err := s.q().ListBudgetAlertsForPeriods(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_budget_alerts", err.Error())
	}
	out := make([]BudgetView, 0, len(rows))
	for _, r := range rows {
		v, verr := s.budgetViewRow(ctx, s.q(), wsID, r.Budget, r.ProjectName, ledger)
		if verr != nil {
			return nil, verr
		}
		out = append(out, v)
	}
	return out, nil
}

// DeleteBudget 删除预算配置（连带台账随 FK 级联）。同 PUT：仅 owner/admin 真人，写审计。
// 已发出的站内通知不回撤——那是历史事实；下期从零开始。
func (s *Service) DeleteBudget(ctx context.Context, sub authz.Subject, budgetID string) error {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return err
	}
	if err := s.authorize(ctx, sub, authz.VerbBudgetManage, "budget", ""); err != nil {
		return err
	}
	return s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		b, err := q.GetBudget(ctx, sqlc.GetBudgetParams{WorkspaceID: wsID, ID: budgetID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("budget", budgetID)
		}
		if err != nil {
			return newError(httpStatusInternal, "get_budget", err.Error())
		}
		res, err := q.DeleteBudget(ctx, sqlc.DeleteBudgetParams{WorkspaceID: wsID, ID: budgetID})
		if err != nil {
			return newError(httpStatusInternal, "delete_budget", err.Error())
		}
		if res.RowsAffected() == 0 {
			return errNotFound("budget", budgetID)
		}
		_, aerr := s.appendAudit(ctx, tx, wsID, sub, auditBudgetDelete, "budget", b.ID, "", "",
			map[string]any{"scope": b.Scope, "project_id": derefStr(b.ProjectID), "period": b.Period})
		return aerr
	})
}

// budgetView 组装单行预算的消耗与状态（projectName 为空时回读项目名）。
func (s *Service) budgetView(ctx context.Context, q *sqlc.Queries, wsID string,
	b sqlc.Budget, projectName string,
) (BudgetView, error) {
	return s.budgetViewRow(ctx, q, wsID, b, projectName, nil)
}

// budgetViewRow 是预算视图的共用装配：spent/has_unknown 按期查询，state 取
// "当期消耗推导级别 与 本期台账最高已发级别" 的较大者（告警事实不回收）。
func (s *Service) budgetViewRow(ctx context.Context, q *sqlc.Queries, wsID string,
	b sqlc.Budget, projectName string, ledger []sqlc.BudgetAlert,
) (BudgetView, error) {
	periodStart := budgetPeriodStart(b.Period, s.now())
	var since *time.Time
	if b.Period != budgetPeriodTotal {
		ps := periodStart
		since = &ps
	}
	projectID := derefStr(b.ProjectID)
	args := sqlc.BudgetSpendParams{WorkspaceID: wsID, Since: since}
	if b.Scope == "project" {
		pid := projectID
		args.ProjectID = &pid
	}
	sp, err := q.BudgetSpend(ctx, args)
	if err != nil {
		return BudgetView{}, newError(httpStatusInternal, "budget_spend", err.Error())
	}
	state := budgetCrossedLevel(sp.Spent, b.LimitMicrousd, b.WarnPct)
	for _, a := range ledger {
		if a.BudgetID == b.ID && a.PeriodStart.Equal(periodStart) && budgetLevelRank(a.Level) > budgetLevelRank(state) {
			state = a.Level
		}
	}
	if state == "" {
		state = budgetStateNormal
	}
	view := BudgetView{
		ID: b.ID, Scope: b.Scope, ProjectID: projectID, ProjectName: projectName,
		Period: b.Period, LimitMicrousd: b.LimitMicrousd, WarnPct: b.WarnPct,
		Enabled: b.Enabled, SpentMicrousd: sp.Spent, HasUnknownCost: sp.HasUnknown, State: state,
	}
	return view, nil
}

// evaluateBudgetAlertsTx 在一次用量入账后评估全部启用预算并触发软告警。
// 由 ReportRunUsage 在同一事务内调用：spent 读到的是刚累加后的值，
// 台账插入与站内通知同事务——要么都成，要么随上报一起回滚。
func (s *Service) evaluateBudgetAlertsTx(ctx context.Context, q *sqlc.Queries,
	wsID, runID string,
) error {
	budgets, err := q.ListBudgetsForWorkspace(ctx, wsID)
	if err != nil {
		return newError(httpStatusInternal, "list_budgets_alert", err.Error())
	}
	if len(budgets) == 0 {
		return nil // 没配预算：热路径零额外查询（上面的 SELECT 是走索引的存在性探测）。
	}
	projectID := ""
	if hasProjectBudget(budgets) {
		pid, perr := q.GetRunIssueProject(ctx, sqlc.GetRunIssueProjectParams{
			WorkspaceID: wsID, ID: runID,
		})
		if perr != nil && !errors.Is(perr, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "run_issue_project", perr.Error())
		}
		projectID = pid
	}
	for _, b := range budgets {
		bp := derefStr(b.ProjectID)
		if b.Scope == "project" && bp != projectID {
			continue // 项目级预算只评估本 run 归属项目的消耗
		}
		if err := s.fireBudgetAlertTx(ctx, q, wsID, b); err != nil {
			return err
		}
	}
	return nil
}

// budgetScopeLabel 给通知文案一个明确主语：空间 / 项目「名称」（名称缺失退化为"项目"）。
func budgetScopeLabel(scope, projectName string) string {
	if scope != "project" {
		return "空间"
	}
	if projectName == "" {
		return "项目"
	}
	return "项目「" + projectName + "」"
}

func hasProjectBudget(budgets []sqlc.Budget) bool {
	for _, b := range budgets {
		if b.Scope == "project" {
			return true
		}
	}
	return false
}

// fireBudgetAlertTx 评估单个预算的当期消耗；触达阈值且台账首次占位成功时，
// 给 workspace owner/admin 发站内通知（按偏好静音过滤）。
func (s *Service) fireBudgetAlertTx(ctx context.Context, q *sqlc.Queries,
	wsID string, b sqlc.Budget,
) error {
	periodStart := budgetPeriodStart(b.Period, s.now())
	var since *time.Time
	if b.Period != budgetPeriodTotal {
		ps := periodStart
		since = &ps
	}
	args := sqlc.BudgetSpendParams{WorkspaceID: wsID, Since: since}
	if b.Scope == "project" {
		pid := derefStr(b.ProjectID)
		args.ProjectID = &pid
	}
	sp, err := q.BudgetSpend(ctx, args)
	if err != nil {
		return newError(httpStatusInternal, "budget_spend_alert", err.Error())
	}
	level := budgetCrossedLevel(sp.Spent, b.LimitMicrousd, b.WarnPct)
	if level == "" {
		return nil
	}
	res, err := q.InsertBudgetAlert(ctx, sqlc.InsertBudgetAlertParams{
		ID: ids.New(), WorkspaceID: wsID, BudgetID: b.ID,
		PeriodStart: periodStart, Level: level, SpentMicrousd: sp.Spent,
	})
	if err != nil {
		return newError(httpStatusInternal, "insert_budget_alert", err.Error())
	}
	if res.RowsAffected() == 0 {
		return nil // 本期该阈值已告过警：台账唯一键挡重放，恰好一次。
	}
	s.metrics.ObserveBudgetAlert(level)
	if err := s.notifyBudgetAdminsTx(ctx, q, wsID, b, periodStart, level, sp.Spent); err != nil {
		return err
	}
	return nil
}

// notifyBudgetAdminsTx 复用 MISON-17 的投递规矩（kind 静音 + CreateNotification）。
// ref 快照带展示所需的最小事实，收件箱不回查预算表。
func (s *Service) notifyBudgetAdminsTx(ctx context.Context, q *sqlc.Queries,
	wsID string, b sqlc.Budget, periodStart time.Time, level string, spent int64,
) error {
	kind := domain.NotifyBudgetWarn
	if level == budgetStateOver {
		kind = domain.NotifyBudgetOver
	}
	recipients, err := q.ListBudgetAdminUserIDs(ctx, wsID)
	if err != nil {
		return newError(httpStatusInternal, "budget_admins", err.Error())
	}
	projectName := ""
	if b.Scope == "project" {
		if prj, perr := q.GetProjectAnyState(ctx, sqlc.GetProjectAnyStateParams{
			WorkspaceID: wsID, ID: derefStr(b.ProjectID),
		}); perr == nil {
			projectName = prj.Name
		} else if !errors.Is(perr, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "budget_project_name", perr.Error())
		}
	}
	// reason 直读进收件箱（B 的展示口径）：金额、阈值与"软性"定性一眼看全。
	reason := fmt.Sprintf("%s预算本期已用 %d / 上限 %d 微美元，越过 %d%% 预警线（软性告警，不拦截 run）",
		budgetScopeLabel(b.Scope, projectName), spent, b.LimitMicrousd, b.WarnPct)
	if level == budgetStateOver {
		reason = fmt.Sprintf("%s预算本期已用 %d / 上限 %d 微美元，超出预算（软性告警，不拦截 run）",
			budgetScopeLabel(b.Scope, projectName), spent, b.LimitMicrousd)
	}
	ref, err := marshalJSON(map[string]any{
		"budget_id":      b.ID,
		"scope":          b.Scope,
		"project_id":     derefStr(b.ProjectID),
		"project_name":   projectName,
		"period":         b.Period,
		"period_start":   periodStart.UTC().Format(time.RFC3339),
		"level":          level,
		"spent_microusd": spent,
		"limit_microusd": b.LimitMicrousd,
		"warn_pct":       b.WarnPct,
		"reason":         reason,
	})
	if err != nil {
		return newError(httpStatusInternal, "encode_budget_ref", err.Error())
	}
	for _, uid := range recipients {
		muted, err := inboxKindMuted(ctx, q, wsID, uid, kind)
		if err != nil {
			return err
		}
		if muted {
			continue
		}
		if _, err := q.CreateNotification(ctx, sqlc.CreateNotificationParams{
			ID: ids.New(), WorkspaceID: wsID, UserID: uid, Kind: kind, Ref: ref,
		}); err != nil {
			return newError(httpStatusInternal, "budget_notification", err.Error())
		}
	}
	// MISON-36：预算告警同步启用飞书私聊渠道（pref 开启且有身份映射才投，
	// 静默回落站内）；渠道判定独立于上面的 inapp 静音。
	return s.enqueueFeishuDMsTx(ctx, q, wsID, recipients, "", 0, "", "", kind, reason)
}
