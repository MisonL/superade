// Package service — MISON-27（M5-J）：run 回放的结构化时间线。
//
// 口径：
//   - 两条 seq 流（daemon / server，0004 分区）各自按 seq 取回——同 seq 重放靠
//     (run_id,seq,src) 主键去重，天然不重复；迟到的旧 seq 回到它在流内的位置，
//     不按到达时间插尾（那是 transcript 分页端点的兼容口径，保持不动）。
//   - 事件脊柱（event 表，按 run_id）、review_decision、issue_context 的问答/返工
//     条目作为带标记节点并入：daemon/server 转录是"过程"，这些是"结论"。
//   - attempt 归属以写侧定号为准（MISON-49）：run_event.attempt 与
//     review_decision.attempt 在写入事务里由服务端盖 run 当时的轮次，回放直接读列；
//     时间边界推断（run.transition 的 to=queued 载荷带 attempt）只留给没有写侧
//     号码的节点（审计脊柱、上下文问答）。此前拿时间戳全量分桶是把 app 侧
//     event.ts 与库侧 now() 放在同一比较里，跨机时钟偏差一翻转，打回决策与
//     新一轮转录就落错桶（MISON-49 复现的两条红）。
//   - issue_context 只读展示（MISON-22 属主）；读不到不失败整条回放，显式降级为
//     context_available=false，可见而非静默。
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/daemon/protocol"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

const (
	// replayEventCapDefault / Max 是一次回放取回的转录上限。超限不装没看见：
	// truncated=true 显式报告，前端提示"仅含前 N 条"。
	replayEventCapDefault = 2000
	replayEventCapMax     = 5000
	replayAuditCap        = 1000
	// replayTextRunes 是节点摘要文本上限（工具输出可能很大；完整原文走 transcript 端点）。
	replayTextRunes = 220
)

// 时间线节点标记（marker）。值即 API 契约，前端按它上色/过滤/跳转。
const (
	MarkerSteer           = "steer"            // live_note 运行中注入
	MarkerUsage           = "usage"            // 一段用量上报
	MarkerClaim           = "claim"            // daemon 认领
	MarkerTransition      = "transition"       // 普通状态迁移
	MarkerCancel          = "cancel"           // 取消（cancelling/cancelled）
	MarkerFail            = "fail"             // 进 failed
	MarkerBlocked         = "blocked"          // 证据核验未过落 blocked（带 reason_code）
	MarkerReworkQueued    = "rework_queued"    // 打回/失败后重新入队（attempt+1 边界）
	MarkerReviewRequested = "review_requested" // 进待评审（含证据核验结论）
	MarkerMerged          = "merged"
	MarkerLeaseLost       = "lease_lost"     // 孤儿化/租约过期重派
	MarkerFencedReject    = "fenced_reject"  // 旧代次 daemon 的写入被围栏拒绝
	MarkerOverride        = "override"       // 人工旁路（human_override）
	MarkerCostCheck       = "cost_check"     // 成本核验结论（model_cost.verify）
	MarkerPR              = "pr"             // PR 登记/更新
	MarkerReviewApprove   = "review_approve" // 评审批准
	MarkerReviewReject    = "review_reject"  // 评审打回（带 reason）
	MarkerInquire         = "inquire"        // agent 发起待确认问题
	MarkerAnswered        = "answered"       // 人答复待确认问题
	MarkerRework          = "rework"         // 返工要求落进上下文（reason_code）
	MarkerGate            = "gate_review"    // 第二路评审请求/结论（ADR-019）
	MarkerGateDowngrade   = "gate_downgrade" // 验收门降级合并（超窗未评审，含返工单）
	// MISON-41：取消/打断控制面的落点，以及大输出分块的截断标记。
	MarkerCancelRequested = "cancel_requested" // 取消意图已下达（带来源）
	MarkerCancelAck       = "cancel_ack"       // daemon 已收掉进程树（带 escalation）
	MarkerInterrupt       = "interrupt"        // 打断意图已下达
	MarkerInterruptAck    = "interrupt_ack"    // daemon 已停执行体（run 挂起）
	MarkerTruncated       = "truncated"        // 该条转录超限，已截断留痕
	MarkerChunkIncomplete = "chunk_incomplete" // 服务端收尾核验发现分块台账有缺口（返修 N5）
	// MISON-43：daemon 上报 PR / 状态回流读回 / 关键路径评审请求补发被业务拒绝。
	MarkerPRReported   = "pr_reported"   // daemon pr.created 落进转录流（含 PR 身份）
	MarkerGateDeferred = "gate_deferred" // 自动评审请求未发成（原因码可见，合并门仍 fail closed）
)

// ReplayUsage 是一条用量上报的逐段值。
type ReplayUsage struct {
	Model        string `json:"model,omitempty"`
	ProviderID   string `json:"provider_id,omitempty"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CacheRead    int64  `json:"cache_read_tokens,omitempty"`
	CostMicrousd int64  `json:"cost_microusd"`
	UnknownCost  bool   `json:"unknown_cost,omitempty"`
}

// ReplayTool 是从转录 payload 里识别出的工具调用/结果（尽力解析，认不出不标）。
type ReplayTool struct {
	Name    string `json:"name,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
}

