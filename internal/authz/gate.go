package authz

import (
	"context"
	"fmt"
)

// 动作词汇表（SPEC-P1-03 §1/§6 端点级鉴权的收敛点）。新增动作必须在此登记，
// 否则 Gate 默认拒绝（fail closed）。
const (
	VerbRead            = "read"
	VerbWrite           = "write"
	VerbCreate          = "create"
	VerbUpdate          = "update"
	VerbDelete          = "delete"
	VerbInvite          = "invite"
	VerbRoleManage      = "role.manage"
	VerbMemberRemove    = "member.remove"
	VerbWorkspaceCreate = "workspace.create"
	VerbDone            = "done"
	VerbMerge           = "merge"
	VerbReview          = "review"
	VerbOverride        = "override"
	VerbAgentToken      = "agent.token_issue"
	VerbInvoke          = "invoke"
	VerbProjectMember   = "project.member_manage"
	VerbProjectRepo     = "project.repo_manage"
	// MISON-22：issue_context 结构化状态。读随 issue 可读性；写仅人类（服务端流程另走内部口）。
	VerbContextWrite = "issue_context.write"
	// MISON-17：站内收件箱。个人视图，只有人类本人可读写——agent 不是人类通知的收件人，
	// 也不得枚举他人收件箱（actorsFor 收口在 Gate，不在 handler 里另判）。
	VerbInboxRead  = "inbox.read"
	VerbInboxWrite = "inbox.write"
	// MISON-18：预算配置写侧（PUT/DELETE /budget）。仅 workspace owner/admin 的真人
	// （SPEC-P1-03 §1「仅 admin/owner 可改，写审计」）；读侧走通用 read，由查询收窄私有项目。
	VerbBudgetManage = "budget.manage"
	// MISON-23（M5-H）：模型供应商/价目写面与成本核验触发。配置价目=钱的口径，
	// 仅 workspace owner/admin 的用户身份可写；agent token 一律 403（SPEC-P1-01 §4 Must#4）。
	// 读面沿用 VerbRead（成员可读，便于 Web 展示）。
	VerbModelConfig = "model_config.manage"
	// MISON-32（M3-C）：外部身份待认领队列。队列是"人来认领"的治理面，三个动作
	// 都只放 user actor（agent 不是认领人，也不得枚举待认领身份）：
	//   claim.read    任何成员角色可读（服务层再按"与自己相关"收窄非管理员视角）；
	//   claim.bind    owner/admin/member——readonly 无写身份数据之权；"本人认领"
	//                 与"仅管理员可代他人认领"的分支在服务层收紧；
	//   claim.dismiss 仅 owner/admin：忽略会让该外部身份持续挂起，属管理动作。
	VerbClaimRead    = "claim.read"
	VerbClaimBind    = "claim.bind"
	VerbClaimDismiss = "claim.dismiss"
	// MISON-35（M3-E）：第三方集成配置面（飞书应用凭据 / 群绑定 / 连通性自检）。
	// 配置外部凭据等于把入站身份判定交给外部应用，属治理面：读写均仅 workspace
	// owner/admin 的真人（issue 口径「authz：workspace admin」）；agent token 一律 403。
	VerbIntegrationManage = "integration.manage"
	// MISON-39（ADR-019）：验收门分级。
	//   gate.request 实现方在 PR 上发起关键路径第二路评审请求（user/agent 均可发起，
	//                "谁是实现方/是否关键路径"的收紧在服务层）；
	//   gate.verdict 第二路评审结论——只有 agent actor 走这个口（被指派的 Verifier，
	//                且不得是自己开的请求，服务层逐条校验）。人类的终审仍走 review/done，
	//                不从这里旁路。
	VerbGateRequest = "gate.request"
	VerbGateVerdict = "gate.verdict"
	// MISON-39 返修（独立评审发现）：验收门的信任根配置——project.verifier_agent_id
	// 与 agent.harness。这两个字段决定「谁是第二路评审者」与「它和实现方是否真的异构」，
	// 若实现 agent 可写，它就能把项目 Verifier 指到自己可控的 agent、或把自己的 harness
	// 改成与 Verifier 不同来伪造异构判定，等于自行签发第二路结论——门形同虚设。
	// 因此与集成凭据（MISON-35）同口径：仅 workspace owner/admin 的真人可改，
	// agent token 一律 403。读侧不受影响（成员可读，Web 要展示）。
	VerbGateTrust = "gate.trust_config"
	// MISON-48：治理写面的 agent 可达残留收口（三条新动词 + 两处复用先例）。
	//   project.visibility_manage  项目可见性切换决定其下 issue/run/PR 上下文对谁可读
	//                （private→workspace 泄露评审证据，反向让评审者看不见证据），属治理面：
	//                与 gate.trust_config 同口径收紧到 owner/admin 的真人；项目改名仍走
	//                普通 update（mison39 的正路用例钉着这条边界）。
	//   workspace.config_manage    workspace 名称与 settings 的写侧。display_name 改写是
	//                伪装成人的界面手段，settings 将来承载策略；写侧 user-only（角色矩阵
	//                维持 update 现口径，不收 member——本条收的是 actor，不是 role）。
	//   run.dispatch               POST /runs 的人工派 run 面（Web 派单）。入队到别的
	//                agent 名下不经任何评论/指派就等于"实现方替他人起 run"，协作起 run
	//                本应走评论触发（wake/pass_on 路径，留 trigger comment 归属）。
	//                收口：user-only；agent 起自己后续 run 的合法路径是 steer 降级与
	//                pass_on 的目标 run，都在服务端事务内入队，不经这个口。
	VerbProjectVisibility = "project.visibility_manage"
	VerbWorkspaceConfig   = "workspace.config_manage"
	VerbRunDispatch       = "run.dispatch"
	// MISON-46：技能绑定写面。绑定决定「这个 agent 的每一个后续 run 读到什么正文」
	// （internal/service/daemonio_run.go 按 agent_skill_binding 现读拼装），与集成凭据
	// （MISON-35）、验收门信任根（MISON-39 返修）同属"谁来配置评审者的输入"这一类：
	// 若实现 agent 可写，它就能把 Verifier 的口径换成自己写的技能（PUT 还会整组擦掉
	// 原有绑定），第二路结论的判定依据就落到实现方手里。因此仅 workspace owner/admin
	// 的真人可写（含全解绑），agent/system 一律 403。读绑定视图不受影响。
	VerbSkillBind = "skill.bind_manage"
)

