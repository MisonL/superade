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

// MentionInput 是一条被 @ 的目标。
type MentionInput struct {
	Kind string `json:"kind"` // agent | user | run
	ID   string `json:"id"`
}

// CreateCommentInput 是发评论入参。Intent 为空表示仅留痕通报。
type CreateCommentInput struct {
	IssueID    string
	Content    string
	ParentID   string
	Intent     string
	Mentions   []MentionInput
	SteerRunID string
	Reason     string
}

// CommentResult 回传评论与它实际造成的唤醒结果。
type CommentResult struct {
	Comment  sqlc.Comment
	Runs     []sqlc.Run
	Outcomes []sqlc.TriggerOutcome
	// PendingSteers 是已通过能力协商、待事务提交后投递给 daemon 的运行中注入。
	PendingSteers []SteerOutcome
}

// CreateComment 写评论并在同一事务里落 trigger_outcome：
// 唤醒语义（SPEC-P1-03 §5/§7）由 domain.ActionFor 决定，服务端强制，
// 这样 trigger-preview（MISON-12）与实际结果不会各说各话。
func (s *Service) CreateComment(ctx context.Context, sub authz.Subject, in CreateCommentInput) (CommentResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return CommentResult{}, err
	}
	if err := s.authorize(ctx, sub, "create", "comment", ""); err != nil {
		return CommentResult{}, err
	}
	if strings.TrimSpace(in.IssueID) == "" {
		return CommentResult{}, errInvalid("issue_required", "issue_id 必填")
	}
	if strings.TrimSpace(in.Content) == "" {
		return CommentResult{}, errInvalid("content_required", "评论内容不能为空")
	}
	intent := strings.TrimSpace(in.Intent)
	if intent != "" && !domain.ValidIntent(intent) {
		return CommentResult{}, errInvalid("invalid_intent", "intent 不在词表内: "+intent)
	}
	mentionsJSON := []byte("[]")
	if len(in.Mentions) > 0 {
		b, err := marshalJSON(in.Mentions)
		if err != nil {
			return CommentResult{}, errInvalid("invalid_mentions", err.Error())
		}
		mentionsJSON = b
	}

	var res CommentResult
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: in.IssueID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("issue", in.IssueID)
			}
			return newError(httpStatusInternal, "get_issue", err.Error())
		}
		// MISON-14：私有项目的 issue 对非成员按不存在处理，评论同样进不去。
		if err := guardIssue(ctx, q, wsID, sub, iss); err != nil {
			return err
		}
		if in.ParentID != "" {
			parent, err := q.GetComment(ctx, sqlc.GetCommentParams{WorkspaceID: wsID, ID: in.ParentID})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("comment", in.ParentID)
				}
				return newError(httpStatusInternal, "get_comment", err.Error())
			}
			if parent.IssueID != in.IssueID {
				return errInvalid("parent_issue_mismatch", "父评论不属于该 issue")
			}
		}
		cm, err := q.CreateComment(ctx, sqlc.CreateCommentParams{
			ID: ids.New(), WorkspaceID: wsID, IssueID: in.IssueID,
			ParentID: optStr(in.ParentID), AuthorType: sub.ActorType, AuthorID: sub.ActorID,
			Content: in.Content, Source: "manual", Intent: optStr(intent),
			Mentions: mentionsJSON, SteerRunID: optStr(in.SteerRunID),
		})
		if err != nil {
			if isCheckViolation(err) {
				return errInvalid("invalid_comment_field", "评论字段取值不在枚举内")
			}
			return newError(httpStatusInternal, "create_comment", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"comment.create", "comment", cm.ID, "", in.Reason,
			map[string]any{"issue_id": cm.IssueID, "intent": intent}); err != nil {
			return err
		}
		res.Comment = cm
		// MISON-22：人回一条不是 inquire 的评论，就当作对上一条待确认项的答复
		// （inquire 之后人的回复通常就是普通评论）。没有待确认项时不写不审计。
		if sub.ActorType == string(domain.ActorUser) && intent != string(domain.IntentInquire) {
			if err := s.answerOpenQuestionTx(ctx, tx, q, wsID, sub, cm.IssueID, "", cm.Content, "comment"); err != nil {
				return err
			}
		}
		if intent == "" {
			return nil
		}
		if err := s.resolveTriggers(ctx, tx, q, wsID, sub, cm, domain.Intent(intent), in, &res); err != nil {
			return err
		}
		return nil
	})
	if err == nil && len(res.PendingSteers) > 0 {
		s.deliverSteers(res.PendingSteers)
	}
	return res, err
}

