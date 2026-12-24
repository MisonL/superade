package service

// 看板三视图与成本归因（MISON-12 / SPEC-P1-01 §4-11、§6）：
// 在跑 / 待评审 / 阻塞 + 按 issue|agent|project 的成本聚合。
// 只读，workspace 强制过滤；成本口径 = run_usage.cost_microusd 之和
// （daemon 上报时已按 provider×price 折算，unknown_cost 单独标记不折算）。
// MISON-29（SPEC-P1-01 §4-1）：聚合按调用者成员关系收窄——私有项目的
// run 计数、issue 标题与项目名对非成员不可见；owner/admin 治理例外沿用
// viewerArgs 单点，agent 按 project_member(member_type=agent) 命中。
// MISON-26（M5-I）：三视图各桶补 buckets 分组（by_agent / by_member + 每桶成本小计，
// 成本吃 MISON-23 的 final 核验值，unknown_cost 计数量不折金额）；阻塞桶按
// reason_code 归因（evidence_unverified / inquire_awaiting_human /
// human_override_pending / unknown），在跑桶只对 deferred（无槽/能力不符）与
// orphaned（租约过期回收）这类"需要人处理"的行归因，每条待处理行带 action_owner
// （待动作责任人）。全部为新增字段，active/awaiting_review/blocked/total_runs 的
// 既有语义一字不动（旧客户端只读旧字段即可，golden 测试钉住）。

import (
	"context"
	"sort"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// RunBrief 是看板卡片所需的最小 run 投影（含归因与成本）。
type RunBrief struct {
	RunID         string  `json:"run_id"`
	State         string  `json:"state"`
	IssueID       string  `json:"issue_id"`
	IssueNumber   int64   `json:"issue_number"`
	IssueTitle    string  `json:"issue_title"`
	AgentID       string  `json:"agent_id"`
	AgentName     string  `json:"agent_name,omitempty"`
	Attempt       int32   `json:"attempt"`
	HeadSHA       *string `json:"head_sha,omitempty"`
	DeferReason   *string `json:"defer_reason,omitempty"`
	LastErrorCode *string `json:"last_error_code,omitempty"`
	CreatedAt     string  `json:"created_at"`
	StartedAt     *string `json:"started_at,omitempty"`
	InTok         int64   `json:"in_tok"`
	OutTok        int64   `json:"out_tok"`
	CostMicrousd  *int64  `json:"cost_microusd,omitempty"`
	UnknownCost   bool    `json:"unknown_cost"`

	// ---- MISON-26 新增（omitempty，旧字段语义不变）----

	// BlockReason 是待处理行的归因类目（见下方 BlockReason* 常量）；
	// 只有 blocked/deferred/orphaned 三类等待行会给出，正常在跑与待评审为空。
	BlockReason string `json:"block_reason,omitempty"`
	// BlockReasonCode 是该归因引用的行内原始值：blocked 取 last_error_code、
	// deferred 取 defer_reason、orphaned 固定 lease_expired（验收"逐条一致"的落点）。
	BlockReasonCode string `json:"block_reason_code,omitempty"`
	// ActionOwner 是"这类等待该谁动"：content 类（证据/答复/override 后续跑）归
	// issue 的真人关系人，容量类（deferred/orphaned）归 workspace 管理员。
	ActionOwner *ActionOwner `json:"action_owner,omitempty"`
	// VerifiedCostMicrousd / CostCheckStatus 只在 MISON-23 的 final 核验存在时给出：
	// 前者是进桶成本小计的权威值（unknown_cost 时为 null 被省略），后者是核验状态。
	VerifiedCostMicrousd *int64 `json:"verified_cost_microusd,omitempty"`
	CostCheckStatus      string `json:"cost_check_status,omitempty"`
}

// ActionOwner 是待动作责任人。type=user 时带真实成员 id/姓名；
// type=admin 表示需要 workspace owner/admin 治理动作（容量、租约），
// 不点名到人（治理面受众在通知/预算链路已有口径）。
type ActionOwner struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// 阻塞归因类目（SPEC-P1-01 §4-11 三视图的"阻塞"语义展开）。
const (
	// BlockReasonEvidence 证据门未过：blocked 且 last_error_code 为证据类码
	// （missing_evidence / verifier 的 incomplete_evidence、ci_not_green 等）。
	BlockReasonEvidence = "evidence_unverified"
	// BlockReasonInquire inquire 等待人答复：last_error_code 落
	// inquire_awaiting_human（MISON-26 起在阻塞边写库），或旧行无码但
	// issue_context 仍有该 run 的 open question。
	BlockReasonInquire = "inquire_awaiting_human"
	// BlockReasonOverridePending 人已 human_override 认可证据但 run 仍停在
	// blocked——等的是"谁把续跑点了"，不是"谁去核验"。
	BlockReasonOverridePending = "human_override_pending"
	// BlockReasonDeferred 挂起等容量/能力（deferred 行，detail=defer_reason）。
	BlockReasonDeferred = "deferred"
	// BlockReasonLeaseReclaimed 租约过期被回收成 orphaned，等人续或撤。
	BlockReasonLeaseReclaimed = "lease_reclaimed"
	// BlockReasonUnknown blocked 但行内与上下文都推不出原因——单独成项，
	// 归因绝不把推不出的行并进任何已知类目。
	BlockReasonUnknown = "unknown"
)

// run_cost_check.status 的取值（与 0009 的 CHECK 对齐；只在本文件读 final 行）。
const costCheckStatusUnknown = "unknown_cost"

// BucketGroup 是一个视图桶的分组聚合。口径：
//   - total/cost_microusd/unknown_cost_runs 覆盖桶内全部行；
//   - sum(by_agent[].runs) == sum(by_member[].runs) == total（未归因是显式类目，
//     by_member 的 id 为空串、name 为"未归因"）；
//   - 成本小计吃 MISON-23 final 核验值，unknown_cost 行只进 unknown_cost_runs，
//     不折进金额（0009 口径："不得按 0 计入"）。
//   - by_reason 只在有等待语义的桶给出：blocked 桶逐行归因（sum==total）；
//     active 桶只归因 deferred/orphaned 子集（sum<=total，正常在跑行不归因）；
//     review 桶不归因（评审等待由 by_member 表达"谁该看"）。
type BucketGroup struct {
	Total           int64        `json:"total"`
	CostMicrousd    int64        `json:"cost_microusd"`
	UnknownCostRuns int64        `json:"unknown_cost_runs"`
	ByAgent         []GroupStat  `json:"by_agent"`
	ByMember        []GroupStat  `json:"by_member"`
	ByReason        []ReasonStat `json:"by_reason,omitempty"`
}

// GroupStat 是 by_agent / by_member 的一行分组。
type GroupStat struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Runs            int64  `json:"runs"`
	CostMicrousd    int64  `json:"cost_microusd"`
	UnknownCostRuns int64  `json:"unknown_cost_runs"`
}

