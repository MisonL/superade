package domain

import "strings"

// 本文件是 ADR-019「验收与合并门分级」的产品化落点（MISON-39）：
// 关键路径判定从"文档 + agent 指令"变成代码里可枚举、可 diff、可单测的目录，
// 以及 Verifier 第二路评审的结论词表。分级口径：
//   - standard（常规路径）：证据门齐备即可由实现 agent 自合并；
//   - critical（关键路径）：合并前必须有异构 harness 的 Verifier「可合并」结论
//     （绑定评审时的 head_sha）；超 60 分钟无结论允许降级合并，但必须留痕 + 返工单
//     （判定与留痕编排在 service/acceptance.go，这里只放纯规则）。
// 命中判定按「路径小写后包含目录模式」实现：模式刻意保守、宁误严不漏放——
// 误判 critical 的代价是多一道评审（或一次降级留痕），漏判的代价是高风险面裸奔。
// 唯一的成树豁免是前端代码目录（web/、desktop/），见 frontendExcludedPrefixes；
// 豁免只让路给关键词类别，关键依赖清单（go.mod/go.sum）不因它在前端树下而免检。

// 验收门分级。unknown = 服务端拿不到 PR 变更清单（VCS 不可达/不支持 diff），
// 合并门对 unknown 按 critical 口径处理（fail closed），不静默放行。
const (
	GateClassStandard = "standard"
	GateClassCritical = "critical"
	GateClassUnknown  = "unknown"
)

// 关键路径类别（ADR-019 决策 2 的枚举化：认证/授权/多租户、数据库迁移、
// run 状态机与验收 gate、外部入站验签、发版；CategoryCriticalDependency 是
// MISON-52 的口径增补，理由写在目录对应条目的注释里）。
const (
	CategoryAuthzTenancy       = "authz_tenancy"
	CategoryMigrationDDL       = "migration_ddl"
	CategoryStateMachineGate   = "statemachine_gate"
	CategoryInboundVerify      = "inbound_verify"
	CategoryRelease            = "release"
	CategoryCriticalDependency = "critical_dependency"
)

// GateRule 是一条关键路径规则：类别 + 路径模式（小写包含匹配）。
type GateRule struct {
	Category string
	Patterns []string
}

// frontendExcludedPrefixes 是分级判定的前端代码树豁免名单（MISON-50 P3-2）。
// 分级门保护的是服务端信任根——authz/tenancy、迁移 DDL、状态机与验收 gate、
// 入站验签、发版载体；前端目录里的同名路径是巧合命名而不是信任根落点。实测误伤：
// web/app/dashboard/gateway/page.tsx 命中 `/gate`、web/lib/useCallback.ts 命中
// `callback`、web/components/changelog.tsx 命中 `changelog`、web/pages/auth/login.tsx
// 命中 `/auth/`，纯前端 PR 被整批抬成 critical、白占 Verifier 额度——门一旦沦为
// 没人看的噪音，真正的关键路径也守不住。排除按仓库根前缀匹配（小写路径），
// 不是包含匹配：internal/ 等服务端树内的同名路径照旧「宁误严」命中。
// 豁免按类别有界（MISON-50 与 MISON-52 的接缝）：只让路给关键词类别。
// CategoryCriticalDependency 按文件名匹配、表达的是供应链事实——desktop/ 是
// Go 原生客户端树，将来落一个 desktop/go.mod，它的依赖跳变与根 go.mod 同样是
// 无人复核的认证面/持久化面变更，不能被树前缀吞掉。今天 web/、desktop/ 树下
// 没有 go.mod/go.sum，本条是把口径钉死而非修现状。
var frontendExcludedPrefixes = []string{"web/", "desktop/"}

func isExcludedFrontendPath(lower string) bool {
	for _, pre := range frontendExcludedPrefixes {
		if strings.HasPrefix(lower, pre) {
			return true
		}
	}
	return false
}

