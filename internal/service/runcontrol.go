package service

// run 取消/打断的服务端控制面（MISON-41）。
//
// 两条意图共用一条管道，区别在终态：
//   - cancel   → 占用态先落 cancelling（等 daemon 收进程树的 ack），daemon 以
//                run.cancelled 回执后落 cancelled 终态、写明取消来源（user/agent/system）
//                与收口结果（escalation / tree_gone / residual_pids）；
//                执行体不在运行时手里（queued/deferred/blocked）的直接落 cancelled 并记
//                no_executor。
//   - interrupt → 落 interrupted（非终态挂起），daemon 以 run.interrupted 回执确认执行体
//                已停并留痕。租约**不在** ack 时释放（Verifier 返修 F4）：SPEC-P1-03 §3 的
//                `interrupted → working`（续跑）与 `interrupted → cancelling` 都要由持有者
//                带同代次 epoch 走，而 NeedsLease(interrupted) 要求租约未过期——ack 一释放
//                就等于把这两条边只对发起者以外的人关掉，run 只能靠 TTL 到点被收成
//                orphaned 重派。挂起后没人续跑仍由 recover-expired 按 TTL 收口。
//
// 谁能下达（Verifier 返修 F1）：人类 actor 对 guardRun 判可见的 run 都可以；agent actor
// 只能对**自己名下**的 run 下达取消/打断。管的是"这场取消要走控制面"的状态——占用态
// （claim/prepare/working/interrupted，真会去 SIGTERM/SIGKILL 那条进程树）与 orphaned
// （取消落 cancelling，控制帧照发，见 cancelTarget）。CollabDriven 绕开了 epoch 要求——
// 不补这条归属判定，等于把 base 上唯一拦住跨 agent 终止的围栏拆掉（base 行为：非持有者
// agent 取消别人的 working run 得 lease_epoch_required）。queued/deferred/blocked 没有
// 执行体、取消直接落终态，维持可见即可取消的原口径。
//
// 幂等与竞态：
//   - 重复取消/打断命中既有意图时直接返回当前态，不重复写意图事件；
//   - 取消与 run.done 竞争以先落库者为准：done 先到 → run 进 review，再取消得 409；
//     取消先到（cancelling）→ 迟到的 run.done 被 RunDone 吸收，不产生第二个终态；
//   - ack 重放（state 已是 cancelled/interrupted）幂等返回，不二次落审计；结论已定的 run
//     （review/failed/blocked/…）收到迟到的取消回执按吸收处理，不返 409 让 daemon 反复
//     重投（返修 F3：attach 带回的取消指令需要一个安静落点）。
//
// 掉线补投：意图事件（run_event kind=cancel_requested / interrupt_requested）与
// run 状态是持久的；daemon 重连后由 PendingRunControls + attach 应答把同一 request_id
// 的意图补投，直到它回 ack（或租约过期由 recover-expired 兜底）。补投只投给租约上记着
// 的那个 runtime（返修 F5）：同一 agent 有多个 runtime 时，让非持有者连上就替它回
// no_record，等于把远端还在跑的 run 收成终态。

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// 控制意图的事件 kind（run_event.kind，src='server' 序列）。
const (
	runEventCancelRequested    = "cancel_requested"
	runEventCancelAcked        = "cancel_acked"
	runEventInterruptRequested = "interrupt_requested"
	runEventInterruptAcked     = "interrupt_acked"
)

// 取消来源口径（与 authz.Subject.ActorType 同值；daemon 缺省回执记 unknown）。
const (
	cancelSourceUnknown = "unknown"
)

// 收口结果里"没有执行体可收"的两种情形（写进 cancel_acked 的 escalation）。
const (
	escalationNoExecutor = "no_executor" // 意图成立时 run 不在运行时手里（queued 等）
	escalationUnknown    = "unknown"     // 旧版 daemon 没带 escalation
)

