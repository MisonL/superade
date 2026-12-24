package service

// MISON-19（M5-F）· `GET /api/v1/metrics/summary`：SPEC-P1-01 §6 可采指标的联合口径。
//
// 五项指标逐条注释（口径 + 数据源；取数 SQL 与可见性谓词在 db/queries/metrics.sql）：
//
//  1. lead time（§6 Lead Time）
//     口径：issue.created_at → 该 issue 交付 run 的最新 approve review_decision.decided_at，
//     单位秒。数据源：issue ⋈ run ⋈ review_decision（MetricsDeliveredRunFacts）。
//  2. 一次通过率（§6 一次通过率）
//     口径：已交付 run 中「从未被 reject 打回」的占比；分母 = 窗口内已交付 run 数。
//     数据源：同上，reworked = 该 run 存在 reject 决策。
//  3. 返工率（§6 返工率 reject→attempt>1）
//     口径：已交付 run 中经历过评审打回（reject，落库形态为 attempt+1 重队列）的占比；
//     与一次通过率互补（同一分母）。rejections 为窗口内打回决策的绝对条数。
//     不用裸 attempt>1 判定：failed 重试边同样递增 attempt，会把失败重试误计成评审返工。
//  4. 评审等待时长（§6 人工 review 耗时占比的绝对量形态）
//     口径：run.review_requested_at → approve.decided_at（最后一段；打回前的旧段
//     时间戳被重请求覆盖，不可复原，宁缺毋假）。数据源：同 1，仅两侧均非空且
//     decided_at ≥ requested_at 的行计入。
//  5. 每项目成本（§6 每项目成本）
//     口径：run_usage × model_price 的核验权威值按 project 聚合（0009 + MISON-26
//     final 收紧，与看板小计一致）；unknown 行只计数不折算。数据源：
//     MetricsProjectCost（run ⋈ run_usage ⟕ run_cost_check，按 issue.project 分组）。
//
// 公共约束：一律 workspace 强制过滤 + MISON-29 私有项目谓词（非成员不可见即不计数、
// 不计费）；window ∈ {7d,30d,90d}，缺省全量；avg/p50 在服务层由逐行事实计算
// （p50 用线性插值，与 percentile_cont(0.5) 同定义，e2e 以手写 SQL 对账）。

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/store/sqlc"
)

// MetricStat 是一个时长类指标的分布摘要。
type MetricStat struct {
	Samples    int64   `json:"samples"`
	AvgSeconds float64 `json:"avg_seconds"`
	P50Seconds float64 `json:"p50_seconds"`
	Definition string  `json:"definition"`
}

// MetricRate 是一个占比类指标（分子/分母显式给出，可复核）。
type MetricRate struct {
	Numerator   int64   `json:"numerator"`
	Denominator int64   `json:"denominator"`
	Rate        float64 `json:"rate"`
	Definition  string  `json:"definition"`
}

// ProjectCostRow 是每项目成本的一行；ProjectID 空串 = 未挂项目的 run。
type ProjectCostRow struct {
	ProjectID    string `json:"project_id"`
	ProjectName  string `json:"project_name"`
	CostMicrousd int64  `json:"cost_microusd"`
	Runs         int64  `json:"runs"`
	UnknownRuns  int64  `json:"unknown_runs"`
}

// ReworkStat 是返工率：占比 + 打回决策绝对数。
type ReworkStat struct {
	MetricRate
	Rejections int64 `json:"rejections"`
}

// MetricsSummary 是 GET /metrics/summary 的响应体。
type MetricsSummary struct {
	Window            string           `json:"window"`
	GeneratedAt       time.Time        `json:"generated_at"`
	LeadTime          MetricStat       `json:"lead_time"`
	FirstPass         MetricRate       `json:"first_pass_rate"`
	Rework            ReworkStat       `json:"rework_rate"`
	ReviewWait        MetricStat       `json:"review_wait"`
	PerProject        []ProjectCostRow `json:"per_project_cost"`
	TotalCostMicrousd int64            `json:"total_cost_microusd"`
}