// ReplayChunk 是一条超限转录事件的分块留痕（payload.chunk 的投影）。
type ReplayChunk struct {
	Index      int    `json:"index"`
	Count      int    `json:"count"`
	TotalBytes int    `json:"total_bytes"`
	KeptBytes  int    `json:"kept_bytes"`
	FullSHA256 string `json:"full_sha256"`
	KeptSHA256 string `json:"kept_sha256"`
	Truncated  bool   `json:"truncated"`
}

// ReplayItem 是时间线的一个节点。
type ReplayItem struct {
	At      string `json:"at"`
	Src     string `json:"src"` // daemon | server | audit | review | context
	Seq     int64  `json:"seq,omitempty"`
	Kind    string `json:"kind"`
	Marker  string `json:"marker,omitempty"`
	Attempt int32  `json:"attempt"`
	Text    string `json:"text,omitempty"`
	// Payload 是转录事件的原始 JSON（审计节点为脊柱 payload）。大字段仍在这里，
	// 前端截断展示；取全量走 transcript 分页端点。
	Payload        json.RawMessage `json:"payload,omitempty"`
	ReasonCode     string          `json:"reason_code,omitempty"`
	Usage          *ReplayUsage    `json:"usage,omitempty"`
	Tool           *ReplayTool     `json:"tool,omitempty"`
	CumulativeCost *int64          `json:"cumulative_cost_microusd,omitempty"`
	// Chunk 非空表示这条正文是超限分块上报的（MISON-41）；Truncated 是它的便捷位。
	Chunk     *ReplayChunk `json:"chunk,omitempty"`
	Truncated bool         `json:"truncated,omitempty"`
}

// ReplayAttempt 是单次尝试的汇总（多 attempt 切换对比用）。
type ReplayAttempt struct {
	Attempt           int32  `json:"attempt"`
	ClaimedAt         string `json:"claimed_at,omitempty"`
	EndedAt           string `json:"ended_at,omitempty"`
	Events            int    `json:"events"`
	UsageIn           int64  `json:"usage_in"`
	UsageOut          int64  `json:"usage_out"`
	CostMicrousd      int64  `json:"cost_microusd"`
	FailureReasonCode string `json:"failure_reason_code,omitempty"`
}

// ReplayFailure 定位失败点。Index 指向 timeline 下标（无锚点时 -1），前端据此
// 跳转并把视图切到对应 attempt。
type ReplayFailure struct {
	ReasonCode string `json:"reason_code"`
	Attempt    int32  `json:"attempt"`
	Index      int    `json:"index"`
	Src        string `json:"src"`
	Kind       string `json:"kind"`
}

// ReplayTotals 是整场回放的合计（成本/用量以 run_usage 权威行为准）。
type ReplayTotals struct {
	Events       int   `json:"events"` // 转录节点数（daemon+server 两列合计）
	Markers      int   `json:"markers"`
	InTok        int64 `json:"in_tok"`
	OutTok       int64 `json:"out_tok"`
	CostMicrousd int64 `json:"cost_microusd"`
	UnknownCost  bool  `json:"unknown_cost"`
}

// ReplayResult 是 GET /runs/{id}/replay 的服务端结果。
type ReplayResult struct {
	RunID         string          `json:"run_id"`
	IssueID       string          `json:"issue_id"`
	State         string          `json:"state"`
	Attempt       int32           `json:"attempt"`
	LastErrorCode string          `json:"last_error_code,omitempty"`
	Timeline      []ReplayItem    `json:"timeline"`
	Attempts      []ReplayAttempt `json:"attempts"`
	Failure       *ReplayFailure  `json:"failure,omitempty"`
	Truncated     bool            `json:"truncated"`
	// OutputTruncated 报告本场回放里存在被截断的超限转录（MISON-41；与上面按取回
	// 条数上限的 Truncated 是两件事，不能混成一个布尔）。
	OutputTruncated  bool         `json:"output_truncated"`
	ContextRevision  int32        `json:"context_revision"`
	ContextAvailable bool         `json:"context_available"`
	Totals           ReplayTotals `json:"totals"`
}

// mergeNode 是归并内部节点：保留真实时间做排序键（RFC3339 字符串的字典序与
// 时间序不等价——小数位截断会乱，必须按 time.Time 比）。
type mergeNode struct {
	ts   time.Time
	rank int // 同时刻的流序：daemon=0 server=1 audit=2 review=3 context=4
	item ReplayItem
}

type attemptBoundary struct {
	at      time.Time
	attempt int32
}