// rolesFor 是 verb -> 允许的 membership 角色。
// done/review 额外要求 actor_type=user（见 RequireDone），agent 即使持 token 也不行；
// merge 在 ADR-019 下对 agent 放开矩阵口，但"实现方本人 + 证据可信源 + 验收门"三条
// 由 service/mergePRTx 硬校验，缺一条即拒。
var rolesFor = map[string]map[string]bool{
	VerbRead:            {"owner": true, "admin": true, "member": true, "readonly": true},
	VerbWrite:           {"owner": true, "admin": true, "member": true},
	VerbCreate:          {"owner": true, "admin": true, "member": true},
	VerbUpdate:          {"owner": true, "admin": true, "member": true},
	VerbDelete:          {"owner": true, "admin": true},
	VerbInvite:          {"owner": true, "admin": true},
	VerbRoleManage:      {"owner": true, "admin": true},
	VerbMemberRemove:    {"owner": true, "admin": true},
	VerbWorkspaceCreate: {}, // 不看 membership；见 Decide 特殊分支
	VerbDone:            {"owner": true, "admin": true, "member": true},
	VerbMerge:           {"owner": true, "admin": true, "member": true},
	VerbReview:          {"owner": true, "admin": true, "member": true},
	VerbOverride:        {"owner": true, "admin": true},
	VerbAgentToken:      {"owner": true, "admin": true},
	VerbInvoke:          {"owner": true, "admin": true, "member": true},
	// MISON-14：私有项目成员/仓库管理仅 workspace owner/admin（SPEC-P1-01 §4-1）。
	VerbProjectMember: {"owner": true, "admin": true},
	VerbProjectRepo:   {"owner": true, "admin": true},
	// 上下文是"决策与返工要求"的权威记录：readonly 角色不能改（SPEC-P1-02 §5）。
	VerbContextWrite: {"owner": true, "admin": true, "member": true},
	// 收件箱跟着人走：任何 membership 角色都能读自己的行（readonly 也要知道找它评审）。
	VerbInboxRead:  {"owner": true, "admin": true, "member": true, "readonly": true},
	VerbInboxWrite: {"owner": true, "admin": true, "member": true, "readonly": true},
	// MISON-18：预算是治理配置，member/readonly 不可改（只有 owner/admin）。
	VerbBudgetManage: {"owner": true, "admin": true},
	// 价目与供应商是成本核验的口径源：写收紧到 owner/admin（MISON-23）。
	VerbModelConfig: {"owner": true, "admin": true},
	// MISON-32：认领队列的角色矩阵（说明见动词注册处注释）。
	VerbClaimRead:    {"owner": true, "admin": true, "member": true, "readonly": true},
	VerbClaimBind:    {"owner": true, "admin": true, "member": true},
	VerbClaimDismiss: {"owner": true, "admin": true},
	// MISON-35：集成配置是管理员面（见动词注册处说明）。
	VerbIntegrationManage: {"owner": true, "admin": true},
	// MISON-39：请求/结论是协作流，member 级即可（agent 基线按 member 计）。
	VerbGateRequest: {"owner": true, "admin": true, "member": true},
	VerbGateVerdict: {"owner": true, "admin": true, "member": true},
	// 信任根配置收紧到 owner/admin（说明见动词注册处注释）。
	VerbGateTrust: {"owner": true, "admin": true},
	// MISON-46：技能绑定是治理面（见动词注册处注释），member/readonly 不可写。
	VerbSkillBind: {"owner": true, "admin": true},
	// MISON-48：可见性切换收紧到 owner/admin（见动词注册处注释）。
	VerbProjectVisibility: {"owner": true, "admin": true},
	// actor 收口不改变角色矩阵：workspace 配置与派 run 维持 update/create 的成员级。
	VerbWorkspaceConfig: {"owner": true, "admin": true, "member": true},
	VerbRunDispatch:     {"owner": true, "admin": true, "member": true},
}