// ReasonStat 是一个归因类目的汇总；Codes 是类目下原始 reason_code 的明细计数
// （验收"归因与 run.last_error_code/defer_reason 逐条一致"的可核对面）。
type ReasonStat struct {
	Reason          string        `json:"reason"`
	Runs            int64         `json:"runs"`
	CostMicrousd    int64         `json:"cost_microusd"`
	UnknownCostRuns int64         `json:"unknown_cost_runs"`
	Codes           []CodeStat    `json:"codes,omitempty"`
	Owners          []ActionOwner `json:"owners,omitempty"`
}

// CodeStat 是归因类目内的原始码计数。
type CodeStat struct {
	Code string `json:"code"`
	Runs int64  `json:"runs"`
}

// DashboardBuckets 是三视图的分组扩展段（MISON-26 新增顶层字段）。
type DashboardBuckets struct {
	Active  BucketGroup `json:"active"`
	Review  BucketGroup `json:"awaiting_review"`
	Blocked BucketGroup `json:"blocked"`
}

// DashboardView 是三视图看板的响应体。
type DashboardView struct {
	GeneratedAt string     `json:"generated_at"`
	Active      []RunBrief `json:"active"`
	Review      []RunBrief `json:"awaiting_review"`
	Blocked     []RunBrief `json:"blocked"`
	TotalRuns   int        `json:"total_runs"`
	// Buckets 是分组与归因扩展；既有字段与桶内行集完全一致（同一批 RunBrief）。
	Buckets DashboardBuckets `json:"buckets"`
}