// 导出别名（外部测试与调用方按同一口径断言；值即内部常量）。
const (
	StopKindCancel             = stopKindCancel
	StopKindInterrupt          = stopKindInterrupt
	EscalationNoExecutor       = escalationNoExecutor
	RunEventCancelRequested    = runEventCancelRequested
	RunEventCancelAcked        = runEventCancelAcked
	RunEventInterruptRequested = runEventInterruptRequested
	RunEventInterruptAcked     = runEventInterruptAcked
)

// RunControlCommand 是一条待下发（或待补投）的取消/打断控制帧（service → WS 层）。
type RunControlCommand struct {
	RunID     string
	Kind      string // cancel | interrupt
	RequestID string
	Source    string // user | agent | system
	Reason    string
	Epoch     int64
	// RuntimeID 是租约上记着的持有者（返修 F5）：补投只发给它。空值表示没有租约记录
	// （执行体从没上过线），此时按连接主体的名下 run 投，让 daemon 有机会回执 not_started。
	RuntimeID string
}

// RunControlRouter 由 WS 层（daemon hub）实现：把控制帧排进对应 runtime 连接的
// 发送队列。与 SteerRouter 同一接线方式，service 不依赖传输层；未装配时只落库不投递
// （重连补投与租约过期兜底仍在）。
type RunControlRouter interface {
	SendCancel(runtimeID string, cmd RunControlCommand) error
	SendInterrupt(runtimeID string, cmd RunControlCommand) error
}

// stopIntentEvent 是意图事件的 payload（重连补投按它还原同一 request_id）。
type stopIntentEvent struct {
	RequestID string `json:"request_id"`
	Source    string `json:"source"`
	Reason    string `json:"reason,omitempty"`
	ActorType string `json:"actor_type,omitempty"`
	ActorID   string `json:"actor_id,omitempty"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
}

// stopAckEvent 是 ack 事件的 payload（服务端与回放据此看出"谁取消的、怎么收的、
// 收干净没有"）。
type stopAckEvent struct {
	RequestID    string `json:"request_id,omitempty"`
	Source       string `json:"source,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Escalation   string `json:"escalation,omitempty"`
	TreeGone     bool   `json:"tree_gone"`
	ResidualPIDs int    `json:"residual_pids,omitempty"`
	SessionRef   string `json:"session_ref,omitempty"`
}

// appendServerEventTx 在事务内写一条 server 序列的 run_event（与 live_note 同源）。
func (s *Service) appendServerEventTx(ctx context.Context, q *sqlc.Queries, runID, kind string, payload any) error {
	seq, err := q.NextRunEventSeq(ctx, runID)
	if err != nil {
		return newError(httpStatusInternal, "next_run_event", err.Error())
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return newError(httpStatusInternal, "encode_run_event", err.Error())
	}
	if _, err := q.AppendRunEvent(ctx, sqlc.AppendRunEventParams{
		RunID: runID, Seq: int64(seq), Kind: kind, Payload: raw,
	}); err != nil {
		return newError(httpStatusInternal, "append_run_event", err.Error())
	}
	return nil
}