// RunReplay 组装一次 run 的回放时间线。权限沿用 run 读授权（GetRun 内判定，
// 私有项目收紧同样生效）；issue_context 只读（MISON-22 属主，本函数零写入）。
func (s *Service) RunReplay(ctx context.Context, sub authz.Subject, runID string, limit int32) (ReplayResult, error) {
	if limit <= 0 {
		limit = replayEventCapDefault
	}
	if limit > replayEventCapMax {
		limit = replayEventCapMax
	}
	run, err := s.GetRun(ctx, sub, runID)
	if err != nil {
		return ReplayResult{}, err
	}
	wsID := run.WorkspaceID
	q := s.q()

	events, err := q.ListRunEventsForReplay(ctx, sqlc.ListRunEventsForReplayParams{
		WorkspaceID: wsID, RunID: runID, Limit: limit,
	})
	if err != nil {
		return ReplayResult{}, newError(httpStatusInternal, "list_run_events", err.Error())
	}
	audits, err := q.ListRunAuditEvents(ctx, sqlc.ListRunAuditEventsParams{
		WorkspaceID: wsID, RunID: &runID, Limit: replayAuditCap,
	})
	if err != nil {
		return ReplayResult{}, newError(httpStatusInternal, "list_run_audit_events", err.Error())
	}
	decisions, err := q.ListReviewDecisionsByRun(ctx, sqlc.ListReviewDecisionsByRunParams{
		WorkspaceID: wsID, RunID: runID,
	})
	if err != nil {
		return ReplayResult{}, newError(httpStatusInternal, "list_review_decisions", err.Error())
	}
	usageRow, uerr := q.GetRunUsage(ctx, runID)
	if uerr != nil && !errors.Is(uerr, pgx.ErrNoRows) {
		return ReplayResult{}, newError(httpStatusInternal, "get_run_usage", uerr.Error())
	}

	res := ReplayResult{
		RunID: run.ID, IssueID: run.IssueID, State: run.State, Attempt: run.Attempt,
		LastErrorCode: derefStr(run.LastErrorCode),
		Truncated:     len(events) == int(limit),
	}

	// issue_context：问答与返工条目按本 run 过滤后并入。无行（404）= 还没记上下文，
	// 是正常态；其余错误上抛，不静默。
	var ctxState IssueContextState
	ctxView, cerr := s.GetIssueContext(ctx, sub, run.IssueID)
	if cerr == nil {
		ctxState = ctxView.State
		res.ContextRevision = ctxView.Row.Revision
		res.ContextAvailable = true
	} else {
		var se *Error
		if !errors.As(cerr, &se) || se.Status != 404 {
			return ReplayResult{}, cerr
		}
	}

	// 1) 审计脊柱节点 + attempt 边界。
	var boundaries []attemptBoundary
	nodes := make([][]mergeNode, 5)
	for _, ev := range audits {
		it, bd := auditItem(ev)
		nodes[2] = append(nodes[2], mergeNode{ts: ev.Ts, rank: 2, item: it})
		if bd != nil {
			boundaries = append(boundaries, *bd)
		}
	}
	sort.Slice(boundaries, func(i, j int) bool { return boundaries[i].at.Before(boundaries[j].at) })
	attemptOf := func(ts time.Time) int32 {
		a := int32(0)
		for _, bd := range boundaries {
			if !ts.Before(bd.at) {
				a = bd.attempt
			}
		}
		return a
	}
	// 审计节点补 attempt（rework_queued 边界自身落在边界时刻上，attemptOf 含等号，
	// 取到的就是提升后的新 attempt）。
	for i := range nodes[2] {
		nodes[2][i].item.Attempt = attemptOf(nodes[2][i].ts)
	}

	// 2) 转录两条流（SQL 已按 src,seq 排好；流内即权威序）。
	// MISON-49：attempt 用写入事务里盖好的定号，不再拿 created_at（库钟）对
	// 边界 ts（app 钟）做跨源比较。
	for _, re := range events {
		it := s.transcriptItem(ctx, q, wsID, re)
		it.Attempt = re.Attempt
		if re.Src == "server" {
			nodes[1] = append(nodes[1], mergeNode{ts: re.CreatedAt, rank: 1, item: it})
		} else {
			nodes[0] = append(nodes[0], mergeNode{ts: re.CreatedAt, rank: 0, item: it})
		}
	}

	// 3) 评审决策（按决策时间成流，多条时保持时间序进归并）。
	sort.Slice(decisions, func(i, j int) bool {
		return decisions[i].DecidedAt.Before(decisions[j].DecidedAt)
	})
	for _, d := range decisions {
		marker := MarkerReviewApprove
		reasonCode := ""
		if d.Decision == "reject" {
			marker = MarkerReviewReject
			// 打回是"这一轮失败"的权威结论，给失败定位器一个可锚点的 reason_code。
			reasonCode = "review_rejected"
		}
		nodes[3] = append(nodes[3], mergeNode{ts: d.DecidedAt, rank: 3, item: ReplayItem{
			At: formatTS(d.DecidedAt), Src: "review", Kind: d.Decision, Marker: marker,
			Attempt: d.Attempt, ReasonCode: reasonCode, // MISON-49：决策归属取写侧定号
			Text: clipText(fmt.Sprintf("决策 %s head_sha=%s %s", d.Decision, shortSHA(d.HeadSha), d.Reason), replayTextRunes),
		}})
	}

	// 4) 上下文条目。时间戳字段由服务层自写（RFC3339），解析不了按数据异常报错，
	//    不静默丢节点——回放里少一条问答就是少一条事实。
	if res.ContextAvailable {
		for _, qi := range ctxState.OpenQuestions {
			if qi.RunID != runID {
				continue
			}
			if qi.AskedAt != "" {
				at, perr := parseCtxTS(qi.AskedAt)
				if perr != nil {
					return ReplayResult{}, newError(httpStatusInternal, "parse_context_ts", perr.Error())
				}
				nodes[4] = append(nodes[4], mergeNode{ts: at, rank: 4, item: ReplayItem{
					At: formatTS(at), Src: "context", Kind: "question", Marker: MarkerInquire,
					Attempt: attemptOf(at), Text: clipText(qi.Question, replayTextRunes),
				}})
			}
			if qi.Status == "answered" && qi.AnsweredAt != "" {
				at, perr := parseCtxTS(qi.AnsweredAt)
				if perr != nil {
					return ReplayResult{}, newError(httpStatusInternal, "parse_context_ts", perr.Error())
				}
				nodes[4] = append(nodes[4], mergeNode{ts: at, rank: 4, item: ReplayItem{
					At: formatTS(at), Src: "context", Kind: "answer", Marker: MarkerAnswered,
					Attempt: attemptOf(at),
					Text:    clipText(fmt.Sprintf("答复（%s）：%s", qi.AnswerSource, qi.Answer), replayTextRunes),
				}})
			}
		}
		for _, rw := range ctxState.Rework {
			if rw.RunID != runID || rw.At == "" {
				continue
			}
			at, perr := parseCtxTS(rw.At)
			if perr != nil {
				return ReplayResult{}, newError(httpStatusInternal, "parse_context_ts", perr.Error())
			}
			nodes[4] = append(nodes[4], mergeNode{ts: at, rank: 4, item: ReplayItem{
				At: formatTS(at), Src: "context", Kind: "rework", Marker: MarkerRework,
				// MISON-49：返工条目自带"要在哪一轮被修掉"的写侧号码（issue_context 存值），
				// 不再拿上下文时间戳（注入时钟）对边界（app 时钟）推断。
				Attempt: int32(rw.Attempt), ReasonCode: rw.ReasonCode,
				Text: clipText(fmt.Sprintf("[%s] %s", rw.Source, rw.Reason), replayTextRunes),
			}})
		}
	}

	// 5) k 路归并：各流内部保序，跨流按时间；同时刻按流序 daemon→server→audit→review→context。
	sort.Slice(nodes[4], func(i, j int) bool { return nodes[4][i].ts.Before(nodes[4][j].ts) })
	res.Timeline = mergeNodes(nodes)

	// 6) 累计成本（合并后按时间线累加）与 attempt 汇总。
	var cum int64
	byAttempt := map[int32]*ReplayAttempt{}
	ensure := func(a int32) *ReplayAttempt {
		if r, ok := byAttempt[a]; ok {
			return r
		}
		r := &ReplayAttempt{Attempt: a}
		byAttempt[a] = r
		return r
	}
	for i := range res.Timeline {
		it := &res.Timeline[i]
		if it.Usage != nil {
			cum += it.Usage.CostMicrousd
			c := cum
			it.CumulativeCost = &c
		}
		a := ensure(it.Attempt)
		if it.Src == "daemon" || it.Src == "server" {
			a.Events++
			if a.ClaimedAt == "" {
				a.ClaimedAt = it.At
			}
			a.EndedAt = it.At
		}
		if it.Usage != nil {
			a.UsageIn += it.Usage.InputTokens
			a.UsageOut += it.Usage.OutputTokens
			a.CostMicrousd += it.Usage.CostMicrousd
		}
		switch it.Marker {
		case MarkerBlocked, MarkerFail, MarkerReviewReject, MarkerLeaseLost, MarkerFencedReject:
			if it.ReasonCode != "" {
				a.FailureReasonCode = it.ReasonCode
			}
		case MarkerMerged:
			a.FailureReasonCode = "" // 成功收尾，此前错误不再是该 attempt 的失败点
		case MarkerClaim:
			if a.ClaimedAt == "" {
				a.ClaimedAt = it.At
			}
		}
	}
	for a := int32(0); a <= run.Attempt; a++ {
		ensure(a) // 没产生任何节点的 attempt 也要能列出来（对比视图不缺位）
	}
	res.Attempts = make([]ReplayAttempt, 0, len(byAttempt))
	for a := int32(0); a <= run.Attempt; a++ {
		res.Attempts = append(res.Attempts, *byAttempt[a])
	}

	// 7) 失败定位：时间线上最后一个"带 reason_code 的失败类节点"；没有但 run 停在
	//    错误态时用 run.last_error_code 兜底锚到该 attempt 的最后一个节点。
	for i := len(res.Timeline) - 1; i >= 0; i-- {
		it := res.Timeline[i]
		if it.ReasonCode != "" && (it.Marker == MarkerBlocked || it.Marker == MarkerFail ||
			it.Marker == MarkerReviewReject || it.Marker == MarkerFencedReject ||
			it.Marker == MarkerLeaseLost || it.Marker == MarkerRework) {
			res.Failure = &ReplayFailure{
				ReasonCode: it.ReasonCode, Attempt: it.Attempt, Index: i, Src: it.Src, Kind: it.Kind,
			}
			break
		}
	}
	if res.Failure == nil && res.LastErrorCode != "" &&
		(run.State == domain.RunFailed || run.State == domain.RunBlocked || run.State == domain.RunOrphaned) {
		anchor := -1
		for i := len(res.Timeline) - 1; i >= 0; i-- {
			if res.Timeline[i].Attempt == run.Attempt {
				anchor = i
				break
			}
		}
		res.Failure = &ReplayFailure{
			ReasonCode: res.LastErrorCode, Attempt: run.Attempt, Index: anchor, Src: "run", Kind: "state",
		}
	}

	for _, it := range res.Timeline {
		if it.Marker != "" {
			res.Totals.Markers++
		}
		if it.Truncated {
			res.OutputTruncated = true
		}
	}
	res.Totals.Events = len(events)
	res.Totals.InTok = usageRow.InTok
	res.Totals.OutTok = usageRow.OutTok
	if usageRow.CostMicrousd != nil {
		res.Totals.CostMicrousd = *usageRow.CostMicrousd
	}
	res.Totals.UnknownCost = usageRow.UnknownCost
	return res, nil
}