// resolveTriggers 执行唤醒动作并记录 trigger_outcome。
func (s *Service) resolveTriggers(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	cm sqlc.Comment, intent domain.Intent, in CreateCommentInput, out *CommentResult,
) error {
	activeRuns, err := q.ListRunsByIssueForUpdate(ctx, sqlc.ListRunsByIssueForUpdateParams{
		WorkspaceID: wsID, IssueID: cm.IssueID,
	})
	if err != nil {
		return newError(httpStatusInternal, "list_issue_runs", err.Error())
	}
	findRun := func(id string) (sqlc.Run, bool) {
		for _, r := range activeRuns {
			if r.ID == id {
				return r, true
			}
		}
		return sqlc.Run{}, false
	}

	// 目标集合：mentions 里 kind=agent/user/run + steer_run_id。
	var targets []MentionInput
	for _, m := range in.Mentions {
		switch m.Kind {
		case "agent", "user", "run":
			targets = append(targets, m)
		default:
			return errInvalid("invalid_mention_kind", "mention.kind 只能是 agent|user|run")
		}
	}
	if in.SteerRunID != "" {
		targets = append(targets, MentionInput{Kind: "run", ID: in.SteerRunID})
	}
	// 去重：同一条评论里 @ 同一个目标两次不应产生两个 run / 两次 steer。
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
	targets = uniq

	for _, tgt := range targets {
		var (
			run sqlc.Run
			ok  bool
		)
		if tgt.Kind == "run" {
			run, ok = findRun(tgt.ID)
			if !ok {
				// 目标 run 存在但已终态：在同事务里按 id+workspace 复核后拒绝，
				// 不复用 s.GetRun（它会另开连接，破坏 comment+outcome 的同事务性）。
				other, err := q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: tgt.ID})
				if err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return errNotFound("run", tgt.ID)
					}
					return newError(httpStatusInternal, "get_run", err.Error())
				}
				return errConflict("run_not_active", "目标 run 不在未终态集合内").
					withDetails("run_id", other.ID, "state", other.State)
			}
		}
		action := domain.ActionFor(intent, ok && tgt.Kind == "run")
		switch action {
		case domain.ActionNone, domain.ActionNotify:
			// notify / ready_to_merge：只留痕，不产生 trigger_outcome（也没有叫醒任何人）。
			continue
		case domain.ActionSteer:
			// MISON-46：运行中注入只放行与本 run 相关的一方——人可注入任何 run，agent
			// 只能注入自己名下的 run。跨 agent 注入是把判断内容写进别人（可能就是第二路
			// 评审者）的上下文，而结论仍署被注入方的名；整条拒（含评论），不让"发出去了
			// 但没生效"两边各说各话。跨 agent 协作请走普通评论/@ 提醒。
			if !domain.SteerActorAllowed(sub.ActorType, sub.ActorID, run.AgentID) {
				return errForbidden("steer_actor_not_allowed",
					"只有人、或该 run 自己的 agent 可以发 live_note；跨 agent 请改用普通评论/@ 提醒").
					withDetails("run_id", run.ID, "run_agent", run.AgentID)
			}
			if err := s.steerRun(ctx, tx, q, wsID, sub, cm, run); err != nil {
				return err
			}
			route, err := s.routeSteer(ctx, q, wsID, cm, run)
			if err != nil {
				return err
			}
			if route.Delivered {
				out.PendingSteers = append(out.PendingSteers, route)
				if err := s.recordOutcome(ctx, tx, q, wsID, sub, cm, "run", run.ID, "steered", "run.steer", out); err != nil {
					return err
				}
				continue
			}
			// 能力协商降级：harness 不支持运行中注入或 daemon 不在线 → 转后续 run（coalesce 去重）。
			if err := s.steerDegrade(ctx, tx, q, wsID, sub, cm, run, out); err != nil {
				return err
			}
		case domain.ActionBlock:
			// MISON-48：inquire 对 run 的归属收口，与 MISON-46 的 live_note 同一词汇。
			// applyRunTransition 的 CollabDriven 跳过 epoch 围栏、也就顺带不核归属
			// （run.go 注释写明"谁有权发起由调用方自己收口"），此前这个调用方没收口：
			// 实现 agent 发一条 intent=inquire 就能把 Verifier 在跑的评审 run 拍成
			// blocked，拖住第二路结论。人不受限；agent 只能动自家名下的 run。
			if tgt.Kind == "run" && !domain.SteerActorAllowed(sub.ActorType, sub.ActorID, run.AgentID) {
				return errForbidden("block_actor_not_allowed",
					"只有人、或该 run 自己的 agent 可以 inquire 阻塞它；跨 agent 请改用普通评论/@ 提醒").
					withDetails("run_id", run.ID, "run_agent", run.AgentID)
			}
			res, err := s.applyRunTransition(ctx, tx, q, wsID, sub, run, TransitionInput{
				To: domain.RunBlocked, Reason: "inquire_awaiting_human", CollabDriven: true,
			})
			if err != nil {
				return err
			}
			if err := res.err(); err != nil {
				return err
			}
			if err := s.recordOutcome(ctx, tx, q, wsID, sub, cm, "run", res.run.ID, "blocked", "inquire_awaiting_human", out); err != nil {
				return err
			}
			// MISON-22：inquire 抛出的问题进 issue_context（run 阻塞等人答，
			// 续跑与二次 run 都要看得见"问过什么、答了没有"）。
			if err := s.recordQuestionTx(ctx, tx, q, wsID, sub, cm.IssueID,
				"inquire_awaiting_human", cm.Content, res.run.ID); err != nil {
				return err
			}
		case domain.ActionWake:
			if tgt.Kind != "agent" {
				return errInvalid("wake_target_not_agent", "只有 agent 目标可以起 run")
			}
			run, reused, err := s.enqueueRunTx(ctx, tx, q, wsID, sub, EnqueueInput{
				IssueID: cm.IssueID, AgentID: tgt.ID, TriggerCommentID: cm.ID,
				Reason: string(intent), AllowCoalesce: true,
			})
			if err != nil {
				return err
			}
			if !reused {
				out.Runs = append(out.Runs, run)
			}
			outcome := "queued"
			if run.State == domain.RunCoalesced {
				outcome = "coalesced"
			} else if run.State == domain.RunDeferred {
				outcome = "deferred"
			} else if intent == domain.IntentPassOn {
				outcome = "passed_on"
			}
			reason := ""
			if run.DeferReason != nil {
				reason = *run.DeferReason
			}
			if err := s.recordOutcome(ctx, tx, q, wsID, sub, cm, "agent", tgt.ID, outcome, reason, out); err != nil {
				return err
			}
			if intent == domain.IntentPassOn {
				if err := s.passOn(ctx, tx, q, wsID, sub, cm.IssueID, tgt.ID, run.ID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// steerRun 在额度内把 live_note 注入运行中的 run（仅记 run_event，不进哈希链）。
func (s *Service) steerRun(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject, cm sqlc.Comment, run sqlc.Run) error {
	perSource, err := q.CountSteerOutcomes(ctx, sqlc.CountSteerOutcomesParams{
		WorkspaceID: wsID, TargetID: run.ID, AuthorType: &sub.ActorType,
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
		return errConflict("steer_not_allowed", "run 不在运行中或 steer 额度已满").
			withDetails("run_id", run.ID, "state", run.State, "per_source", perSource, "total", total)
	}
	seq, err := q.NextRunEventSeq(ctx, run.ID)
	if err != nil {
		return newError(httpStatusInternal, "next_run_event", err.Error())
	}
	payload, err := marshalJSON(map[string]any{
		"comment_id": cm.ID, "author_type": cm.AuthorType, "author_id": cm.AuthorID,
	})
	if err != nil {
		return newError(httpStatusInternal, "encode_run_event", err.Error())
	}
	if _, err := q.AppendRunEvent(ctx, sqlc.AppendRunEventParams{
		RunID: run.ID, Seq: int64(seq), Kind: "live_note", Payload: payload, Attempt: run.Attempt,
	}); err != nil {
		return newError(httpStatusInternal, "append_run_event", err.Error())
	}
	return nil
}

// passOn 移交所有权：改指派，并把其它 agent 的未终态 run 取消（原 agent 停、不等回）。
func (s *Service) passOn(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject, issueID, newAgentID, keepRunID string) error {
	typ := "agent"
	if _, err := q.UpdateIssueAssignee(ctx, sqlc.UpdateIssueAssigneeParams{
		WorkspaceID: wsID, ID: issueID, AssigneeType: &typ, AssigneeID: &newAgentID,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("issue", issueID)
		}
		return newError(httpStatusInternal, "pass_on_assign", err.Error())
	}
	runs, err := q.ListRunsByIssueForUpdate(ctx, sqlc.ListRunsByIssueForUpdateParams{
		WorkspaceID: wsID, IssueID: issueID,
	})
	if err != nil {
		return newError(httpStatusInternal, "pass_on_runs", err.Error())
	}
	for _, r := range runs {
		if r.ID == keepRunID || r.AgentID == newAgentID {
			continue
		}
		// MISON-48：agent 的 pass_on 只移交指派 + 停自己名下的旧 run；取消**非自家
		// 名下**的第三方 run（可能就是 Verifier 的评审 run）仅放行 user actor——
		// "所有权移交必须能收口旧归属的执行权"里的旧归属是移交方自己，不含借单杀他人。
		// 人的 pass_on 语义不变（原 agent 停、不等回）。
		if sub.ActorType != string(domain.ActorUser) && r.AgentID != sub.ActorID {
			continue
		}
		to := cancelTarget(r.State)
		if to == "" || !domain.CanTransition(r.State, to) {
			continue // 已终态或没有取消边：不改写，交给各自的门处理
		}
		res, err := s.applyRunTransition(ctx, tx, q, wsID, sub, r, TransitionInput{
			To: to, Reason: "pass_on_ownership_moved", CollabDriven: true,
		})
		if err != nil {
			return err
		}
		if err := res.err(); err != nil {
			return err
		}
	}
	return nil
}

// cancelTarget 给出取消某状态 run 的目标态：未被运行时占用的直接终态，
// 占用中的进 cancelling 等 daemon ack（SPEC-P1-03 §3）。
func cancelTarget(state string) string {
	switch state {
	case domain.RunQueued, domain.RunDeferred, domain.RunBlocked:
		return domain.RunCancelled
	case domain.RunClaimed, domain.RunPreparing, domain.RunWorking,
		domain.RunInterrupted, domain.RunOrphaned:
		return domain.RunCancelling
	default:
		return ""
	}
}

// recordOutcome 落一条 trigger_outcome 并写审计（同一事务）。
func (s *Service) recordOutcome(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	cm sqlc.Comment, targetKind, targetID, outcome, reasonCode string, out *CommentResult) error {
	to, err := q.CreateTriggerOutcome(ctx, sqlc.CreateTriggerOutcomeParams{
		ID: ids.New(), WorkspaceID: wsID, CommentID: cm.ID, Intent: derefStr(cm.Intent),
		TargetKind: targetKind, TargetID: targetID, Outcome: outcome, ReasonCode: optStr(reasonCode),
	})
	if err != nil {
		if isCheckViolation(err) {
			return errInvalid("invalid_outcome", "trigger_outcome 取值不在枚举内")
		}
		return newError(httpStatusInternal, "create_trigger_outcome", err.Error())
	}
	out.Outcomes = append(out.Outcomes, to)
	s.metrics.ObserveTriggerOutcome(outcome)
	if _, err := s.appendAudit(ctx, tx, wsID, sub,
		"trigger.outcome", "trigger_outcome", to.ID, "", reasonCode,
		map[string]any{
			"comment_id": cm.ID, "intent": derefStr(cm.Intent),
			"target_kind": targetKind, "target_id": targetID, "outcome": outcome,
		}); err != nil {
		return err
	}
	return nil
}

// GetComment 读评论。
func (s *Service) GetComment(ctx context.Context, sub authz.Subject, id string) (sqlc.Comment, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Comment{}, err
	}
	if err := s.authorize(ctx, sub, "read", "comment", id); err != nil {
		return sqlc.Comment{}, err
	}
	cm, err := s.q().GetComment(ctx, sqlc.GetCommentParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Comment{}, errNotFound("comment", id)
		}
		return sqlc.Comment{}, newError(httpStatusInternal, "get_comment", err.Error())
	}
	if err := guardComment(ctx, s.q(), wsID, sub, cm); err != nil {
		return sqlc.Comment{}, err
	}
	return cm, nil
}

// ListComments 列某 issue 的评论。q 非空时按 search_text trigram 子串过滤（MISON-27，
// 转义口径与 ListIssues 共用 searchArgs），命中按相关度优先、(created_at, id) 收尾。
func (s *Service) ListComments(ctx context.Context, sub authz.Subject, issueID, q string, limit, offset int32) ([]sqlc.Comment, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "comment", ""); err != nil {
		return nil, err
	}
	iss, err := s.q().GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: issueID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound("issue", issueID)
		}
		return nil, newError(httpStatusInternal, "get_issue", err.Error())
	}
	if err := guardIssue(ctx, s.q(), wsID, sub, iss); err != nil {
		return nil, err
	}
	qArg, patternArg := searchArgs(q)
	rows, err := s.q().ListCommentsByIssue(ctx, sqlc.ListCommentsByIssueParams{
		WorkspaceID: wsID, IssueID: issueID, Limit: clampLimit(limit), Offset: offset,
		QPattern: patternArg, Q: qArg,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_comments", err.Error())
	}
	return rows, nil
}

