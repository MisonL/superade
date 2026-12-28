package service

// trigger-preview（SPEC-P1-03 §5 / ADR-011 可解释路由）：发布前回答"谁会跑/谁不跑"。
// 判定与 CreateComment 的 resolveTriggers 逐条镜像——同一段 domain.ActionFor、同一套
// coalesce/steer 配额口径，保证预览与实际 trigger_outcome 不说两套话；
// 一致性由 TestPreviewMatchesOutcomes（handler 集成测试，PG）逐场景对账。
// 与写路径的差别只有两点：预览不落任何写、写路径会 409 的状态冲突在这里降级为
// conflicts 数组返回（预览的目的正是提前暴露冲突，不能自己先报错）。

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// PreviewInput 是 trigger-preview 入参（SPEC-P1-03 §5 契约）。
// EditingCommentID 为编辑既有评论时的原 id，最小集接受但暂不参与判定。
type PreviewInput struct {
	Body             string
	Mentions         []MentionInput
	Intent           string
	SteerRunID       string
	EditingCommentID string
}

// PreviewTarget 是一条"发布后会发生什么"的路由预测。
type PreviewTarget struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Action ∈ wake|steer|block|notify|none（domain.Action 词汇表）。
	Action string `json:"action"`
	// Outcome 与 trigger_outcome.outcome 同枚举；不产生 outcome 时为空。
	Outcome string `json:"outcome,omitempty"`
	// ReasonCode 与 trigger_outcome.reason_code 同口径。
	ReasonCode string `json:"reason_code,omitempty"`
	Note       string `json:"note,omitempty"`
}

