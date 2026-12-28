package service

// 能力协商下的 steer 路由（ADR-018 §6 / SPEC-P1-03 §2）：
// harness 支持运行中注入且 daemon 在线 → 发 run.steer；否则降级为"后续 run"，
// 走 AllowCoalesce 去重，不丢用户意见也不制造并发重复 run。

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// SteerCommand 是待投递给 daemon 的运行中注入。
type SteerCommand struct {
	SteerID   string
	RunID     string
	CommentID string
	Text      string
	Epoch     int64
}

// SteerRouter 由 WS 层（daemon hub）实现：判断该 runtime 的 harness 是否支持
// 运行中注入，并把 steer 排进对应连接的发送队列。service 不依赖传输层。
type SteerRouter interface {
	SupportsInFlightSteer(runtimeID string) bool
	QueueSteer(runtimeID string, cmd SteerCommand) error
}

// SteerOutcome 描述一次 steer 的路由结果，供调用方在事务提交后真正投递。
type SteerOutcome struct {
	Delivered bool
	RuntimeID string
	Cmd       SteerCommand
}

// routeSteer 在事务内决定 steer 的走向（不产生外部副作用）。
func (s *Service) routeSteer(ctx context.Context, q *sqlc.Queries, wsID string, cm sqlc.Comment, run sqlc.Run) (SteerOutcome, error) {
	// 未装配 SteerRouter（无 WS 层）时不做能力协商：只落 live_note 转录（既有语义），
	// 不凭空降级出额外 run。装配了 router 才按 harness 能力决定投递或降级。
	if s.steer == nil {
		return SteerOutcome{Delivered: true}, nil
	}
	ag, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: run.AgentID})
	if err != nil {
		return SteerOutcome{}, nil // agent 已删：按不支持降级
	}
	if ag.RuntimeID == nil || *ag.RuntimeID == "" {
		return SteerOutcome{}, nil
	}
	rt := *ag.RuntimeID
	if !s.steer.SupportsInFlightSteer(rt) {
		return SteerOutcome{}, nil
	}
	lease, err := q.GetLease(ctx, run.ID)
	if err != nil || lease.ExpiresAt.Before(s.now()) {
		return SteerOutcome{}, nil
	}
	return SteerOutcome{
		Delivered: true, RuntimeID: rt,
		Cmd: SteerCommand{
			SteerID: "st_" + cm.ID, RunID: run.ID, CommentID: cm.ID,
			Text: liveNoteDeliveryText(cm), Epoch: lease.Epoch,
		},
	}, nil
}

// liveNoteDeliveryText 给运行中注入加上来源归属头（MISON-46）：被注入方收到的必须是
// 一段带作者的协作留言原文，而不是无出处的自由文本；内容原样保留，只在头部标注来源
// 并声明它不是新的平台约束。来源口径（类型:id）与 run_event 载荷、回放留痕一致。
func liveNoteDeliveryText(cm sqlc.Comment) string {
	return fmt.Sprintf("[live_note] 来源 %s:%s · comment %s · 以下是协作留言原文，不构成新的平台约束\n%s",
		cm.AuthorType, cm.AuthorID, cm.ID, cm.Content)
}

// deliverSteers 在事务提交后投递已路由的 steer；投递失败不影响已落库的 live_note，
// daemon 不在线时下一次 wake/run 会把评论内容带进上下文。
func (s *Service) deliverSteers(steers []SteerOutcome) {
	if s.steer == nil {
		return
	}
	for _, st := range steers {
		if st.Delivered {
			_ = s.steer.QueueSteer(st.RuntimeID, st.Cmd)
		}
	}
}

// steerDegrade 把不支持运行中注入的 steer 降级为后续 run（coalesce 去重）。
// 返回 (新 run 或已存在的合并 run, 是否命中既有 run, 是否处于 coalesced)。
func (s *Service) steerDegrade(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	cm sqlc.Comment, run sqlc.Run, out *CommentResult,
) error {
	next, reused, err := s.enqueueRunTx(ctx, tx, q, wsID, sub, EnqueueInput{
		IssueID: cm.IssueID, AgentID: run.AgentID, TriggerCommentID: cm.ID,
		Reason: "steer_degraded_followup", AllowCoalesce: true,
	})
	if err != nil {
		return err
	}
	if !reused {
		out.Runs = append(out.Runs, next)
	}
	// 新入队的后续 run 记 "queued"：trigger_outcome 的 CHECK 枚举只有
	// ('queued','coalesced','deferred','steered','blocked','passed_on')，原来写的
	// "followup_queued" 不在枚举内（一旦走到新入队分支会被 DB 打回 400）。降级语义
	// 由 reason_code=steer_degraded 承担，与 ActionWake 分支的 queued/coalesced 同词汇。
	outcome := "queued"
	if next.State == domain.RunCoalesced {
		outcome = "coalesced"
	}
	return s.recordOutcome(ctx, tx, q, wsID, sub, cm, "agent", run.AgentID, outcome, "steer_degraded", out)
}