// requestRunStop 是取消与打断共用的意图落库路径（在事务内执行）：幂等命中就返回
// 当前行（不重复落意图事件），不发生迁移时 out 即当前行。
func (s *Service) requestRunStop(
	ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	run sqlc.Run, kind, reason string,
) (sqlc.Run, error) {
	requestID := "rc_" + ids.New()
	source := sub.ActorType
	if source == "" {
		source = cancelSourceUnknown
	}
	if kind == stopKindInterrupt {
		switch run.State {
		case domain.RunInterrupted:
			return run, nil // 幂等：已经在挂起态
		case domain.RunCancelling, domain.RunCancelled:
			return run, nil // 取消优先：已在下线流程里，不再插一道打断
		}
		if !domain.CanTransition(run.State, domain.RunInterrupted) {
			return sqlc.Run{}, illegalTransition(run.State, domain.RunInterrupted,
				"illegal_transition", "该状态不能打断")
		}
		res, aerr := s.applyRunTransition(ctx, tx, q, wsID, sub, run, TransitionInput{
			To: domain.RunInterrupted, Reason: reason,
			// 打断是控制面动作而不是 daemon 的进度写，不要求 epoch；代价是"这个 agent
			// 只能动自己的 run"这条必须由 runStop 显式核（返修 F1），不能靠围栏代劳。
			CollabDriven: true, CancelSource: source,
		})
		if aerr != nil {
			return sqlc.Run{}, aerr
		}
		if res.rejected != nil {
			return sqlc.Run{}, res.rejected
		}
		if err := s.appendServerEventTx(ctx, q, run.ID, runEventInterruptRequested, stopIntentEvent{
			RequestID: requestID, Source: source, Reason: reason,
			ActorType: sub.ActorType, ActorID: sub.ActorID, From: run.State, To: res.run.State,
		}); err != nil {
			return sqlc.Run{}, err
		}
		return res.run, nil
	}

	// cancel
	switch run.State {
	case domain.RunCancelled, domain.RunCancelling:
		return run, nil // 幂等：取消是意图，不重复落库
	case domain.RunMerged:
		return sqlc.Run{}, errConflict("already_merged", "已合并的 run 不能取消")
	}
	to := cancelTarget(run.State)
	if to == "" {
		return sqlc.Run{}, illegalTransition(run.State, domain.RunCancelled, "illegal_transition", "该状态不能取消")
	}
	if !domain.CanTransition(run.State, to) {
		return sqlc.Run{}, illegalTransition(run.State, to, "illegal_transition", "该状态不能直接取消")
	}
	in := TransitionInput{To: to, Reason: reason, CancelSource: source}
	if to == domain.RunCancelled {
		// 没有执行体可收：意图即终局，直接记账"无可收执行体"。
		treeGone := true
		in.CancelTreeGone = &treeGone
		in.CancelEscalation = escalationNoExecutor
	} else {
		// 占用态：取消意图由服务端下达，不主张"我还在跑"，因此不要求 epoch；
		// 谁有资格下达由 runStop 的 not_your_run 门收口（返修 F1）。
		in.CollabDriven = true
	}
	res, aerr := s.applyRunTransition(ctx, tx, q, wsID, sub, run, in)
	if aerr != nil {
		return sqlc.Run{}, aerr
	}
	if res.rejected != nil { // 取消不该触发证据门：真出现就说明边集变了
		return sqlc.Run{}, res.rejected
	}
	if err := s.appendServerEventTx(ctx, q, run.ID, runEventCancelRequested, stopIntentEvent{
		RequestID: requestID, Source: source, Reason: reason,
		ActorType: sub.ActorType, ActorID: sub.ActorID, From: run.State, To: res.run.State,
	}); err != nil {
		return sqlc.Run{}, err
	}
	if to == domain.RunCancelled {
		if err := s.appendServerEventTx(ctx, q, run.ID, runEventCancelAcked, stopAckEvent{
			RequestID: requestID, Source: source, Reason: reason,
			Escalation: escalationNoExecutor, TreeGone: true,
		}); err != nil {
			return sqlc.Run{}, err
		}
	}
	return res.run, nil
}

const (
	stopKindCancel    = "cancel"
	stopKindInterrupt = "interrupt"
)

// stopNeedsOwnership 报告该状态下 agent 发起取消/打断是否需要"这个 run 是我的"
// （返修 F1）：占用态与 orphaned 走控制面（前者真去收进程树，后者取消落 cancelling），
// queued/deferred/blocked 没有执行体、直接落终态，不设归属门。
func stopNeedsOwnership(state string) bool {
	return domain.Occupied(state) || state == domain.RunOrphaned
}