// actorsFor 是 verb -> 允许的 actor 类型。缺省 = user/agent/system 均可（角色表继续收紧）。
var actorsFor = map[string]map[string]bool{
	VerbDone:   {"user": true},
	VerbReview: {"user": true},
	// ADR-019：merge 对 user 与 agent 都开矩阵口——常规路径实现 agent 证据齐备自合，
	// 关键路径凭 Verifier 结论或降级留痕；具体条件全在 service 层收紧。
	VerbMerge: {"user": true, "agent": true},
	// 结论词表只有被指派的 Verifier agent 能提交；人类终审仍走 review/done。
	VerbGateVerdict:     {"agent": true},
	VerbOverride:        {"user": true},
	VerbInvite:          {"user": true},
	VerbRoleManage:      {"user": true},
	VerbMemberRemove:    {"user": true},
	VerbWorkspaceCreate: {"user": true},
	VerbDelete:          {"user": true},
	VerbAgentToken:      {"user": true},
	VerbProjectMember:   {"user": true},
	VerbProjectRepo:     {"user": true},
	VerbBudgetManage:    {"user": true},
	// P1a Must#13 的边界：agent token 不得直接写 issue_context（只有 user 与服务端流程）。
	VerbContextWrite: {"user": true},
	VerbInboxRead:    {"user": true},
	VerbInboxWrite:   {"user": true},
	// MISON-23 的边界：agent token 不得改价目/供应商（BYO 配置归人管），成本核验同口。
	VerbModelConfig: {"user": true},
	// MISON-32 的边界：认领队列三个动作都是人类治理面，agent token 一律 403。
	VerbClaimRead:    {"user": true},
	VerbClaimBind:    {"user": true},
	VerbClaimDismiss: {"user": true},
	// MISON-35 的边界：集成凭据由人配置，agent token 不得改写外部应用的入站信任根。
	VerbIntegrationManage: {"user": true},
	// MISON-39：请求口显式登记 actor，不吃缺省值——system 主体不该能开第二路评审请求
	// （服务层的实现方核验是 `ActorType == agent` 分支，system 会整段跳过）。
	VerbGateRequest: {"user": true, "agent": true},
	// MISON-39 返修的边界：验收门信任根（项目 Verifier 指派、agent harness）只由人配置。
	// 缺省矩阵会放行 agent/system，这里必须显式收口，否则实现方可以自己签发异构判定。
	VerbGateTrust: {"user": true},
	// MISON-46 的边界：技能绑定写面同属信任根配置——agent token 不得改任何 agent
	// （包括它自己）将读到什么，否则第二路评审者的判定依据由实现方书写。
	VerbSkillBind: {"user": true},
	// MISON-48 的边界：这三条正是"缺省 {user,agent,system} 直接放行"留下的残留——
	// 必须显式登记，否则 gate.go 的缺省值等于没修。system 同样不放行：可见性、
	// workspace 配置与派 run 都没有服务端内部调用方（入站建单/门返工走
	// createIssueInTx / enqueueRunTx 的事务内直连，不经这些请求口）。
	VerbProjectVisibility: {"user": true},
	VerbWorkspaceConfig:   {"user": true},
	VerbRunDispatch:       {"user": true},
}

