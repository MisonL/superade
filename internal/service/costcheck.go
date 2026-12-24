package service

// MISON-23（M5-H）· SPEC-P1-01 §4 Must#4 / §5「成本」：成本核验内核。
//
// 触发点（都收敛到同一个 compute 逻辑，口径只有一份）：
//   - run.usage 上报落库后（与用量同一事务写预览核验行，失败一起回滚，
//     不出现"有用量无核验"）；
//   - TransitionRun 迁移出口：凡落到完成态（review/merged/cancelled/failed）补一次
//     终态核验——单点覆盖 daemon done/failed、人工 override、取消 ack 全部路径；
//     核验失败不拖累状态机结论，但必须看得见（warn 日志）；
//   - 管理员手动核验 POST /runs/{id}/cost-check（价目补录后的回填通道）。
//
// 职责边界（成本口径的单一事实源分工，MISON-18 依赖）：
//   - run_usage.cost_microusd 只存 daemon 上报值（NULL = 没报过），服务端不改写它；
//   - 服务端权威成本 = run_cost_check.recost_microusd；每 run 对账成本取
//     COALESCE(recost, reported)。status='unknown_cost' 的行不得按 0 计入聚合。
//   - run_usage.unknown_cost 标记只在终态核验翻转：可核验（verified/mismatch）→ false，
//     无价可核 → true；运行中的预览核验不改标记（成本此时仍非终值）。
//
// 取价锚点 completion_ts（验收点"改价后历史 run 成本不变"的实现）：
//   - run 处于完成态（review/merged/cancelled/failed）：
//     若上一轮核验已是 final 且用量指纹与当前一致（同一轮完成、同一份用量），
//     沿用上轮锚点——之后无论补几个新版价目、无论 review→merged 再动 updated_at，
//     历史 run 的核验结果都不变；返工产生新用量后再完成，则按新的完成时刻重锚。
//   - 仍在跑：用服务端当前时刻做临时锚（final=false）。

import (
	"context"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/store/sqlc"
)

// 核验状态与 reason_code 词表（API 响应与 MISON-18 聚合按这些 code 分支）。
const (
	CostStatusVerified = "cost_verified"
	CostStatusMismatch = "cost_mismatch"
	CostStatusUnknown  = "unknown_cost"

	CostReasonServerRecost      = "server_recost"             // 完成态：无上报，服务端重算即权威值
	CostReasonRecostMatch       = "recost_match"              // 上报与重算一致
	CostReasonRecostDelta       = "recost_delta"              // 不一致，delta_microusd 记偏差
	CostReasonProvisional       = "server_recost_provisional" // 运行中预览核验，不翻转标记
	CostReasonNoUsage           = "no_usage"
	CostReasonModelUnknown      = "model_unknown"
	CostReasonNoEffectivePrice  = "no_effective_price"
	CostReasonNonUSDCurrency    = "non_usd_currency"
	CostReasonCachePriceMissing = "cache_price_missing"
	CostReasonRecostOverflow    = "recost_overflow"
)

// priceTokenUnit = 价目单位：微美元 / 每 1,000,000 token（0009 头注钉死）。
const priceTokenUnit = int64(1_000_000)

// costCompleteStates 是"按完成时刻取价"的状态集合。failed 也计入：它是本轮工作的
// 收尾事实；若被重试并再次完成，终态核验会按新用量指纹重锚（见文件头注）。
func costCompleteStates(state string) bool {
	switch state {
	case domain.RunReview, domain.RunMerged, domain.RunCancelled, domain.RunFailed:
		return true
	}
	return false
}

// mulDivTokens 计算 floor(tokens * pricePerM / 1_000_000)，用 big.Int 防中间溢出。
// tokens 或价格为负返回 false（调用方按不可重算处理，不静默取 0）。
func mulDivTokens(tokens, pricePerM int64) (*big.Int, bool) {
	if tokens < 0 || pricePerM < 0 {
		return nil, false
	}
	prod := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(pricePerM))
	return new(big.Int).Div(prod, big.NewInt(priceTokenUnit)), true
}

// recostRunUsage 按价目重算 run 成本（逐项 floor 后求和，见 0009 头注口径）。
// 返回 (recost, reason, ok)；ok=false 时 reason 指出为何不可重算。
func recostRunUsage(inTok, outTok, cacheTok int64, price sqlc.ModelPrice) (int64, string, bool) {
	if price.Currency != "USD" {
		return 0, CostReasonNonUSDCurrency, false
	}
	if inTok < 0 || outTok < 0 || cacheTok < 0 {
		return 0, CostReasonNoUsage, false
	}
	total := new(big.Int)
	for _, term := range []struct{ tok, price int64 }{
		{inTok, price.PriceIn},
		{outTok, price.PriceOut},
	} {
		v, ok := mulDivTokens(term.tok, term.price)
		if !ok {
			return 0, CostReasonRecostOverflow, false
		}
		total.Add(total, v)
	}
	if cacheTok > 0 {
		if price.PriceCacheRead == nil {
			// 有缓存用量却没有缓存单价：宁可 unknown，不假设免费（那会系统性低估）。
			return 0, CostReasonCachePriceMissing, false
		}
		v, ok := mulDivTokens(cacheTok, *price.PriceCacheRead)
		if !ok {
			return 0, CostReasonRecostOverflow, false
		}
		total.Add(total, v)
	}
	if !total.IsInt64() {
		return 0, CostReasonRecostOverflow, false
	}
	return total.Int64(), "", true
}