// stopControlType 把待生效意图的 run 状态映射为控制类型。
func stopControlType(state string) string {
	if state == domain.RunInterrupted {
		return stopKindInterrupt
	}
	return stopKindCancel
}

// InterruptRun 打断 run 的当前执行（非终态）：仅 working → interrupted（状态机
// RunTransitions 只给 working 留了这条边；claimed/preparing 还没有执行体可打断），
// 并把 run.interrupt 下发给持有它的 daemon（不在线由重连补投兜底）。
func (s *Service) InterruptRun(ctx context.Context, sub authz.Subject, runID, reason string) (sqlc.Run, error) {
	return s.runStop(ctx, sub, runID, stopKindInterrupt, reason)
}

// runStop 是 CancelRun / InterruptRun 的共用外壳：事务内落意图，提交后投递控制帧。
func (s *Service) runStop(ctx context.Context, sub authz.Subject, runID, kind, reason string) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	if err := s.authorize(ctx, sub, "update", "run", runID); err != nil {
		return sqlc.Run{}, err
	}
	var out sqlc.Run
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: runID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", runID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if err := guardRun(ctx, q, wsID, sub, run); err != nil {
			return err
		}
		// 返修 F1（Verifier P1-1）：占用态的取消/打断会真的去收进程树，agent 只能对
		// 自己名下的 run 下达；别的 agent 在 base 上会被 epoch 围栏挡住，CollabDriven
		// 绕开围栏后必须在这里补回同一条归属判定。人类 actor 不受此限。
		if sub.ActorType == string(domain.ActorAgent) && stopNeedsOwnership(run.State) && run.AgentID != sub.ActorID {
			return errForbidden("not_your_run", "agent 只能取消/打断自己名下的占用态 run")
		}
		res, err := s.requestRunStop(ctx, tx, q, wsID, sub, run, kind, reason)
		if err != nil {
			return err
		}
		out = res
		return nil
	})
	if err != nil {
		return sqlc.Run{}, err
	}
	if out.State == domain.RunCancelling || out.State == domain.RunInterrupted {
		s.deliverRunControl(ctx, out, kind)
	}
	return out, nil
}

// deliverRunControl 在事务提交后把控制帧投递给持有该 run 的 runtime（尽力而为：
// 不在线时只记日志，由重连补投与租约过期兜底接住）。
func (s *Service) deliverRunControl(ctx context.Context, run sqlc.Run, kind string) {
	if s.ctrl == nil {
		return
	}
	cmd, ok := s.controlForRun(ctx, run)
	if !ok {
		return
	}
	runtimeID := cmd.RuntimeID
	if runtimeID == "" {
		runtimeID = derefStr(run.RuntimeID)
	}
	if runtimeID == "" {
		return
	}
	var derr error
	if kind == stopKindInterrupt {
		derr = s.ctrl.SendInterrupt(runtimeID, cmd)
	} else {
		derr = s.ctrl.SendCancel(runtimeID, cmd)
	}
	if derr != nil {
		s.logf("service: 控制帧投递失败（将由重连补投兜底）run=%s kind=%s runtime=%s: %v",
			run.ID, kind, runtimeID, derr)
	}
}