// auditItem 把一条脊柱事件映射成时间线节点；run.transition to=queued（带 attempt 提升）
// 额外返回 attempt 边界。
func auditItem(ev sqlc.Event) (ReplayItem, *attemptBoundary) {
	reason := derefStr(ev.Reason)
	var p struct {
		From             string `json:"from"`
		To               string `json:"to"`
		Attempt          *int32 `json:"attempt"`
		LeaseEpoch       int64  `json:"lease_epoch"`
		VerifiedBy       string `json:"verified_by"`
		RuntimeID        string `json:"runtime_id"`
		MsgType          string `json:"msg_type"`
		CancelSource     string `json:"cancel_source"`
		CancelEscalation string `json:"cancel_escalation"`
		CancelTreeGone   *bool  `json:"cancel_tree_gone"`
	}
	// 脊柱 payload 由写入侧自产，结构演进时缺字段只影响节点信息量，不算读失败。
	_ = json.Unmarshal(ev.Payload, &p)
	it := ReplayItem{
		At: formatTS(ev.Ts), Src: "audit", Seq: ev.Seq, Kind: ev.Verb,
		Payload: json.RawMessage(append([]byte(nil), ev.Payload...)),
	}
	switch ev.Verb {
	case "run.claim":
		it.Marker = MarkerClaim
		it.Text = fmt.Sprintf("daemon 认领（lease_epoch=%d runtime=%s）", p.LeaseEpoch, p.RuntimeID)
	case "run.transition":
		it.Text = fmt.Sprintf("状态迁移 %s → %s", p.From, p.To)
		switch p.To {
		case domain.RunCancelling, domain.RunCancelled:
			it.Marker = MarkerCancel
			if p.CancelSource != "" {
				it.Text += "（取消来源=" + sourceOf(p.CancelSource)
				if p.CancelEscalation != "" {
					it.Text += "，信号链=" + escalationOf(p.CancelEscalation)
				}
				if p.CancelTreeGone != nil && !*p.CancelTreeGone {
					it.Text += "，进程树未确认收干净"
				}
				it.Text += "）"
			}
		case domain.RunFailed:
			it.Marker = MarkerFail
			it.ReasonCode = reason
		case domain.RunReview:
			it.Marker = MarkerReviewRequested
			if p.VerifiedBy != "" {
				it.Text += fmt.Sprintf("（证据核验=%s）", p.VerifiedBy)
			}
		case domain.RunMerged:
			it.Marker = MarkerMerged
		case domain.RunQueued:
			if p.From == domain.RunReview || p.From == domain.RunFailed {
				it.Marker = MarkerReworkQueued
			} else {
				it.Marker = MarkerTransition
			}
			if p.Attempt != nil && *p.Attempt > 0 {
				return it, &attemptBoundary{at: ev.Ts, attempt: *p.Attempt}
			}
		case domain.RunBlocked:
			it.Marker = MarkerBlocked
			it.ReasonCode = reason
			it.Text = "证据核验未过，落入 blocked"
		case domain.RunOrphaned:
			it.Marker = MarkerLeaseLost
			it.ReasonCode = reason
		default:
			it.Marker = MarkerTransition
		}
	case "run.block":
		it.Marker = MarkerBlocked
		it.ReasonCode = reason
		it.Text = "证据核验未过，落入 blocked"
	case "run.requeue", "run.orphan":
		it.Marker = MarkerLeaseLost
		it.ReasonCode = reason
		it.Text = "租约过期，服务端回收重派"
	case "run.cancel":
		// 仅历史审计行：MISON-51 起 cancelling 的收口改走 run.transition（扫尾带
		// cancel_escalation 留痕），RecoverExpiredLeases 不再写这个 verb；保留渲染
		// 是为了读得动旧数据。
		it.Marker = MarkerCancel
		it.Text = "租约过期兜底取消"
	case "run.interrupt":
		it.Marker = MarkerInterruptAck
		it.Text = "打断已确认（执行体已停，run 挂起）"
		it.ReasonCode = reason
	case "run.fenced_reject":
		it.Marker = MarkerFencedReject
		it.ReasonCode = reason
		it.Text = fmt.Sprintf("旧代次写入被拒（%s）", p.MsgType)
	case "run.human_override":
		it.Marker = MarkerOverride
		it.Text = "人工旁路（human_override）"
	case "model_cost.verify":
		it.Marker = MarkerCostCheck
		it.ReasonCode = reason
		it.Text = "成本核验落账"
	case auditGateRequested, auditGateVerdict:
		it.Marker = MarkerGate
		it.Text = auditGateLabel(ev.Verb)
	case auditGateDowngrade:
		// 降级必须在时间线上单独可见（ADR-019 决策 3："降级不留静默"）。
		it.Marker = MarkerGateDowngrade
		it.Text = "验收门降级合并：Verifier 超时未结论，已自动开返工单"
	default:
		if strings.HasPrefix(ev.Verb, "pr.") {
			it.Marker = MarkerPR
			it.Text = ev.Verb
		}
	}
	return it, nil
}