// costCheckInput 是一次核验的计算结果（写 run_cost_check 前的中间态）。
type costCheckInput struct {
	status     string
	reason     string
	model      *string
	providerID *string
	priceID    *string
	priceVer   *int32
	anchor     time.Time
	final      bool
	usageIn    *int64
	usageOut   *int64
	usageCache *int64
	reported   *int64
	recost     *int64
	delta      *int64
}

// verifyRunCostTx 在给定事务里对 run 做一次核验并落 run_cost_check。
// 调用方已持 wsTx 链锁；usage 读与核验写在同一事务，与用量写保持一致的串行点。
func (s *Service) verifyRunCostTx(ctx context.Context, q *sqlc.Queries, wsID string, run sqlc.Run) (sqlc.RunCostCheck, error) {
	usage, uerr := q.GetRunUsage(ctx, run.ID)
	var u *sqlc.RunUsage
	if uerr == nil {
		u = &usage
	} else if !isNoRows(uerr) {
		return sqlc.RunCostCheck{}, newError(httpStatusInternal, "get_run_usage", uerr.Error())
	}

	in := costCheckInput{anchor: s.costAnchor(ctx, q, run, u)}
	in.final = costCompleteStates(run.State)
	if u != nil {
		i, o, c := u.InTok, u.OutTok, u.CacheReadTok
		in.usageIn, in.usageOut, in.usageCache = &i, &o, &c
		in.providerID = u.ProviderID
	}
	if u == nil {
		in.status, in.reason = CostStatusUnknown, CostReasonNoUsage
		return s.writeCostCheck(ctx, q, wsID, run.ID, in)
	}
	model := derefStr(u.Model)
	if model == "" {
		in.status, in.reason = CostStatusUnknown, CostReasonModelUnknown
		return s.writeCostCheck(ctx, q, wsID, run.ID, in)
	}
	in.model = &model

	price, perr := q.EffectiveModelPrice(ctx, sqlc.EffectiveModelPriceParams{
		WorkspaceID: wsID, Model: model, EffectiveFrom: in.anchor,
	})
	if perr != nil {
		if !isNoRows(perr) {
			return sqlc.RunCostCheck{}, newError(httpStatusInternal, "effective_model_price", perr.Error())
		}
		// 完成时刻没有生效价：显式 unknown，成本不得按 0 计入。
		if derr := q.SetRunUsageUnknownCost(ctx, run.ID); derr != nil {
			return sqlc.RunCostCheck{}, newError(httpStatusInternal, "mark_unknown_cost", derr.Error())
		}
		in.status, in.reason = CostStatusUnknown, CostReasonNoEffectivePrice
		return s.writeCostCheck(ctx, q, wsID, run.ID, in)
	}
	pid := price.ID
	ver := price.Version
	in.priceID, in.priceVer = &pid, &ver

	recost, reason, ok := recostRunUsage(u.InTok, u.OutTok, u.CacheReadTok, price)
	if !ok {
		if reason == CostReasonNonUSDCurrency || reason == CostReasonCachePriceMissing {
			if derr := q.SetRunUsageUnknownCost(ctx, run.ID); derr != nil {
				return sqlc.RunCostCheck{}, newError(httpStatusInternal, "mark_unknown_cost", derr.Error())
			}
		}
		in.status, in.reason = CostStatusUnknown, reason
		return s.writeCostCheck(ctx, q, wsID, run.ID, in)
	}
	in.recost = &recost
	reported := u.CostMicrousd
	in.reported = reported

	switch {
	case reported == nil:
		// daemon 没报成本（当前生产路径全部如此：协议此前无成本字段）。
		// 重算值即权威值留在附表；不改写 run_usage.cost_microusd。
		if in.final {
			in.status, in.reason = CostStatusVerified, CostReasonServerRecost
		} else {
			in.status, in.reason = CostStatusVerified, CostReasonProvisional
		}
	case *reported == recost:
		in.status, in.reason = CostStatusVerified, CostReasonRecostMatch
	default:
		// 两侧都是已落库的非负 int64，差值不会溢出。
		in.status, in.reason = CostStatusMismatch, CostReasonRecostDelta
		d := *reported - recost
		in.delta = &d
	}
	// unknown 标记只在终态核验翻转（预览核验时成本仍非终值，不动既有口径）。
	if in.final {
		known := in.status != CostStatusUnknown
		if known {
			if serr := q.SetRunUsageCostKnown(ctx, run.ID); serr != nil {
				return sqlc.RunCostCheck{}, newError(httpStatusInternal, "clear_unknown_cost", serr.Error())
			}
		} else {
			if serr := q.SetRunUsageUnknownCost(ctx, run.ID); serr != nil {
				return sqlc.RunCostCheck{}, newError(httpStatusInternal, "mark_unknown_cost", serr.Error())
			}
		}
	}
	return s.writeCostCheck(ctx, q, wsID, run.ID, in)
}