// RBAC 是 M1 最小权限矩阵的 Gate 实现（ADR-014 §2：判定收口单一入口）。
// P3 的 SSO/SCIM 只影响 Subject 的来源，不改这里的判定逻辑。
type RBAC struct{}

var _ Gate = RBAC{}

// Decide 按「actor 类型 -> workspace 边界 -> 角色 -> 特例规则」四层判定。
// 未知 verb 一律拒绝。
func (RBAC) Decide(_ context.Context, s Subject, a Action) (Decision, error) {
	if a.Verb == "" {
		return Decision{}, fmt.Errorf("authz: empty verb")
	}
	allowedActors, known := actorsForDefault(a.Verb)
	if !known {
		return deny("unknown verb"), nil
	}
	if !allowedActors[s.ActorType] {
		return deny("actor type " + s.ActorType + " not allowed for " + a.Verb), nil
	}
	if a.Verb == VerbWorkspaceCreate {
		// 建 workspace 不依赖既有成员关系；登录用户即可（个人档多空间场景）。
		return allow("workspace creator"), nil
	}
	// 多租户纵深防御：主体与目标 workspace 不一致直接拒。
	if s.ActorType == "agent" && s.WorkspaceID == "" {
		return deny("agent subject without workspace scope"), nil
	}
	if a.WorkspaceID != "" && s.WorkspaceID != a.WorkspaceID {
		return deny("cross-workspace"), nil
	}
	roles := rolesFor[a.Verb]
	if roles != nil && !roles[s.Role()] {
		return deny("role " + s.Role() + " insufficient for " + a.Verb), nil
	}
	switch a.Verb {
	case VerbOverride:
		if err := RequireOverride(s); err != nil {
			return deny("override requires workspace admin/owner"), nil
		}
	case VerbDone, VerbReview:
		if err := RequireDone(s); err != nil {
			return deny(a.Verb + " requires human actor"), nil
		}
	}
	return allow("rbac matrix"), nil
}

func actorsForDefault(verb string) (map[string]bool, bool) {
	if _, known := rolesFor[verb]; !known {
		return nil, false
	}
	if m, ok := actorsFor[verb]; ok {
		return m, true
	}
	return map[string]bool{"user": true, "agent": true, "system": true}, true
}

func allow(reason string) Decision { return Decision{Allowed: true, Reason: reason} }
func deny(reason string) Decision  { return Decision{Allowed: false, Reason: "denied: " + reason} }

// Role 把 Subject 归一成矩阵里的角色字符串。
// middleware 从 membership 表回填 ExplicitRole；agent/system 无成员关系，
// 按 member 级基线参与矩阵（可达范围另有 agent_reach_policy / invoke ACL 收紧）。
func (s Subject) Role() string {
	switch s.ActorType {
	case "agent", "system":
		return "member"
	case "user":
		switch {
		case s.IsOwner:
			return "owner"
		case s.IsAdmin:
			return "admin"
		case s.ExplicitRole != "":
			return s.ExplicitRole
		}
	}
	return ""
}