// auditGateLabel 把 gate 审计 verb 翻成回放节点短语（payload 由本服务自产）。
func auditGateLabel(verb string) string {
	switch verb {
	case auditGateRequested:
		return "发起第二路评审请求"
	case auditGateVerdict:
		return "第二路评审结论已回流"
	default:
		return verb
	}
}

// transcriptItem 把一条 run_event 映射成时间线节点：usage 结构化、live_note 标 steer、
// 其余尽力抽工具与文本摘要。
func (s *Service) transcriptItem(ctx context.Context, q *sqlc.Queries, wsID string, re sqlc.RunEvent) ReplayItem {
	it := ReplayItem{
		At: formatTS(re.CreatedAt), Src: re.Src, Seq: re.Seq, Kind: re.Kind,
		Payload: json.RawMessage(append([]byte(nil), re.Payload...)),
	}
	switch re.Kind {
	case runEventChunkIncomplete:
		// 服务端收尾核验发现的台账缺口（返修 N5）：必须能读出"缺哪几块、自报与实收差多少"，
		// 并把本场标成有输出缺口（与 truncated 同一条便捷位），否则"看得见"只是多一个 kind。
		it.Marker = MarkerChunkIncomplete
		it.Text = chunkIncompleteDigest(re.Payload)
		it.Truncated = true
	case runEventCancelRequested, runEventCancelAcked,
		runEventInterruptRequested, runEventInterruptAcked:
		it.Marker, it.Text = stopEventNode(re.Kind, re.Payload)
		if it.Text == "" {
			it.Text = re.Kind
		}
	case "usage":
		var u struct {
			Model       string `json:"model"`
			ProviderID  string `json:"provider_id"`
			Input       int64  `json:"input_tokens"`
			Output      int64  `json:"output_tokens"`
			CacheRead   int64  `json:"cache_read_input_tokens"`
			Cost        int64  `json:"cost_microusd"`
			UnknownCost bool   `json:"unknown_cost"`
		}
		_ = json.Unmarshal(re.Payload, &u)
		it.Marker = MarkerUsage
		it.Usage = &ReplayUsage{
			Model: u.Model, ProviderID: u.ProviderID,
			InputTokens: u.Input, OutputTokens: u.Output, CacheRead: u.CacheRead,
			CostMicrousd: u.Cost, UnknownCost: u.UnknownCost,
		}
		it.Text = fmt.Sprintf("用量 +%d in / +%d out", u.Input, u.Output)
	case "live_note":
		it.Marker = MarkerSteer
		var ln struct {
			CommentID  string `json:"comment_id"`
			AuthorType string `json:"author_type"`
			AuthorID   string `json:"author_id"`
		}
		_ = json.Unmarshal(re.Payload, &ln)
		text := "运行中注入（steer）"
		// MISON-46：留痕要能看出是谁注入的（载荷里本来就记着作者，时间线上也点出来）。
		if ln.AuthorType != "" || ln.AuthorID != "" {
			text += fmt.Sprintf(" · 来源 %s:%s", ln.AuthorType, ln.AuthorID)
		}
		if ln.CommentID != "" {
			// 正文在评论表；删过的评论只留引用。读不到不阻断回放（引用缺失可见）。
			if cm, cerr := q.GetComment(ctx, sqlc.GetCommentParams{WorkspaceID: wsID, ID: ln.CommentID}); cerr == nil {
				text += "：" + clipText(cm.Content, replayTextRunes)
			} else {
				text += fmt.Sprintf("（评论 %s 不可读或已删除）", ln.CommentID)
			}
		}
		it.Text = text
	case "result":
		it.Text = resultDigest(re.Payload)
	case prReportKind:
		// MISON-43：daemon 上报的 PR 身份节点——回放里直接读哪条 PR 经 daemon 通道
		// 进了生命周期（url/number/head），不必翻审计链。
		var rr struct {
			URL      string `json:"url"`
			Number   int64  `json:"number"`
			HeadSHA  string `json:"head_sha"`
			Provider string `json:"provider"`
		}
		_ = json.Unmarshal(re.Payload, &rr)
		it.Marker = MarkerPRReported
		it.Text = fmt.Sprintf("daemon 上报 PR !%d（%s，head %s，来源 %s）",
			rr.Number, rr.URL, shortSHA(rr.HeadSHA), rr.Provider)
	case "pr_sync":
		var ps struct {
			Changes   []string `json:"changes"`
			PRNumber  int64    `json:"pr_number"`
			HostState string   `json:"host_state"`
			Trigger   string   `json:"trigger"`
		}
		_ = json.Unmarshal(re.Payload, &ps)
		it.Marker = MarkerPR
		it.Text = fmt.Sprintf("PR !%d 状态读回：%s（host=%s，触发 %s）",
			ps.PRNumber, strings.Join(ps.Changes, ","), ps.HostState, ps.Trigger)
	case runEventGateDeferred:
		var gd struct {
			PRNumber int64  `json:"pr_number"`
			Code     string `json:"code"`
		}
		_ = json.Unmarshal(re.Payload, &gd)
		it.Marker = MarkerGateDeferred
		it.Text = fmt.Sprintf("关键路径评审请求自动发起被拒（PR !%d：%s）——补发标记保留，合并门前必须解决", gd.PRNumber, gd.Code)
	default:
		tool, text := extractToolText(re.Payload)
		it.Tool = tool
		it.Text = text
	}
	// 超限分块：把留痕头投影出来，回放里能直接看出"这条被截了、原文多大、哈希是什么"。
	if meta, ok := protocol.ChunkMetaOf(re.Payload); ok {
		it.Chunk = &ReplayChunk{
			Index: meta.Index, Count: meta.Count, TotalBytes: meta.TotalBytes,
			KeptBytes: meta.KeptBytes, FullSHA256: meta.FullSHA256,
			KeptSHA256: meta.KeptSHA256, Truncated: meta.Truncated,
		}
		it.Truncated = meta.Truncated
		it.Marker = MarkerTruncated
		it.Text = protocol.ChunkSummary(meta)
	}
	return it
}