// costAnchor 解析取价锚点（规则见文件头注）。
func (s *Service) costAnchor(ctx context.Context, q *sqlc.Queries, run sqlc.Run, u *sqlc.RunUsage) time.Time {
	if !costCompleteStates(run.State) {
		return s.now()
	}
	if u == nil {
		return run.UpdatedAt
	}
	prev, err := q.GetRunCostCheck(ctx, sqlc.GetRunCostCheckParams{WorkspaceID: run.WorkspaceID, RunID: run.ID})
	if err == nil && prev.Final && sameUsage(prev, u) {
		return prev.CompletionTs
	}
	return run.UpdatedAt
}

// sameUsage 比对核验时的用量指纹与当前 run_usage（返工新增 token 后即为不同轮）。
func sameUsage(prev sqlc.RunCostCheck, u *sqlc.RunUsage) bool {
	if u == nil {
		return false
	}
	return ptr64Eq(prev.UsageIn, &u.InTok) && ptr64Eq(prev.UsageOut, &u.OutTok) &&
		ptr64Eq(prev.UsageCache, &u.CacheReadTok)
}

func ptr64Eq(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (s *Service) writeCostCheck(ctx context.Context, q *sqlc.Queries, wsID, runID string, in costCheckInput) (sqlc.RunCostCheck, error) {
	row, err := q.UpsertRunCostCheck(ctx, sqlc.UpsertRunCostCheckParams{
		RunID: runID, WorkspaceID: wsID, Status: in.status, ReasonCode: in.reason,
		Model: in.model, ProviderID: in.providerID, PriceID: in.priceID, PriceVersion: in.priceVer,
		CompletionTs: in.anchor, Final: in.final,
		UsageIn: in.usageIn, UsageOut: in.usageOut, UsageCache: in.usageCache,
		ReportedMicrousd: in.reported, RecostMicrousd: in.recost, DeltaMicrousd: in.delta,
	})
	if err != nil {
		return sqlc.RunCostCheck{}, newError(httpStatusInternal, "upsert_cost_check", err.Error())
	}
	return row, nil
}

// FinalRunCostCheck 在 run 终态转换之后补一次终态核验（独立事务；由 RunDone /
// DaemonRunFailed 与重放路径调用，幂等 recheck）。
func (s *Service) FinalRunCostCheck(ctx context.Context, wsID, runID string) (sqlc.RunCostCheck, error) {
	var out sqlc.RunCostCheck
	err := s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: runID})
		if err != nil {
			if isNoRows(err) {
				return errNotFound("run", runID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		row, verr := s.verifyRunCostTx(ctx, q, wsID, run)
		if verr != nil {
			return verr
		}
		out = row
		return nil
	})
	return out, err
}

// VerifyRunCost 是管理员手动核验/回填入口（POST /runs/{id}/cost-check）。
// 写面同 VerbModelConfig（价目管理口径），并留审计事件（谁在什么时候重核了哪个 run）。
func (s *Service) VerifyRunCost(ctx context.Context, sub authz.Subject, runID string) (sqlc.RunCostCheck, error) {
	wsID, err := s.requireModelAdmin(ctx, sub)
	if err != nil {
		return sqlc.RunCostCheck{}, err
	}
	var out sqlc.RunCostCheck
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: runID})
		if err != nil {
			if isNoRows(err) {
				return errNotFound("run", runID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		row, verr := s.verifyRunCostTx(ctx, q, wsID, run)
		if verr != nil {
			return verr
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub, "model_cost.verify", "run", runID, runID, "",
			map[string]any{"status": row.Status, "reason_code": row.ReasonCode}); aerr != nil {
			return aerr
		}
		out = row
		return nil
	})
	return out, err
}

// GetRunCostCheck 读核验结果（成员可读；MISON-18/19 与 Web 消费同一口径）。
func (s *Service) GetRunCostCheck(ctx context.Context, sub authz.Subject, runID string) (sqlc.RunCostCheck, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.RunCostCheck{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "run", runID); err != nil {
		return sqlc.RunCostCheck{}, err
	}
	row, err := s.q().GetRunCostCheck(ctx, sqlc.GetRunCostCheckParams{WorkspaceID: wsID, RunID: runID})
	if err != nil {
		if isNoRows(err) {
			return sqlc.RunCostCheck{}, errNotFound("cost_check", runID)
		}
		return sqlc.RunCostCheck{}, newError(httpStatusInternal, "get_cost_check", err.Error())
	}
	return row, nil
}

// logCostCheckWarn 是终态核验失败的可观测出口（不静默、不伪造）。
func (s *Service) logCostCheckWarn(ctx context.Context, runID string, err error) {
	observability.Logger(ctx).Warn("modelcost: 终态成本核验失败，可经 POST /runs/{id}/cost-check 重核",
		"run_id", runID, "err", err)
}
