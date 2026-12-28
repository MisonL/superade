package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// 租约与 fencing（SPEC-P1-03 §2/§7）：CAS 目标是 lease 表，epoch 单调，
// 旧 epoch 的写入一律拒绝，杜绝断线重连后的双写。

func leaseToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "lt_" + ids.New() // 熵源异常时退回可排序 ID，仍保证唯一
	}
	return "lt_" + hex.EncodeToString(b[:])
}

// acquireLease 在 claimed 迁移后建/抢租约。已有未过期租约 → 409。
func (s *Service) acquireLease(ctx context.Context, tx pgx.Tx, ws string, run sqlc.Run, runtimeID string) (sqlc.Lease, error) {
	return s.acquireLeaseWithTTL(ctx, tx, ws, run, runtimeID, s.leaseTTL)
}

// acquireLeaseWithTTL 建/抢租约：
//  1. 没有租约行 → 插入 epoch=1；
//  2. 有租约行但已过期 → epoch 单调 +1 抢占（SPEC-P1-03 §2 fencing 的前提）；
//  3. 有未过期租约 → 409 lease_held，双 daemon 不能同时持有。
func (s *Service) acquireLeaseWithTTL(ctx context.Context, tx pgx.Tx, ws string, run sqlc.Run, runtimeID string, ttl time.Duration) (sqlc.Lease, error) {
	q := sqlc.New(tx)
	now := s.now()
	exp := now.UTC().Add(ttl).Truncate(time.Microsecond)
	rt := optStr(runtimeID)
	if rt == nil {
		rt = run.RuntimeID
	}
	lease, err := q.AcquireLease(ctx, sqlc.AcquireLeaseParams{
		RunID: run.ID, WorkspaceID: ws, RuntimeID: rt, Token: leaseToken(), ExpiresAt: exp,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		lease, err = q.ReacquireLease(ctx, sqlc.ReacquireLeaseParams{
			RunID: run.ID, Now: now,
			NewRuntimeID: rt, NewToken: leaseToken(), NewExpiresAt: exp,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Lease{}, errConflict("lease_held", "该 run 已被其它运行时认领，租约未过期").
				withDetails("run_id", run.ID)
		}
	}
	if err != nil {
		return sqlc.Lease{}, newError(httpStatusInternal, "acquire_lease", err.Error())
	}
	return lease, nil
}

// fence 校验 daemon 上报时携带的 epoch 是否仍是当前有效代次。
// MISON-47：围栏按持有者身份核，不只比 epoch 数值——agent 维度核归属
// （requireAgentOwnsRun，与 WS 数据面同一判定），runtime 维度核调用方声称的
// runtime 与租约上记的持有者一致（WS 路径的声称值是连接绑定，REST 路径来自
// 请求体，只在一致时放行；epoch 单独泄漏不再等于取得写入权）。
func (s *Service) fence(ctx context.Context, tx pgx.Tx, sub authz.Subject, run sqlc.Run, epoch *int64, claimedRuntime string) error {
	if err := requireAgentOwnsRun(sub, run); err != nil {
		return err
	}
	q := sqlc.New(tx)
	lease, err := q.GetLease(ctx, run.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errConflict("lease_missing", "占用态的 run 没有租约，拒绝写入").
			withDetails("run_id", run.ID, "state", run.State)
	}
	if err != nil {
		return newError(httpStatusInternal, "get_lease", err.Error())
	}
	if claimedRuntime != "" && lease.RuntimeID != nil && *lease.RuntimeID != claimedRuntime {
		return errConflict("fenced", "写入发起的 runtime 与租约持有者不符，拒绝").
			withDetails("run_id", run.ID, "claimed_runtime", claimedRuntime, "lease_runtime", *lease.RuntimeID)
	}
	if !lease.ExpiresAt.After(s.now()) {
		return errConflict("lease_expired", "租约已过期，run 会被回收重派").
			withDetails("run_id", run.ID, "lease_epoch", lease.Epoch)
	}
	if epoch == nil {
		return errInvalid("lease_epoch_required", "占用态写入必须携带 lease_epoch")
	}
	if *epoch != lease.Epoch {
		// 旧代次：这是典型的"双 daemon 并发"场景，必须被拒。
		return errConflict("fenced", "租约代次已失效，拒绝旧 daemon 的写入").
			withDetails("run_id", run.ID, "got_epoch", *epoch, "current_epoch", lease.Epoch)
	}
	return nil
}

func (s *Service) releaseLease(ctx context.Context, tx pgx.Tx, runID string, _ sqlc.Run) error {
	q := sqlc.New(tx)
	l, err := q.GetLease(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return newError(httpStatusInternal, "get_lease", err.Error())
	}
	if err := q.ReleaseLease(ctx, sqlc.ReleaseLeaseParams{
		RunID: runID, Epoch: l.Epoch, Now: s.now().UTC().Truncate(time.Microsecond)}); err != nil {
		return newError(httpStatusInternal, "release_lease", err.Error())
	}
	return nil
}

// RenewLeaseInput 是续租入参。
type RenewLeaseInput struct {
	Epoch      int64
	RuntimeID  string
	TTLSeconds int32
}

// RenewLease 续租：CAS(run_id, epoch, runtime_id, 未过期)。0 行即代次失效。
// MISON-47：补上与 WS 侧同一道归属门（agent 只能续自己名下 run 的租约），并补
// guardRun（与其余 run 入口同口径的可见性）。runtime_id 不再接受调用方自带的新值：
// 缺省按租约上记的当前持有者回执 CAS，显式携带时必须与持有者一致——续租永远是
// "为现任持有者延长"，调用方无法借续租把租约改绑或替他人无限续住（过期回收要能触发）。
func (s *Service) RenewLease(ctx context.Context, sub authz.Subject, runID string, in RenewLeaseInput) (sqlc.Lease, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.Lease{}, err
	}
	if err := s.authorize(ctx, sub, "update", "run", runID); err != nil {
		return sqlc.Lease{}, err
	}
	ttl := time.Duration(in.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = s.leaseTTL
	}
	if ttl > maxLeaseTTL {
		ttl = maxLeaseTTL
	}

	var out sqlc.Lease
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
		if err := requireAgentOwnsRun(sub, run); err != nil {
			return err
		}
		if !domain.WindingDown(run.State) {
			// 取消中的 run 也要能续租：daemon 收进程树期间租约不能先过期被回收
			// （MISON-41）。
			return errConflict("lease_not_needed", "run 不在占用态，无需续租").
				withDetails("state", run.State)
		}
		cur, err := q.GetLease(ctx, runID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return newError(httpStatusInternal, "get_lease", err.Error())
		}
		rt := cur.RuntimeID // 无租约行时为零值（nil）：CAS 0 行 → fenced，与旧行为一致
		if in.RuntimeID != "" {
			rt = optStr(in.RuntimeID) // 显式回执：与持有者不一致时 CAS 0 行 → fenced
		}
		lease, err := q.RenewLease(ctx, sqlc.RenewLeaseParams{
			RunID: runID, Epoch: in.Epoch, RuntimeID: rt,
			NewExpiresAt: s.now().UTC().Add(ttl).Truncate(time.Microsecond),
			Now:          s.now(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errConflict("fenced", "续租失败：租约代次失效或已过期").
				withDetails("run_id", runID, "got_epoch", in.Epoch)
		}
		if err != nil {
			return newError(httpStatusInternal, "renew_lease", err.Error())
		}
		out = lease
		return nil
	})
	return out, err
}

// RecoverResult 是一次租约回收的统计。
type RecoverResult struct {
	Requeued  []string // claimed/preparing -> queued
	Orphaned  []string // working/interrupted -> orphaned
	Cancelled []string // cancelling -> cancelled（MISON-51 ack 超时扫尾 / 打断确认复用）
}

// RecoverExpiredLeases 把过期租约对应的 run 按状态机回收（SPEC-P1-03 §3），
// 并在同一入口做 cancelling 的 ack 超时扫尾（MISON-51，sweepStalledCancelling）。
// cancelling 的收口不再挂租约到期：窗口内迟到的 ack 仍是有效结论（fenceEpochOnly），
// 超窗才按原始取消意图落终态并写明 escalation 与进程树判定。
func (s *Service) RecoverExpiredLeases(ctx context.Context, sub authz.Subject) (RecoverResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return RecoverResult{}, err
	}
	if sub.ActorType != string(domain.ActorUser) && sub.ActorType != string(domain.ActorSys) {
		return RecoverResult{}, errForbidden("actor_not_allowed", "只有 user/system 可以触发租约回收")
	}
	var res RecoverResult
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		stale, err := q.ExpireLeases(ctx, sqlc.ExpireLeasesParams{WorkspaceID: wsID, ExpiresAt: s.now()})
		if err != nil {
			return newError(httpStatusInternal, "expire_leases", err.Error())
		}
		for _, row := range stale {
			var to string
			switch row.State {
			case domain.RunClaimed, domain.RunPreparing:
				to = domain.RunQueued
			case domain.RunWorking, domain.RunInterrupted:
				to = domain.RunOrphaned
			default:
				continue // 其它状态不该持有租约：留给链外处理，不静默改写
			}
			if !domain.CanTransition(row.State, to) {
				continue
			}
			params := sqlc.TransitionRunStateParams{WorkspaceID: wsID, ID: row.ID, State: row.State, State_2: to}
			updated, err := q.TransitionRunState(ctx, params)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return newError(httpStatusInternal, "recover_run", err.Error())
			}
			// M5-E：回收成功一条 = 一次状态迁移 + 一次租约回收，两个视角都入账。
			s.metrics.ObserveRunTransition(row.State, to)
			s.metrics.ObserveLeaseReclaimed(to)
			if err := s.releaseLease(ctx, tx, row.ID, updated); err != nil {
				return err
			}
			// MISON-11：回收路径同样按目标态收尾工作副本（working→orphaned 记 dirty，
			// claimed/preparing→queued 记 abandoned）。
			if err := s.recycleUnitForTransition(ctx, tx, q, wsID, sub, updated, row.State, to); err != nil {
				return err
			}
			verb := "run.requeue"
			switch to {
			case domain.RunOrphaned:
				verb = "run.orphan"
				res.Orphaned = append(res.Orphaned, row.ID)
			default:
				res.Requeued = append(res.Requeued, row.ID)
			}
			if _, err := s.appendAudit(ctx, tx, wsID, sub,
				verb, "run", row.ID, row.ID, "lease_expired",
				map[string]any{"from": row.State, "to": to}); err != nil {
				return err
			}
		}
		// MISON-51：同事务接上无 live 租约的 cancelling 扫尾（ack 超时 / 打断确认复用）。
		return s.sweepStalledCancelling(ctx, tx, q, wsID, sub, &res)
	})
	if err != nil {
		return res, err
	}
	// 扫尾收口的 run 落到了完成态：与取消 ack 路径同一出口，补一次终态成本核验
	// （核验故障不拖累回收结论，warn 日志可见，管理员可经 POST /runs/{id}/cost-check 重核）。
	for _, runID := range res.Cancelled {
		if _, cerr := s.FinalRunCostCheck(ctx, wsID, runID); cerr != nil {
			s.logCostCheckWarn(ctx, runID, cerr)
		}
	}
	return res, nil
}