// UpdateComment 改评论正文（仅作者本人或 user 可改）。
func (s *Service) UpdateComment(ctx context.Context, sub authz.Subject, id, content string) (sqlc.Comment, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Comment{}, err
	}
	if err := s.authorize(ctx, sub, "update", "comment", id); err != nil {
		return sqlc.Comment{}, err
	}
	if strings.TrimSpace(content) == "" {
		return sqlc.Comment{}, errInvalid("content_required", "评论内容不能为空")
	}
	var out sqlc.Comment
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		cm, err := q.GetComment(ctx, sqlc.GetCommentParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("comment", id)
			}
			return newError(httpStatusInternal, "get_comment", err.Error())
		}
		if err := guardComment(ctx, q, wsID, sub, cm); err != nil {
			return err
		}
		if sub.ActorType != string(domain.ActorUser) && !(cm.AuthorType == sub.ActorType && cm.AuthorID == sub.ActorID) {
			return errForbidden("not_author", "只有作者本人或 user 可以修改评论")
		}
		updated, err := q.UpdateCommentContent(ctx, sqlc.UpdateCommentContentParams{
			WorkspaceID: wsID, ID: id, Content: content,
		})
		if err != nil {
			return newError(httpStatusInternal, "update_comment", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"comment.update", "comment", id, "", "", map[string]any{"length": len(content)}); err != nil {
			return err
		}
		out = updated
		return nil
	})
	return out, err
}