// Dashboard 读当前空间的看板最小集：queued/deferred/claimed/preparing/working/...
// 归"在跑"，review 归"待评审"，blocked（含 inquire 等待与证据缺口）归"阻塞"。
func (s *Service) Dashboard(ctx context.Context, sub authz.Subject) (DashboardView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return DashboardView{}, err
	}
	if err := s.authorize(ctx, sub, "read", "run", ""); err != nil {
		return DashboardView{}, err
	}
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	rows, err := s.q().ListDashboardRuns(ctx, sqlc.ListDashboardRunsParams{
		WorkspaceID: wsID, ViewerType: viewerType, ViewerID: viewerID, AdminBypass: adminBypass,
	})
	if err != nil {
		return DashboardView{}, newError(httpStatusInternal, "list_dashboard_runs", err.Error())
	}
	view := DashboardView{
		GeneratedAt: s.now().UTC().Format(time.RFC3339),
		Active:      []RunBrief{}, Review: []RunBrief{}, Blocked: []RunBrief{},
	}
	// 分组累加器与桶数组在同一次遍历里喂同一批行，sum(by_*)==total 由构造保证。
	// blocked 桶逐行归因；active 桶的 brief.BlockReason 只在 deferred/orphaned 行
	// 非空，by_reason 天然只覆盖这些"需要人处理"的行；review 桶不归因。
	accActive, accReview, accBlocked := newBucketAcc(true), newBucketAcc(false), newBucketAcc(true)
	for idx := range rows {
		r := rows[idx]
		brief := RunBrief{
			RunID: r.RunID, State: r.State, IssueID: r.IssueID,
			IssueNumber: r.IssueNumber, IssueTitle: r.IssueTitle,
			AgentID: r.AgentID, Attempt: r.Attempt,
			HeadSHA: r.HeadSha, DeferReason: r.DeferReason, LastErrorCode: r.LastErrorCode,
			CreatedAt: r.CreatedAt.UTC().Format(time.RFC3339),
			InTok:     r.InTok, OutTok: r.OutTok,
			CostMicrousd: r.CostMicrousd, UnknownCost: r.UnknownCost,
		}
		if r.AgentName != nil {
			brief.AgentName = *r.AgentName
		}
		if r.StartedAt != nil {
			v := r.StartedAt.UTC().Format(time.RFC3339)
			brief.StartedAt = &v
		}
		// MISON-26：权威成本只认 final 核验（0009："运行中的预览核验不改标记"）。
		cost := authoritativeRunCost(&r)
		if cost.status != "" {
			brief.CostCheckStatus = cost.status
			brief.VerifiedCostMicrousd = cost.cost
		}
		// MISON-26：等待行的归因与待动作责任人。
		if reason, detail, isCapacity := classifyAttention(&r); reason != "" {
			brief.BlockReason = reason
			brief.BlockReasonCode = detail
			brief.ActionOwner = actionOwner(&r, isCapacity)
		}

		view.TotalRuns++
		switch r.State {
		case domain.RunReview:
			view.Review = append(view.Review, brief)
			accReview.add(cost, &r, &brief)
		case domain.RunBlocked:
			view.Blocked = append(view.Blocked, brief)
			accBlocked.add(cost, &r, &brief)
		default:
			view.Active = append(view.Active, brief)
			// 在跑桶只对 deferred/orphaned 这类等待行归因（active 的桶语义不动）。
			accActive.add(cost, &r, &brief)
		}
	}
	view.Buckets = DashboardBuckets{
		Active:  accActive.finish(),
		Review:  accReview.finish(),
		Blocked: accBlocked.finish(),
	}
	return view, nil
}

// authoritativeCost 是单行的权威成本视图（桶内金额只认这个口径）。
type authoritativeCost struct {
	cost    *int64 // nil = 不计入金额（unknown_cost 或没有成本记录）
	unknown bool
	status  string // final 核验状态；无 final 核验为空
}

// authoritativeRunCost 按 0009 口径从行数据推导桶用成本：
//   - unknown_cost 的行一律不折金额、只进 unknown_cost_runs（"unknown 单独计数，
//     不折算进金额"；上报值本身也可能带着一个不可信的数，同样不计）；
//   - 仅当 run_cost_check.final=true 时核验结果生效（预览核验不改标记/金额）；
//   - 可核验行按 COALESCE(recost_microusd, 上报值)；无 final 核验时退回上报值与
//     run_usage.unknown_cost 标记。
func authoritativeRunCost(r *sqlc.ListDashboardRunsRow) authoritativeCost {
	out := authoritativeCost{cost: r.CostMicrousd, unknown: r.UnknownCost}
	if out.unknown {
		out.cost = nil
	}
	if r.CostCheckStatus == nil || r.CostCheckFinal == nil || !*r.CostCheckFinal {
		return out
	}
	out.status = *r.CostCheckStatus
	if *r.CostCheckStatus == costCheckStatusUnknown {
		out.cost, out.unknown = nil, true
		return out
	}
	out.unknown = false
	cost := r.CostMicrousd
	if r.RecostMicrousd != nil {
		cost = r.RecostMicrousd
	}
	out.cost = cost
	return out
}