// PendingRunControls 列出该 agent 名下仍待执行控制意图的 run，供 daemon 重连补投
// （MISON-41：掉线期间的取消在重连后可补投）。只返回本 agent（WS 连接的主体）名下
// 的 run，跨 agent 不可见；并只返回租约上记着的那个 runtime 持有的 run（返修 F5）：
// 同一 agent 换过机/改过 runtime 名时，别的 runtime 连上不该替它签收取消。
func (s *Service) PendingRunControls(ctx context.Context, sub authz.Subject, runtimeID string) ([]RunControlCommand, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	rows, err := s.q().ListRunsWithPendingControl(ctx, sqlc.ListRunsWithPendingControlParams{
		WorkspaceID: wsID, AgentID: sub.ActorID,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_pending_control", err.Error())
	}
	out := make([]RunControlCommand, 0, len(rows))
	for _, run := range rows {
		cmd, ok := s.controlForRun(ctx, run)
		if !ok {
			continue
		}
		// 租约上记录了持有者就只投给它；没有租约记录（执行体从未上线）时按名下 run 投，
		// 让连上的 daemon 有机会回执 not_started 而不是无人认领。
		if runtimeID != "" && cmd.RuntimeID != "" && cmd.RuntimeID != runtimeID {
			continue
		}
		out = append(out, cmd)
	}
	return out, nil
}

// controlForRun 从 run 的持久意图（状态 + 意图事件 + 租约代次/持有者）还原一条待补投的
// 控制命令；不在 cancelling/interrupted 时 ok=false。
func (s *Service) controlForRun(ctx context.Context, run sqlc.Run) (RunControlCommand, bool) {
	evKind := runEventCancelRequested
	if run.State == domain.RunInterrupted {
		evKind = runEventInterruptRequested
	} else if run.State != domain.RunCancelling {
		return RunControlCommand{}, false
	}
	cmd := RunControlCommand{RunID: run.ID, Kind: stopControlType(run.State)}
	if ev, err := s.q().LatestRunEventByKind(ctx, sqlc.LatestRunEventByKindParams{RunID: run.ID, Kind: evKind}); err == nil {
		var intent stopIntentEvent
		if json.Unmarshal(ev.Payload, &intent) == nil {
			cmd.RequestID, cmd.Source, cmd.Reason = intent.RequestID, intent.Source, intent.Reason
		}
	}
	if lease, lerr := s.q().GetLease(ctx, run.ID); lerr == nil {
		cmd.Epoch = lease.Epoch
		cmd.RuntimeID = derefStr(lease.RuntimeID)
	}
	return cmd, true
}

// RunCancelledInput 是 run.cancelled（取消 ack）上行的落点。
type RunCancelledInput struct {
	RunID        string
	Epoch        int64
	RequestID    string
	Source       string
	Reason       string
	Escalation   string
	TreeGone     bool
	ResidualPIDs int
}

// stopAckAbsorbable 报告该状态下的迟到控制回执能否按"结论已定"吸收：占用态
// （claimed/preparing/working/interrupted）仍须走完各自的取消/打断流，其它非 cancelling
// 的状态说明 run 已被别的结论收口（done→review、失败、回收、已取消……）。
// 返修 F3：attach 应答会把"run 已被收口"的取消指令带给 reconnect 的 daemon，daemon
// 收完进程树再回执时 run 已不在 cancelling——不吸收就会让 daemon 收到 409 反复重投。
func stopAckAbsorbable(state string) bool {
	return !domain.Occupied(state) && state != domain.RunCancelling
}

// DaemonRunCancelled 收 daemon 的取消回执：cancelling → cancelled 终态。
// 已是 cancelled 时幂等返回（重放不产生二次终态）；结论已定的非占用态静默吸收
// （stopAckAbsorbable）；占用态仍返 409 not_cancelling。
func (s *Service) DaemonRunCancelled(ctx context.Context, sub authz.Subject, in RunCancelledInput) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	cur, err := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: in.RunID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Run{}, errNotFound("run", in.RunID)
		}
		return sqlc.Run{}, newError(httpStatusInternal, "get_run", err.Error())
	}
	if err := requireAgentOwnsRun(sub, cur); err != nil {
		return sqlc.Run{}, err
	}
	switch {
	case cur.State == domain.RunCancelled:
		return cur, nil // 重放幂等：不产生二次终态
	case cur.State == domain.RunCancelling:
	case stopAckAbsorbable(cur.State):
		s.logf("service: run %s 的取消回执到达时已是 %s，按已收口吸收（不再迁移）", cur.ID, cur.State)
		return cur, nil
	default:
		return sqlc.Run{}, errConflict("not_cancelling", "run 不在 cancelling，取消回执无处落").
			withDetails("run_id", cur.ID, "state", cur.State)
	}
	source := in.Source
	if source == "" {
		source = cancelSourceUnknown
	}
	escalation := in.Escalation
	if escalation == "" {
		escalation = escalationUnknown
	}
	treeGone := in.TreeGone
	reason := in.Reason
	if reason == "" {
		reason = "cancelled"
	}
	var out sqlc.Run
	var absorbed bool
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: in.RunID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", in.RunID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if err := guardRun(ctx, q, wsID, sub, run); err != nil {
			return err
		}
		if run.State == domain.RunCancelled {
			out = run
			return nil
		}
		if run.State != domain.RunCancelling {
			if stopAckAbsorbable(run.State) {
				out, absorbed = run, true
				return nil
			}
			return errConflict("not_cancelling", "run 不在 cancelling，取消回执无处落").
				withDetails("run_id", run.ID, "state", run.State)
		}
		res, aerr := s.applyRunTransition(ctx, tx, q, wsID, sub, run, TransitionInput{
			To: domain.RunCancelled, Reason: reason, LeaseEpoch: &in.Epoch,
			CancelSource: source, CancelEscalation: escalation, CancelTreeGone: &treeGone,
		})
		if aerr != nil {
			return aerr
		}
		if res.rejected != nil {
			return res.rejected
		}
		if err := s.appendServerEventTx(ctx, q, run.ID, runEventCancelAcked, stopAckEvent{
			RequestID: in.RequestID, Source: source, Reason: in.Reason,
			Escalation: escalation, TreeGone: treeGone, ResidualPIDs: in.ResidualPIDs,
		}); err != nil {
			return err
		}
		out = res.run
		return nil
	})
	if err != nil {
		return sqlc.Run{}, err
	}
	if absorbed {
		s.logf("service: run %s 的取消回执到达时已是 %s，按已收口吸收（不再迁移）", in.RunID, out.State)
		return out, nil
	}
	if !treeGone {
		// 进程树没确认收干净：终态照落（取消意图已执行），但留痕必须看得见，
		// 不装成功（last_error_code 由 applyRunTransition 写入 cancel_residual_process）。
		s.logf("service: run %s 取消后仍有残留进程（escalation=%s residual=%d）",
			in.RunID, escalation, in.ResidualPIDs)
	}
	if costCompleteStates(out.State) {
		if _, cerr := s.FinalRunCostCheck(ctx, wsID, in.RunID); cerr != nil {
			s.logCostCheckWarn(ctx, in.RunID, cerr)
		}
	}
	return out, nil
}