// DeleteComment 软删评论（作者本人或 user）。
func (s *Service) DeleteComment(ctx context.Context, sub authz.Subject, id string) (sqlc.Comment, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Comment{}, err
	}
	if err := s.authorize(ctx, sub, "delete", "comment", id); err != nil {
		return sqlc.Comment{}, err
	}
	var out sqlc.Comment
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		cm, err := q.GetComment(ctx, sqlc.GetCommentParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("comment", id)
			}
			return newError(httpStatusInternal, "get_comment", err.Error())
		}
		if err := guardComment(ctx, q, wsID, sub, cm); err != nil {
			return err
		}
		if sub.ActorType != string(domain.ActorUser) && !(cm.AuthorType == sub.ActorType && cm.AuthorID == sub.ActorID) {
			return errForbidden("not_author", "只有作者本人或 user 可以删除评论")
		}
		deleted, err := q.SoftDeleteComment(ctx, sqlc.SoftDeleteCommentParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			return newError(httpStatusInternal, "delete_comment", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub,
			"comment.delete", "comment", id, "", "", nil); err != nil {
			return err
		}
		out = deleted
		return nil
	})
	return out, err
}

// ListTriggerOutcomes 列某评论或某目标的 trigger_outcome（供 UI 解释"谁被叫醒"）。
// MISON-14：评论的可见性链在 trigger 结果上同样成立（结果会暴露目标与意图）。
func (s *Service) ListTriggerOutcomesByComment(ctx context.Context, sub authz.Subject, commentID string) ([]sqlc.TriggerOutcome, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "trigger_outcome", commentID); err != nil {
		return nil, err
	}
	cm, err := s.q().GetComment(ctx, sqlc.GetCommentParams{WorkspaceID: wsID, ID: commentID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound("comment", commentID)
		}
		return nil, newError(httpStatusInternal, "get_comment", err.Error())
	}
	if err := guardComment(ctx, s.q(), wsID, sub, cm); err != nil {
		return nil, err
	}
	rows, err := s.q().ListTriggerOutcomesByComment(ctx, sqlc.ListTriggerOutcomesByCommentParams{
		WorkspaceID: wsID, CommentID: commentID,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_trigger_outcomes", err.Error())
	}
	return rows, nil
}