// CriticalPathCatalog 是关键路径判定的唯一权威清单。新增/调整判定口径
// 必须改这张表并补 acceptance_test 用例，不许散落在注释或 prompt 里。
// 模式按「目录 + 具体承载文件」两层登记（ADR-019 返修 P1：只按目录前缀会漏掉
// 藏在 service/handler 里的合并门、状态迁移与请求鉴权实现文件）。
//
// 第二条规则由 Verifier 二轮 P2-B 逼出来：信任根的实现面不止 authz 包。
// `gate.trust_config` 的授权判定散在 service/handler 的点名文件里，只改这些文件
// 的 PR（例如新挂一条 agent 可写 `agent.harness` 或 `project.verifier_agent_id`
// 的路由）若被判 standard，决策 2 的「异构第二路」就变成了实现方自己签发的东西。
// 这张表必须与 authz.VerbGateTrust / VerbGateVerdict 的实际调用点保持同步，
// acceptance_test.go 的 TestCatalogCoversTrustRoots 会 grep 源码逐条核对，
// 新增信任根站点而没进这张表时那条测试直接变红。
var CriticalPathCatalog = []GateRule{
	{Category: CategoryAuthzTenancy, Patterns: []string{
		"/authz/", "/tenancy/", "/rbac", "/identity/", "/keystore/", "/crypto/", "/auth/",
		"/middleware.go",
		"/service/config.go", "/service/workspace.go", "/service/issue_context.go",
		"/handler/preview.go", "/handler/resources.go", "/handler/routes.go", "/handler/daemonws.go",
		// MISON-46：评审者输入面的实现点。绑定写面（skills.go + register_skills.go 的
		// skill.bind_manage 挂载）、steer 主体判定与注入归属（comment.go / preview.go /
		// domain/trigger.go / daemonio_steer.go）与 gate.trust_config 同属信任根：只改这些
		// 文件的 PR 若被判 standard，「第二路读什么」就又回到实现方手里。preview.go 也点名：
		// trigger-preview 与写路径必须同口径，单方面改预览同样能造出"看着能注入、实际被拦"
		// 或反过来的绕过账面。
		"/service/skills.go", "/handler/register_skills.go", "/service/preview.go",
		"/service/comment.go", "/domain/trigger.go", "/service/daemonio_steer.go",
		// MISON-48：治理写面 agent 可达收口的落点。project.visibility_manage /
		// gate.trust_config 升级判定在 service/issue.go、service/workspace.go（已在列），
		// workspace.config_manage 与 run.dispatch 的路由挂载在 handler/domain.go，
		// 判定在 service/workspace.go / service/run.go（已在列）。这些文件若被判
		// standard，"把门动词改回缺省"就不需要过一次第二路评审。
		"/service/issue.go", "/handler/domain.go", "/handler/issue.go",
	}},
	{Category: CategoryMigrationDDL, Patterns: []string{
		"migrations/", "/migration/", ".sql",
	}},
	{Category: CategoryStateMachineGate, Patterns: []string{
		"statemachine", "state_machine", "state-machine", "/gate", "gate_", "_gate",
		"acceptance", "reviewdecision", "review_decision", "verdict",
		"/pr.go", "/run.go", "/override.go", "/daemonio.go", "/daemonio_run.go",
	}},
	{Category: CategoryInboundVerify, Patterns: []string{
		"webhook", "inbound", "callback", "hmac", "sign_algo", "signing",
	}},
	{Category: CategoryRelease, Patterns: []string{
		"release", "versioning", "changelog", ".github/workflows",
	}},
	// MISON-52（Verifier 分级口径盲区）：go.mod/go.sum 是依赖版本跳变的载体，
	// 旧表没有任何模式覆盖它们——纯清单 PR 恒判 standard。pgx 5.7.6→5.13.0
	// （上游带着 4 条未修公告、其中 GHSA-w722-7wvf-5whx 为 high）就是这样以
	// standard 合入的（MISON-42 #6），逼出返工单 MISON-53。Verifier 给的口径是
	// 「清单中升级了关键路径类别的直接依赖（jwt、pgx、websocket 等）→ critical」，
	// 但分级输入只有 PR 变更文件清单（路径子串匹配），看不见 diff 内容里改了哪个
	// 依赖——收窄要先给分级引入 diff 内容解析这条新信任通道（MISON-45 同源议题），
	// 不在本条范围。按本文件「宁误严不漏放」原则把清单变更整类判 critical：
	// 误伤的代价是普通依赖 bump 多一道评审（或一次降级留痕），漏放的代价是
	// 认证面/持久化面无核验合入。web/package-lock.json 同类盲区暂未纳入，
	// 见 MISON-52 交付说明。
	{Category: CategoryCriticalDependency, Patterns: []string{
		"go.mod", "go.sum",
	}},
}