// classifyAttention 判定一行是否"需要人处理"并归因。返回 (类目, 原始码, 容量类)；
// 类目为空表示正常在跑/待评审，不归因。口径与 RunBrief 新字段一致：
//   - blocked：human_override 已认可但未续跑 → human_override_pending；
//     有码则按码定性（inquire 码 → inquire，其余 → evidence_unverified，原始码进明细）；
//     无码则看 issue_context 是否仍挂该 run 的 open question（→ inquire），
//     都没有 → unknown（绝不静默并进已知类目）。
//   - deferred → deferred（明细 = defer_reason：无槽/能力不符/重复挂起）；
//   - orphaned → lease_reclaimed（租约过期回收，SPEC-P1-03 §3）。
func classifyAttention(r *sqlc.ListDashboardRunsRow) (reason, detail string, capacity bool) {
	switch r.State {
	case domain.RunBlocked:
		if r.EvidenceVerifiedBy != nil && *r.EvidenceVerifiedBy == domain.VerifiedByHuman {
			return BlockReasonOverridePending, nzStr(r.LastErrorCode), false
		}
		code := nzStr(r.LastErrorCode)
		switch {
		case code == BlockReasonInquire:
			return BlockReasonInquire, code, false
		case code == "":
			if r.AwaitAnswer {
				return BlockReasonInquire, "", false
			}
			return BlockReasonUnknown, "", false
		default:
			return BlockReasonEvidence, code, false
		}
	case domain.RunDeferred:
		return BlockReasonDeferred, nzStr(r.DeferReason), true
	case domain.RunOrphaned:
		return BlockReasonLeaseReclaimed, "lease_expired", true
	}
	return "", "", false
}

// issueMember 解析 issue 的"真人关系人"：真人指派人优先（评审视图里就是评审人），
// 退回真创建人；两边都指不到真实用户则为空（未归因）。与 /usage?group=owner 的
// 成本归因口径有意不同：那边"谁花的钱"看发起人优先，这边"谁该动"看处理人优先。
func issueMember(r *sqlc.ListDashboardRunsRow) (id, name string) {
	if r.AssigneeType != nil && *r.AssigneeType == string(domain.ActorUser) && r.AssigneeName != nil {
		return nzStr(r.AssigneeID), *r.AssigneeName
	}
	if r.OriginatorName != nil {
		return nzStr(r.OriginatorUserID), *r.OriginatorName
	}
	return "", ""
}

// actionOwner 给出该行的待动作责任人：容量类归 workspace 管理员；
// 内容类（证据/答复/override 续跑）归 issue 真人，指不到人时同样落管理员（不空报）。
func actionOwner(r *sqlc.ListDashboardRunsRow, capacity bool) *ActionOwner {
	if !capacity {
		if id, name := issueMember(r); id != "" {
			return &ActionOwner{Type: string(domain.ActorUser), ID: id, Name: name}
		}
	}
	return &ActionOwner{Type: "admin", Name: "workspace 管理员"}
}

// bucketAcc 是桶级分组的累加器。Dashboard 先给行算好归因与权威成本（brief 已带
// BlockReason / ActionOwner），累加器只按行入桶同步记账，因此 sum(by_*) 与桶数组
// 天然一致，不需要第二次判定。collectReason=false 的桶不收集 by_reason。
type bucketAcc struct {
	total         int64
	cost          int64
	unknownRuns   int64
	agents        map[string]*GroupStat
	members       map[string]*GroupStat
	reasons       map[string]*ReasonStat
	reasonCodes   map[string]map[string]int64
	reasonOwners  map[string]map[ActionOwner]bool
	collectReason bool
}

func newBucketAcc(collectReason bool) bucketAcc {
	return bucketAcc{
		agents: map[string]*GroupStat{}, members: map[string]*GroupStat{},
		reasons: map[string]*ReasonStat{}, reasonCodes: map[string]map[string]int64{},
		reasonOwners: map[string]map[ActionOwner]bool{}, collectReason: collectReason,
	}
}