// RunInterruptedInput 是 run.interrupted（打断 ack）上行的落点。
type RunInterruptedInput struct {
	RunID        string
	Epoch        int64
	RequestID    string
	Source       string
	Reason       string
	Escalation   string
	TreeGone     bool
	ResidualPIDs int
	SessionRef   string
}

// DaemonRunInterrupted 收 daemon 的打断回执：确认执行体已停并留痕。
// 状态在意图成立时已落 interrupted；这里只做确认，同一 request_id 的重放幂等。
// 租约**不**在 ack 时释放（返修 F4）：interrupted 仍属占用态，SPEC-P1-03 §3 的
// `interrupted → working`（续跑）与 `→ cancelling` 都要持有者带同代次 epoch 走，
// 而 fence 要求租约未过期——ack 一释放这两条边就只剩 TTL 到点被收成 orphaned。
// 没人续跑时租约按 TTL 自然过期，由 recover-expired 收成 orphaned 停放。
func (s *Service) DaemonRunInterrupted(ctx context.Context, sub authz.Subject, in RunInterruptedInput) (sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Run{}, err
	}
	cur, err := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: in.RunID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Run{}, errNotFound("run", in.RunID)
		}
		return sqlc.Run{}, newError(httpStatusInternal, "get_run", err.Error())
	}
	if err := requireAgentOwnsRun(sub, cur); err != nil {
		return sqlc.Run{}, err
	}
	if cur.State != domain.RunInterrupted {
		if stopAckAbsorbable(cur.State) {
			s.logf("service: run %s 的打断回执到达时已是 %s，按已收口吸收（不再迁移）", cur.ID, cur.State)
			return cur, nil
		}
		return sqlc.Run{}, errConflict("not_interrupted", "run 不在 interrupted，打断回执无处落").
			withDetails("run_id", cur.ID, "state", cur.State)
	}
	source := in.Source
	if source == "" {
		source = cancelSourceUnknown
	}
	escalation := in.Escalation
	if escalation == "" {
		escalation = escalationUnknown
	}
	var out sqlc.Run
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: in.RunID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", in.RunID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if run.State != domain.RunInterrupted {
			if stopAckAbsorbable(run.State) {
				out = run
				return nil
			}
			return errConflict("not_interrupted", "run 不在 interrupted，打断回执无处落").
				withDetails("run_id", run.ID, "state", run.State)
		}
		if err := fenceEpochOnly(ctx, q, run, &in.Epoch); err != nil {
			return err
		}
		// 重放保护：interrupted 是稳定态（不像 cancelled 有终态可判），没有幂等锚点的话
		// daemon 每次重发 ack 都会多写一条事件与审计。锚点按 request_id 认（返修 F7）：
		// 只有同一次意图（或都不带 id 的旧 daemon）才算重放；带了新 request_id 的是续跑
		// 之后的新一轮打断，必须如实落新留痕而不是被吞掉。
		if ev, err := q.LatestRunEventByKind(ctx, sqlc.LatestRunEventByKindParams{
			RunID: run.ID, Kind: runEventInterruptAcked,
		}); err == nil {
			var prev stopAckEvent
			_ = json.Unmarshal(ev.Payload, &prev)
			if in.RequestID == "" || prev.RequestID == in.RequestID {
				out = run
				return nil
			}
		}
		if err := s.appendServerEventTx(ctx, q, run.ID, runEventInterruptAcked, stopAckEvent{
			RequestID: in.RequestID, Source: source, Reason: in.Reason,
			Escalation: escalation, TreeGone: in.TreeGone, ResidualPIDs: in.ResidualPIDs,
			SessionRef: in.SessionRef,
		}); err != nil {
			return err
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub,
			"run.interrupt", "run", run.ID, run.ID, in.Reason,
			map[string]any{
				"request_id": in.RequestID, "source": source,
				"escalation": escalation, "tree_gone": in.TreeGone,
				"residual_pids": in.ResidualPIDs, "session_ref": in.SessionRef,
			}); aerr != nil {
			return aerr
		}
		out = run
		return nil
	})
	return out, err
}

// fenceEpochOnly 是只比代次、不比过期时间的围栏：取消/打断的 ack 在租约到期后才
// 送达仍是有效确认（"进程已经死了"不会因为租约过期变假），但 epoch 不符照样拒绝
// ——旧代次的 daemon 不能替新持有者签收控制意图。
func fenceEpochOnly(ctx context.Context, q *sqlc.Queries, run sqlc.Run, epoch *int64) error {
	lease, err := q.GetLease(ctx, run.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errConflict("lease_missing", "占用态的 run 没有租约，拒绝写入").
			withDetails("run_id", run.ID, "state", run.State)
	}
	if err != nil {
		return newError(httpStatusInternal, "get_lease", err.Error())
	}
	if epoch == nil {
		return errInvalid("lease_epoch_required", "占用态写入必须携带 lease_epoch")
	}
	if *epoch != lease.Epoch {
		return errConflict("fenced", "租约代次已失效，拒绝旧 daemon 的写入").
			withDetails("run_id", run.ID, "got_epoch", *epoch, "current_epoch", lease.Epoch)
	}
	return nil
}