// stopEventNode 把取消/打断的意图与 ack 事件映射成回放节点（来源、信号链、是否收干净）。
func stopEventNode(kind string, raw []byte) (marker, text string) {
	var intent stopIntentEvent
	var ack stopAckEvent
	_ = json.Unmarshal(raw, &intent)
	_ = json.Unmarshal(raw, &ack)
	switch kind {
	case runEventCancelRequested:
		return MarkerCancelRequested, clipText("取消已下达（来源 "+sourceOf(intent.Source)+
			"，reason="+intent.Reason+"）", replayTextRunes)
	case runEventCancelAcked:
		src := ack.Source
		if src == "" {
			src = intent.Source
		}
		return MarkerCancelAck, clipText("取消已确认（来源 "+sourceOf(src)+"，信号链="+
			escalationOf(ack.Escalation)+"，进程树"+goneWord(ack.TreeGone, ack.ResidualPIDs)+"）", replayTextRunes)
	case runEventInterruptRequested:
		return MarkerInterrupt, clipText("打断已下达（来源 "+sourceOf(intent.Source)+
			"，reason="+intent.Reason+"）", replayTextRunes)
	case runEventInterruptAcked:
		return MarkerInterruptAck, clipText("打断已确认（来源 "+sourceOf(ack.Source)+
			"，信号链="+escalationOf(ack.Escalation)+"，执行体"+goneWord(ack.TreeGone, ack.ResidualPIDs)+"）", replayTextRunes)
	}
	return "", ""
}