// PreviewConflict 是"若现在发布，这条会被拒绝"的预告（对应写路径的 400/409）。
type PreviewConflict struct {
	Kind    string `json:"kind"`
	ID      string `json:"id,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// PreviewResult 是 trigger-preview 出参 {targets, conflicts}。
type PreviewResult struct {
	Targets   []PreviewTarget   `json:"targets"`
	Conflicts []PreviewConflict `json:"conflicts"`
}

// PreviewCommentTriggers 只读推导一次评论发布的唤醒结果，不产生任何写入。
func (s *Service) PreviewCommentTriggers(ctx context.Context, sub authz.Subject, issueID string, in PreviewInput) (PreviewResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return PreviewResult{}, err
	}
	if err := s.authorize(ctx, sub, "read", "comment", ""); err != nil {
		return PreviewResult{}, err
	}
	res := PreviewResult{Targets: []PreviewTarget{}, Conflicts: []PreviewConflict{}}
	if strings.TrimSpace(issueID) == "" {
		return res, errInvalid("issue_required", "issue_id 必填")
	}
	intent := strings.TrimSpace(in.Intent)
	if intent != "" && !domain.ValidIntent(intent) {
		return res, errInvalid("invalid_intent", "intent 不在词表内: "+intent)
	}
	q := s.q()
	iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: issueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return res, errNotFound("issue", issueID)
		}
		return res, newError(httpStatusInternal, "get_issue", err.Error())
	}
	// MISON-14：预览与实际发布一致——私有项目 issue 对非成员不可见，预览也 404。
	if err := guardIssue(ctx, q, wsID, sub, iss); err != nil {
		return res, err
	}
	activeRuns, err := q.ListRunsByIssue(ctx, sqlc.ListRunsByIssueParams{WorkspaceID: wsID, IssueID: issueID})
	if err != nil {
		return res, newError(httpStatusInternal, "list_issue_runs", err.Error())
	}
	findRun := func(id string) (sqlc.Run, bool) {
		for _, r := range activeRuns {
			if r.ID == id {
				return r, true
			}
		}
		return sqlc.Run{}, false
	}

	// 目标集合与去重口径与 resolveTriggers 完全一致。
	var targets []MentionInput
	for _, m := range in.Mentions {
		switch m.Kind {
		case "agent", "user", "run":
			targets = append(targets, m)
		default:
			return res, errInvalid("invalid_mention_kind", "mention.kind 只能是 agent|user|run")
		}
	}
	if in.SteerRunID != "" {
		targets = append(targets, MentionInput{Kind: "run", ID: in.SteerRunID})
	}
	seen := map[string]bool{}
	uniq := make([]MentionInput, 0, len(targets))
	for _, m := range targets {
		k := m.Kind + ":" + m.ID
		if seen[k] {
			continue
		}
		seen[k] = true
		uniq = append(uniq, m)
	}

	for _, tgt := range uniq {
		var (
			run sqlc.Run
			ok  bool
		)
		if tgt.Kind == "run" {
			run, ok = findRun(tgt.ID)
			if !ok {
				other, err := q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: tgt.ID})
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return res, errNotFound("run", tgt.ID)
					}
					return res, newError(httpStatusInternal, "get_run", err.Error())
				}
				res.Conflicts = append(res.Conflicts, PreviewConflict{
					Kind: "run", ID: other.ID, Code: "run_not_active",
					Message: "目标 run 不在未终态集合内（当前 " + other.State + "）",
				})
				continue
			}
		}
		// intent 为空表示纯留痕评论：写路径不产生任何 outcome，预览同样为空。
		if intent == "" {
			continue
		}
		action := domain.ActionFor(domain.Intent(intent), ok && tgt.Kind == "run")
		switch action {
		case domain.ActionNone, domain.ActionNotify:
			// notify / ready_to_merge：只留痕或通知人，不起 run（写路径无 outcome）。
			res.Targets = append(res.Targets, PreviewTarget{
				ID: tgt.ID, Kind: tgt.Kind, Action: string(action),
				Note: "不起 run：该意图按唤醒三分法只留痕/通知",
			})
		case domain.ActionSteer:
			if err := s.previewSteer(ctx, sub, q, wsID, tgt, run, &res); err != nil {
				return res, err
			}
		case domain.ActionBlock:
			// MISON-48：与 resolveTriggers 的 inquire 归属门同口径——非相关方主体
			// （agent 对他人 run）写路径整条 403，预览必须报冲突而不是画一个发不出去的块。
			if !domain.SteerActorAllowed(sub.ActorType, sub.ActorID, run.AgentID) {
				res.Conflicts = append(res.Conflicts, PreviewConflict{
					Kind: "run", ID: run.ID, Code: "block_actor_not_allowed",
					Message: "只有人或该 run 自己的 agent 可以 inquire 阻塞它；跨 agent 请改用普通评论/@ 提醒",
				})
				continue
			}
			res.Targets = append(res.Targets, PreviewTarget{
				ID: run.ID, Kind: "run", Action: string(action),
				Outcome: "blocked", ReasonCode: "inquire_awaiting_human",
				Note: "run 转入 Blocked，等人答复后续跑",
			})
		case domain.ActionWake:
			if tgt.Kind != "agent" {
				res.Conflicts = append(res.Conflicts, PreviewConflict{
					Kind: tgt.Kind, ID: tgt.ID, Code: "wake_target_not_agent",
					Message: "只有 agent 目标可以起 run",
				})
				continue
			}
			ag, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: tgt.ID})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return res, errNotFound("agent", tgt.ID)
				}
				return res, newError(httpStatusInternal, "get_agent", err.Error())
			}
			n, err := q.CountActiveRunsByAgentIssue(ctx, sqlc.CountActiveRunsByAgentIssueParams{
				WorkspaceID: wsID, AgentID: ag.ID, IssueID: issueID,
			})
			if err != nil {
				return res, newError(httpStatusInternal, "count_active_runs", err.Error())
			}
			// 与 enqueueRunTx(AllowCoalesce=true) 同口径：已有未终态 run 则并入。
			outcome, reason := "queued", ""
			if n > 0 {
				outcome, reason = "coalesced", "duplicate_active_run"
			} else if intent == string(domain.IntentPassOn) {
				outcome = "passed_on"
			}
			note := ""
			if intent == string(domain.IntentPassOn) {
				// MISON-48：pass_on 对他人 run 的取消仅放行 user actor——预览把
				// "谁会停"写实，别让 agent 以为移交通常会把第三方 run 一起收掉。
				if sub.ActorType == string(domain.ActorUser) {
					note = "所有权改派给目标 agent，其它非自家未终态 run 将被取消"
				} else {
					note = "所有权改派给目标 agent；调用方自家旧 run 停止，第三方 run 不因 pass_on 被取消（MISON-48）"
				}
			}
			res.Targets = append(res.Targets, PreviewTarget{
				ID: ag.ID, Kind: "agent", Action: string(action), Outcome: outcome, ReasonCode: reason,
				Note: note,
			})
		}
	}
	return res, nil
}

// previewSteer 镜像 resolveTriggers 的 ActionSteer 分支：
// 主体受限 → 冲突（写路径 403）；配额内 + 能力协商通过 → steered；
// 否则降级为后续 run（queued/coalesced）。
func (s *Service) previewSteer(ctx context.Context, sub authz.Subject, q *sqlc.Queries, wsID string, tgt MentionInput, run sqlc.Run, res *PreviewResult) error {
	// MISON-46：与 resolveTriggers 同口径——非相关方主体的 live_note 写路径整条 403。
	if !domain.SteerActorAllowed(sub.ActorType, sub.ActorID, run.AgentID) {
		res.Conflicts = append(res.Conflicts, PreviewConflict{
			Kind: "run", ID: run.ID, Code: "steer_actor_not_allowed",
			Message: "只有人或该 run 自己的 agent 可以发 live_note；跨 agent 请改用普通评论/@ 提醒",
		})
		return nil
	}
	// 预览发起者就是发布时的评论作者：per-source 配额按当前 actor 统计，与写路径同口径。
	authorType := sub.ActorType
	perSource, err := q.CountSteerOutcomes(ctx, sqlc.CountSteerOutcomesParams{
		WorkspaceID: wsID, TargetID: run.ID, AuthorType: &authorType,
	})
	if err != nil {
		return newError(httpStatusInternal, "count_steer", err.Error())
	}
	total, err := q.CountSteerOutcomes(ctx, sqlc.CountSteerOutcomesParams{
		WorkspaceID: wsID, TargetID: run.ID, AuthorType: nil,
	})
	if err != nil {
		return newError(httpStatusInternal, "count_steer", err.Error())
	}
	if !domain.SteerAllowed(run.State, int(perSource), int(total)) {
		res.Conflicts = append(res.Conflicts, PreviewConflict{
			Kind: "run", ID: run.ID, Code: "steer_not_allowed",
			Message: "run 不在运行中或 steer 额度已满",
		})
		return nil
	}
	delivered := s.routeSteerDecide(ctx, q, wsID, run)
	if delivered {
		res.Targets = append(res.Targets, PreviewTarget{
			ID: run.ID, Kind: "run", Action: string(domain.ActionSteer),
			Outcome: "steered", ReasonCode: "run.steer",
		})
		return nil
	}
	// 降级路径与 steerDegrade 一致：按 run 的 agent 入队后续 run，记在 agent 目标上。
	n, err := q.CountActiveRunsByAgentIssue(ctx, sqlc.CountActiveRunsByAgentIssueParams{
		WorkspaceID: wsID, AgentID: run.AgentID, IssueID: run.IssueID,
	})
	if err != nil {
		return newError(httpStatusInternal, "count_active_runs", err.Error())
	}
	// 与 steerDegrade 同词汇：新 run 记 queued（trigger_outcome 的枚举里没有
	// followup_queued），并入既有未终态 run 记 coalesced。
	outcome := "queued"
	if n > 0 {
		outcome = "coalesced"
	}
	res.Targets = append(res.Targets, PreviewTarget{
		ID: run.AgentID, Kind: "agent", Action: string(domain.ActionSteer),
		Outcome: outcome, ReasonCode: "steer_degraded",
		Note: "harness/daemon 不支持运行中注入，转后续 run",
	})
	return nil
}

// routeSteerDecide 复用 routeSteer 的判定条件（只读版，不构造投递命令）。
func (s *Service) routeSteerDecide(ctx context.Context, q *sqlc.Queries, wsID string, run sqlc.Run) bool {
	if s.steer == nil {
		return true // 与 routeSteer 一致：未装配 router 时保留 live_note 既有语义（视为已投递）
	}
	ag, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: run.AgentID})
	if err != nil {
		return false
	}
	if ag.RuntimeID == nil || *ag.RuntimeID == "" {
		return false
	}
	if !s.steer.SupportsInFlightSteer(*ag.RuntimeID) {
		return false
	}
	lease, err := q.GetLease(ctx, run.ID)
	if err != nil || lease.ExpiresAt.Before(s.now()) {
		return false
	}
	return true
}

// MentionCandidate 是 @ 自动解析的候选（SPEC-P1-03 §5：人机同名/可见性规则的最小集）。
type MentionCandidate struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // agent | user
	Name string `json:"name"`
	Role string `json:"role,omitempty"` // user: membership 角色；agent: runtime 绑定状态
}

// MentionCandidates 按名字子串过滤当前空间的 agent 与成员；q 为空返回全量（截断）。
func (s *Service) MentionCandidates(ctx context.Context, sub authz.Subject, query string) ([]MentionCandidate, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "issue", ""); err != nil {
		return nil, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	out := []MentionCandidate{}
	agents, err := s.q().ListAgentCandidates(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_agent_candidates", err.Error())
	}
	for _, a := range agents {
		if q != "" && !strings.Contains(strings.ToLower(a.Name), q) {
			continue
		}
		bound := "未绑定 runtime"
		if a.RuntimeID != nil && *a.RuntimeID != "" {
			bound = "已绑定 runtime"
		}
		out = append(out, MentionCandidate{ID: a.ID, Kind: "agent", Name: a.Name, Role: bound})
	}
	users, err := s.q().ListUserCandidates(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_user_candidates", err.Error())
	}
	for _, u := range users {
		name := u.Name
		if name == "" {
			name = u.Email
		}
		if q != "" && !strings.Contains(strings.ToLower(name), q) && !strings.Contains(strings.ToLower(u.Email), q) {
			continue
		}
		out = append(out, MentionCandidate{ID: u.ID, Kind: "user", Name: name, Role: u.Role})
	}
	return out, nil
}