// GateCategories 按目录对一组 PR 变更文件路径做判定，返回命中的类别（升序去重）。
// 返回空切片 = 未命中任何关键路径（standard）。paths 为空不代表 standard——
// 空清单意味着「托管侧没告诉我们改了哪些文件」，不是「没改关键文件」。调用方
// （service.classifyPRGateAtRegister）必须在清单为空或被截断时直接落 unknown 分级，
// 不经这里；这条口径由 Verifier 二轮 P2-A 定下，负向用例见 mison39_gate_pg_test.go。
func GateCategories(paths []string) []string {
	var hits []string
	seen := map[string]bool{}
	for _, rule := range CriticalPathCatalog {
		for _, p := range paths {
			lower := strings.ToLower(p)
			if rule.Category != CategoryCriticalDependency && isExcludedFrontendPath(lower) {
				continue // 前端代码树不参与关键词分级，见 frontendExcludedPrefixes
			}
			matched := false
			for _, pat := range rule.Patterns {
				if strings.Contains(lower, pat) {
					matched = true
					break
				}
			}
			if matched {
				if !seen[rule.Category] {
					seen[rule.Category] = true
					hits = append(hits, rule.Category)
				}
				break
			}
		}
	}
	return hits
}

// ClassGateFromPaths 是分类入口：有命中即 critical，否则 standard。
func ClassGateFromPaths(paths []string) (class string, categories []string) {
	categories = GateCategories(paths)
	if len(categories) > 0 {
		return GateClassCritical, categories
	}
	return GateClassStandard, categories
}

// ContainsCategory 报告 categories 里是否有 c（请求快照落库后的回读判定用）。
func ContainsCategory(categories []string, c string) bool {
	for _, x := range categories {
		if x == c {
			return true
		}
	}
	return false
}

// Verifier 第二路评审的结论词表（ADR-019：可合并 / 修后可合并 / 不可合并）。
const (
	GateVerdictMergeable       = "mergeable"
	GateVerdictMergeAfterFixes = "merge_after_fixes"
	GateVerdictNotMergeable    = "not_mergeable"
)

// ValidGateVerdict 报告 s 是否是合法结论值。
func ValidGateVerdict(s string) bool {
	switch s {
	case GateVerdictMergeable, GateVerdictMergeAfterFixes, GateVerdictNotMergeable:
		return true
	}
	return false
}

// 评审发现级别（沿用评审口径 P0~P3；none = 无发现）。
const (
	GateFindingNone = "none"
	GateFindingP0   = "P0"
	GateFindingP1   = "P1"
	GateFindingP2   = "P2"
	GateFindingP3   = "P3"
)

// ValidGateFinding 报告 f 是否是合法级别值。
func ValidGateFinding(f string) bool {
	switch f {
	case GateFindingNone, GateFindingP0, GateFindingP1, GateFindingP2, GateFindingP3:
		return true
	}
	return false
}

// BlocksMerge 报告发现级别是否阻断合并。ADR-019 决策 5：P0/P1 清零仍是合并前置，
// 不因自合并而放宽；P2/P3 属于可带结论合入的一般发现。
func BlocksMerge(f string) bool {
	return f == GateFindingP0 || f == GateFindingP1
}