// chunkIncompleteDigest 把一条 chunk_incomplete 留痕压成一行可读摘要（缺失位置、台账
// 自报值与实际值）。payload 由本服务自产，解析失败也只退回 kind，不让回放读不出。
func chunkIncompleteDigest(raw []byte) string {
	var f chunkIntegrityFinding
	if err := json.Unmarshal(raw, &f); err != nil {
		return runEventChunkIncomplete
	}
	gap := "无"
	switch {
	case len(f.MissingIndexes) > 0:
		gap = "缺 " + intsLabel(f.MissingIndexes)
	case len(f.DuplicateIndexes) > 0:
		gap = "重复 " + intsLabel(f.DuplicateIndexes)
	}
	why := f.Reason
	if why == "" {
		why = "unknown"
	}
	text := fmt.Sprintf("超限分块核验发现缺口（%s）：该场共 %d 块，收到 %d 块，缺/重：%s；"+
		"自报保留 %d 字节（实收 %d 字节），full=%s",
		why, f.Count, f.Received, gap, f.KeptBytes, f.ActualKeptBytes, shortDigest(f.FullSHA256))
	if f.KeptSHA256 != "" && f.ActualKeptSHA256 != "" && f.KeptSHA256 != f.ActualKeptSHA256 {
		text += fmt.Sprintf("，自报 kept=%s 与实收 kept=%s 不一致",
			shortDigest(f.KeptSHA256), shortDigest(f.ActualKeptSHA256))
	}
	return clipText(text, replayTextRunes)
}