// add 记账一行。c 与 brief 的新字段由 Dashboard 用同一份行数据算出，
// 这里只消费，避免归因口径在两处各写一遍。
func (a *bucketAcc) add(c authoritativeCost, r *sqlc.ListDashboardRunsRow, brief *RunBrief) {
	a.total++
	if c.cost != nil {
		a.cost += *c.cost
	}
	if c.unknown {
		a.unknownRuns++
	}

	a.addStat(a.agents, r.AgentID, displayName(nzStr(r.AgentName), r.AgentID), c)
	memberID, memberName := issueMember(r)
	a.addStat(a.members, memberID, orUnattributed(memberName, memberID), c)

	// 只有被归因的行进 by_reason：blocked 桶逐行，active 桶只剩 deferred/orphaned
	// （classifyAttention 对正常在跑行返回空类目）。
	if !a.collectReason || brief.BlockReason == "" {
		return
	}
	rs := a.reasons[brief.BlockReason]
	if rs == nil {
		rs = &ReasonStat{Reason: brief.BlockReason}
		a.reasons[brief.BlockReason] = rs
		a.reasonCodes[brief.BlockReason] = map[string]int64{}
		a.reasonOwners[brief.BlockReason] = map[ActionOwner]bool{}
	}
	rs.Runs++
	if c.cost != nil {
		rs.CostMicrousd += *c.cost
	}
	if c.unknown {
		rs.UnknownCostRuns++
	}
	if brief.BlockReasonCode != "" {
		a.reasonCodes[brief.BlockReason][brief.BlockReasonCode]++
	}
	if brief.ActionOwner != nil {
		a.reasonOwners[brief.BlockReason][*brief.ActionOwner] = true
	}
}

func (a *bucketAcc) addStat(m map[string]*GroupStat, id, name string, c authoritativeCost) {
	st := m[id]
	if st == nil {
		st = &GroupStat{ID: id, Name: name}
		m[id] = st
	}
	st.Runs++
	if c.cost != nil {
		st.CostMicrousd += *c.cost
	}
	if c.unknown {
		st.UnknownCostRuns++
	}
}

func (a *bucketAcc) finish() BucketGroup {
	out := BucketGroup{
		Total: a.total, CostMicrousd: a.cost, UnknownCostRuns: a.unknownRuns,
		ByAgent: sortedStats(a.agents), ByMember: sortedStats(a.members),
	}
	if a.collectReason && len(a.reasons) > 0 {
		for _, rs := range a.reasons {
			for code, n := range a.reasonCodes[rs.Reason] {
				rs.Codes = append(rs.Codes, CodeStat{Code: code, Runs: n})
			}
			sort.Slice(rs.Codes, func(i, j int) bool {
				if rs.Codes[i].Runs != rs.Codes[j].Runs {
					return rs.Codes[i].Runs > rs.Codes[j].Runs
				}
				return rs.Codes[i].Code < rs.Codes[j].Code
			})
			for owner := range a.reasonOwners[rs.Reason] {
				rs.Owners = append(rs.Owners, owner)
			}
			sort.Slice(rs.Owners, func(i, j int) bool {
				if rs.Owners[i].Type != rs.Owners[j].Type {
					return rs.Owners[i].Type < rs.Owners[j].Type
				}
				return rs.Owners[i].ID < rs.Owners[j].ID
			})
			out.ByReason = append(out.ByReason, *rs)
		}
		sort.Slice(out.ByReason, func(i, j int) bool {
			if out.ByReason[i].Runs != out.ByReason[j].Runs {
				return out.ByReason[i].Runs > out.ByReason[j].Runs
			}
			return out.ByReason[i].Reason < out.ByReason[j].Reason
		})
	}
	return out
}

func sortedStats(m map[string]*GroupStat) []GroupStat {
	out := make([]GroupStat, 0, len(m))
	for _, st := range m {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Runs != out[j].Runs {
			return out[i].Runs > out[j].Runs
		}
		return out[i].ID < out[j].ID
	})
	if out == nil {
		return []GroupStat{}
	}
	return out
}

func displayName(name, fallback string) string {
	if name != "" {
		return name
	}
	return fallback
}

func orUnattributed(name, id string) string {
	if id == "" {
		return "未归因"
	}
	return displayName(name, id)
}