// MetricsSummary 聚合 §6 指标（只读；无审计——读面不入事件脊柱，与 dashboard/usage 一致）。
func (s *Service) MetricsSummary(ctx context.Context, sub authz.Subject, window, projectID string) (MetricsSummary, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return MetricsSummary{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbRead, "run", ""); err != nil {
		return MetricsSummary{}, err
	}
	var since *time.Time
	if window != "" {
		w, ok := windowFromSpec(window)
		if !ok {
			return MetricsSummary{}, errInvalid("invalid_window", "window 只能是 7d|30d|90d")
		}
		t := s.now().Add(-w)
		since = &t
	}
	var pid *string
	if projectID != "" {
		p := projectID
		pid = &p
	}
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	params := sqlc.MetricsDeliveredRunFactsParams{
		WorkspaceID: wsID, Since: since, ProjectID: pid,
		ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
	}

	out := MetricsSummary{Window: window, GeneratedAt: s.now().UTC()}
	facts, err := s.q().MetricsDeliveredRunFacts(ctx, params)
	if err != nil {
		return MetricsSummary{}, newError(httpStatusInternal, "metrics_facts", err.Error())
	}
	var leadSecs, waitSecs []float64
	var firstPass, reworked int64
	for _, f := range facts {
		if f.DeliveredAt.IsZero() {
			// WHERE EXISTS 已保证有 approve 决策；零值只可能是异常行，跳过而非猜测。
			continue
		}
		leadSecs = append(leadSecs, f.DeliveredAt.Sub(f.IssueCreated).Seconds())
		if f.Reworked {
			reworked++
		} else {
			firstPass++
		}
		// 评审等待只取可信段：请求与批准都在、且顺序成立。
		if f.ReviewRequestedAt != nil && !f.ReviewRequestedAt.IsZero() {
			if d := f.DeliveredAt.Sub(*f.ReviewRequestedAt).Seconds(); d >= 0 {
				waitSecs = append(waitSecs, d)
			}
		}
	}
	out.LeadTime = statOf(leadSecs, "issue.created_at → review_decision(approve).decided_at")
	delivered := int64(len(facts))
	out.FirstPass = rateOf(firstPass, delivered, "delivered runs without any review reject / delivered runs")
	out.Rework.MetricRate = rateOf(reworked, delivered, "delivered runs with a review reject (attempt+1) / delivered runs")
	rej, err := s.q().MetricsRejectDecisionCount(ctx, sqlc.MetricsRejectDecisionCountParams{
		WorkspaceID: wsID, Since: since, ProjectID: pid,
		ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
	})
	if err != nil {
		return MetricsSummary{}, newError(httpStatusInternal, "metrics_rejections", err.Error())
	}
	out.Rework.Rejections = rej
	out.ReviewWait = statOf(waitSecs, "run.review_requested_at → review_decision(approve).decided_at")

	rows, err := s.q().MetricsProjectCost(ctx, sqlc.MetricsProjectCostParams{
		WorkspaceID: wsID, Since: since, ProjectID: pid,
		ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
	})
	if err != nil {
		return MetricsSummary{}, newError(httpStatusInternal, "metrics_cost", err.Error())
	}
	for _, r := range rows {
		out.PerProject = append(out.PerProject, ProjectCostRow{
			ProjectID: r.ProjectID, ProjectName: r.ProjectName,
			CostMicrousd: r.CostMicrousd, Runs: r.Runs, UnknownRuns: r.UnknownRuns,
		})
		out.TotalCostMicrousd += r.CostMicrousd
	}
	if out.PerProject == nil {
		out.PerProject = []ProjectCostRow{}
	}
	return out, nil
}

// statOf 汇总时长样本：count / avg / p50（线性插值中位数，与 percentile_cont(0.5)
// 同定义，保证与手工 SQL 对账一致）。
func statOf(samples []float64, definition string) MetricStat {
	st := MetricStat{Definition: definition}
	if len(samples) == 0 {
		return st
	}
	sort.Float64s(samples)
	var sum float64
	for _, v := range samples {
		sum += v
	}
	st.Samples = int64(len(samples))
	st.AvgSeconds = round6(sum / float64(len(samples)))
	st.P50Seconds = round6(percentileCont(samples, 0.5))
	return st
}

// percentileCont 是连续插值分位数（输入须已升序）。
func percentileCont(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 1 {
		return sorted[0]
	}
	idx := p * float64(n-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (sorted[hi]-sorted[lo])*(idx-float64(lo))
}

func rateOf(num, den int64, definition string) MetricRate {
	r := MetricRate{Numerator: num, Denominator: den, Definition: definition}
	if den > 0 {
		r.Rate = round6(float64(num) / float64(den))
	}
	return r
}

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}