// shortDigest 取 sha256:<hex> 的前 12 位十六进制，摘要里够区分又不把整行撑爆。
func shortDigest(h string) string {
	if len(h) <= 20 {
		return h
	}
	return h[:19] + "…"
}

// intsLabel 形如 "3,5"（块序号从 1 起算更贴近人读，这里保留 0 基与封套一致）。
func intsLabel(xs []int) string {
	parts := make([]string, 0, len(xs))
	for _, x := range xs {
		parts = append(parts, strconv.Itoa(x))
	}
	return strings.Join(parts, ",")
}

func sourceOf(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func escalationOf(e string) string {
	if e == "" {
		return "unknown"
	}
	return e
}

func goneWord(gone bool, residual int) string {
	if gone {
		return "已收干净"
	}
	return fmt.Sprintf("未确认收干净（残留≥%d）", maxInt(residual, 1))
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// extractToolText 从 harness 流式事件 payload 里找工具块与可读文本。兼容形态：
// {message:{content:[{type:tool_use,name}|{type:tool_result,is_error}|{type:text,text}]}}、
// {content:[...]}、{text}、{result}。识别不了返回空——payload 原样带出，不算错误。
func extractToolText(raw []byte) (*ReplayTool, string) {
	var probe struct {
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
		Result  string          `json:"result"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, ""
	}
	blocks := probe.Message.Content
	if len(blocks) == 0 {
		blocks = probe.Content
	}
	var tool *ReplayTool
	var texts []string
	var arr []struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		IsError bool   `json:"is_error"`
		Text    string `json:"text"`
	}
	if err := json.Unmarshal(blocks, &arr); err == nil {
		for _, b := range arr {
			switch b.Type {
			case "tool_use":
				tool = &ReplayTool{Name: b.Name}
			case "tool_result":
				if tool == nil {
					tool = &ReplayTool{Name: "tool_result"}
				}
				tool.IsError = b.IsError
			case "text":
				if b.Text != "" {
					texts = append(texts, b.Text)
				}
			}
		}
	}
	if len(texts) == 0 && probe.Text != "" {
		texts = append(texts, probe.Text)
	}
	if len(texts) == 0 && probe.Result != "" {
		texts = append(texts, probe.Result)
	}
	return tool, clipText(strings.TrimSpace(strings.Join(texts, " ")), replayTextRunes)
}

func resultDigest(raw []byte) string {
	var r struct {
		Summary string `json:"summary"`
		Result  string `json:"result"`
	}
	_ = json.Unmarshal(raw, &r)
	if r.Summary != "" {
		return clipText("完成摘要："+r.Summary, replayTextRunes)
	}
	if r.Result != "" {
		return clipText(r.Result, replayTextRunes)
	}
	return ""
}

// mergeNodes 稳定 k 路归并：输入各自按 ts 有序（同一 src 的 seq 序可能与 ts 乱序，
// 归并不重排流内序），输出按 (ts, 流序) 的确定全序。
func mergeNodes(streams [][]mergeNode) []ReplayItem {
	idx := make([]int, len(streams))
	total := 0
	for _, st := range streams {
		total += len(st)
	}
	out := make([]ReplayItem, 0, total)
	for {
		best := -1
		for k, st := range streams {
			if idx[k] >= len(st) {
				continue
			}
			if best == -1 {
				best = k
				continue
			}
			// 严格更早才换流：同 ts 保留流序（rank 小者先），全序确定。
			if st[idx[k]].ts.Before(streams[best][idx[best]].ts) {
				best = k
			}
		}
		if best == -1 {
			return out
		}
		out = append(out, streams[best][idx[best]].item)
		idx[best]++
	}
}

func formatTS(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// parseCtxTS 解析 issue_context 自写的 RFC3339 时间戳；坏值报错（数据异常要可见）。
func parseCtxTS(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("issue_context 时间戳不是 RFC3339: %q", s)
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n])) + "…"
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