// UsageRow 是一行成本归因聚合。
type UsageRow struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	InTok          int64  `json:"in_tok"`
	OutTok         int64  `json:"out_tok"`
	CostMicrousd   int64  `json:"cost_microusd"`
	HasUnknownCost bool   `json:"has_unknown_cost"`
}

// Usage 按 issue|agent|project|owner 聚合 token 与成本（SPEC-P1-03 §1）。
// owner = 按人归因（MISON-18 / SPEC-P1-01 §6）：issue 创建人优先，退到真人指派人，
// 再无归未归因桶。window 支持 7d/30d/90d（空 = 全量）；未知 group/window 直接报参数错，不静默换默认。
func (s *Service) Usage(ctx context.Context, sub authz.Subject, group, window string) ([]UsageRow, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "run", ""); err != nil {
		return nil, err
	}
	switch group {
	case "issue", "agent", "project", "owner":
	default:
		return nil, errInvalid("invalid_group", "group 只能是 issue|agent|project|owner")
	}
	var since *time.Time
	if window != "" {
		w, ok := windowFromSpec(window)
		if !ok {
			return nil, errInvalid("invalid_window", "window 只能是 7d|30d|90d")
		}
		t := s.now().Add(-w)
		since = &t
	}
	const limit = int32(100)
	viewerType, viewerID, adminBypass := viewerArgs(sub)
	var rows []UsageRow
	var aerr error
	switch group {
	case "issue":
		res, e := s.q().UsageByIssue(ctx, sqlc.UsageByIssueParams{
			WorkspaceID: wsID, Since: since, ViewerType: viewerType, ViewerID: viewerID,
			AdminBypass: adminBypass, Limit: limit,
		})
		for _, r := range res {
			rows = append(rows, UsageRow{ID: r.ID, Name: r.Title, InTok: r.InTok, OutTok: r.OutTok,
				CostMicrousd: r.CostMicrousd, HasUnknownCost: r.HasUnknownCost})
		}
		aerr = e
	case "agent":
		res, e := s.q().UsageByAgent(ctx, sqlc.UsageByAgentParams{
			WorkspaceID: wsID, Since: since, ViewerType: viewerType, ViewerID: viewerID,
			AdminBypass: adminBypass, Limit: limit,
		})
		for _, r := range res {
			rows = append(rows, UsageRow{ID: r.ID, Name: r.Name, InTok: r.InTok, OutTok: r.OutTok,
				CostMicrousd: r.CostMicrousd, HasUnknownCost: r.HasUnknownCost})
		}
		aerr = e
	case "project":
		res, e := s.q().UsageByProject(ctx, sqlc.UsageByProjectParams{
			WorkspaceID: wsID, Since: since, ViewerType: viewerType, ViewerID: viewerID,
			AdminBypass: adminBypass, Limit: limit,
		})
		for _, r := range res {
			rows = append(rows, UsageRow{ID: r.ID, Name: r.Name, InTok: r.InTok, OutTok: r.OutTok,
				CostMicrousd: r.CostMicrousd, HasUnknownCost: r.HasUnknownCost})
		}
		aerr = e
	case "owner":
		res, e := s.q().UsageByOwner(ctx, sqlc.UsageByOwnerParams{
			WorkspaceID: wsID, Since: since, ViewerType: viewerType, ViewerID: viewerID,
			AdminBypass: adminBypass, Limit: limit,
		})
		for _, r := range res {
			// owner_id 空串 = 未归因桶：ID 保留空串（口径诚实），Name 给展示兜底。
			name := r.OwnerName
			if r.OwnerID == "" {
				name = "未归因"
			}
			rows = append(rows, UsageRow{ID: r.OwnerID, Name: name, InTok: r.InTok, OutTok: r.OutTok,
				CostMicrousd: r.CostMicrousd, HasUnknownCost: r.HasUnknownCost})
		}
		aerr = e
	}
	if aerr != nil {
		return nil, newError(httpStatusInternal, "usage_aggregate", aerr.Error())
	}
	if rows == nil {
		rows = []UsageRow{}
	}
	return rows, nil
}

func windowFromSpec(w string) (time.Duration, bool) {
	switch w {
	case "7d":
		return 7 * 24 * time.Hour, true
	case "30d":
		return 30 * 24 * time.Hour, true
	case "90d":
		return 90 * 24 * time.Hour, true
	}
	return 0, false
}
