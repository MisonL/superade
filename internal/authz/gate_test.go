package authz

import (
	"context"
	"testing"
)

func userSub(role string) Subject {
	s := Subject{ActorType: "user", ActorID: "u1", WorkspaceID: "ws1", ExplicitRole: role}
	s.IsAdmin = role == "admin" || role == "owner"
	s.IsOwner = role == "owner"
	return s
}

func agentSub() Subject {
	return Subject{ActorType: "agent", ActorID: "a1", WorkspaceID: "ws1"}
}

func act(verb string) Action {
	return Action{Verb: verb, ObjectType: "run", ObjectID: "r1", WorkspaceID: "ws1"}
}

func mustAllow(t *testing.T, g Gate, s Subject, a Action) {
	t.Helper()
	d, err := g.Decide(context.Background(), s, a)
	if err != nil {
		t.Fatalf("Decide(%s): err %v", a.Verb, err)
	}
	if !d.Allowed {
		t.Fatalf("Decide(%s, actor=%s role=%s) denied: %s", a.Verb, s.ActorType, s.Role(), d.Reason)
	}
}

func mustDeny(t *testing.T, g Gate, s Subject, a Action) {
	t.Helper()
	d, err := g.Decide(context.Background(), s, a)
	if err != nil {
		t.Fatalf("Decide(%s): err %v", a.Verb, err)
	}
	if d.Allowed {
		t.Fatalf("Decide(%s, actor=%s role=%s) expected denial", a.Verb, s.ActorType, s.Role())
	}
}

// 验收点（ADR-019 分级后口径）：agent token 调 done/review 仍必须 403（人类终审口不变）；
// merge 对 agent 放开矩阵口——"实现方本人 + 证据可信源 + 关键路径验收门"三条由
// service/mergePRTx 硬校验，矩阵只拦 actor 类型。
func TestAgentDeniedTerminalVerbs(t *testing.T) {
	g := RBAC{}
	for _, v := range []string{VerbDone, VerbReview, VerbOverride, VerbInvite, VerbDelete, VerbAgentToken, VerbRoleManage, VerbProjectMember, VerbProjectRepo, VerbModelConfig, VerbClaimRead, VerbClaimBind, VerbClaimDismiss, VerbIntegrationManage, VerbGateTrust} {
		mustDeny(t, g, agentSub(), act(v))
	}
	mustAllow(t, g, agentSub(), act(VerbWrite))
	mustAllow(t, g, agentSub(), act(VerbRead))
	// MISON-39：merge 对实现 agent 开矩阵口；gate 两个动作 agent 均可（身份收口在服务层）。
	mustAllow(t, g, agentSub(), act(VerbMerge))
	mustAllow(t, g, agentSub(), act(VerbGateRequest))
	// MISON-39 返修：gate.request 显式登记 actor，system 主体不该能开第二路评审请求
	// （服务层实现方核验只看 ActorType == agent，system 会整段跳过）。
	mustDeny(t, g, Subject{ActorType: "system", ActorID: "sys", WorkspaceID: "ws1"}, act(VerbGateRequest))
	mustAllow(t, g, agentSub(), act(VerbGateVerdict))
	// gate.verdict 是 Verifier agent 专用词表：人类终审走 review/done，不从这里进。
	mustDeny(t, g, userSub("member"), act(VerbGateVerdict))
	mustAllow(t, g, userSub("member"), act(VerbGateRequest))
}

// MISON-32：认领队列三动作 user-only；bind 放 member（本人认领），readonly 无写权，
// dismiss 收紧 owner/admin。
func TestClaimGate(t *testing.T) {
	g := RBAC{}
	mustAllow(t, g, userSub("readonly"), act(VerbClaimRead))
	mustAllow(t, g, userSub("member"), act(VerbClaimRead))
	mustAllow(t, g, userSub("member"), act(VerbClaimBind))
	mustDeny(t, g, userSub("readonly"), act(VerbClaimBind))
	mustDeny(t, g, userSub("member"), act(VerbClaimDismiss))
	mustAllow(t, g, userSub("admin"), act(VerbClaimDismiss))
	mustAllow(t, g, userSub("owner"), act(VerbClaimDismiss))
}

// MISON-35：集成配置面 user-only 且收紧 owner/admin（member/readonly 不可配外部凭据）。
func TestIntegrationManageGate(t *testing.T) {
	g := RBAC{}
	mustDeny(t, g, userSub("member"), act(VerbIntegrationManage))
	mustDeny(t, g, userSub("readonly"), act(VerbIntegrationManage))
	mustAllow(t, g, userSub("admin"), act(VerbIntegrationManage))
	mustAllow(t, g, userSub("owner"), act(VerbIntegrationManage))
}

// MISON-39 返修二轮：验收门信任根配置（项目 Verifier 指派、agent harness）user-only 且
// 收紧 owner/admin。矩阵必须显式列 actor——缺省 actorsFor 会放行 agent/system，
// 实现方就能自己改写异构判定的依据。
func TestGateTrustConfigGate(t *testing.T) {
	g := RBAC{}
	mustDeny(t, g, agentSub(), act(VerbGateTrust))
	mustDeny(t, g, Subject{ActorType: "system", ActorID: "sys", WorkspaceID: "ws1"}, act(VerbGateTrust))
	mustDeny(t, g, userSub("member"), act(VerbGateTrust))
	mustDeny(t, g, userSub("readonly"), act(VerbGateTrust))
	mustAllow(t, g, userSub("admin"), act(VerbGateTrust))
	mustAllow(t, g, userSub("owner"), act(VerbGateTrust))
}

// MISON-14：项目成员/仓库管理仅 workspace owner/admin（user-only）。
func TestProjectManagementGate(t *testing.T) {
	g := RBAC{}
	for _, v := range []string{VerbProjectMember, VerbProjectRepo} {
		mustAllow(t, g, userSub("owner"), act(v))
		mustAllow(t, g, userSub("admin"), act(v))
		mustDeny(t, g, userSub("member"), act(v))
		mustDeny(t, g, userSub("readonly"), act(v))
		mustDeny(t, g, agentSub(), act(v))
	}
}

// 人类成员可 done/merge/review（M1 不变量：仅经人推进到终态）。
func TestUserTerminalVerbs(t *testing.T) {
	g := RBAC{}
	for _, role := range []string{"owner", "admin", "member"} {
		mustAllow(t, g, userSub(role), act(VerbDone))
		mustAllow(t, g, userSub(role), act(VerbMerge))
	}
	// readonly 无写权，也不能合并。
	mustDeny(t, g, userSub("readonly"), act(VerbDone))
	mustDeny(t, g, userSub("readonly"), act(VerbWrite))
	mustAllow(t, g, userSub("readonly"), act(VerbRead))
}

// human_override 仅 admin/owner（项目锁定决策）。
func TestOverrideGate(t *testing.T) {
	g := RBAC{}
	mustAllow(t, g, userSub("owner"), act(VerbOverride))
	mustAllow(t, g, userSub("admin"), act(VerbOverride))
	mustDeny(t, g, userSub("member"), act(VerbOverride))
	mustDeny(t, g, agentSub(), act(VerbOverride))
}

// 未知 verb 默认拒绝（fail closed）。
func TestUnknownVerbDenies(t *testing.T) {
	g := RBAC{}
	mustDeny(t, g, userSub("owner"), act("launch_missiles"))
	if _, err := g.Decide(context.Background(), userSub("owner"), Action{ObjectType: "x"}); err == nil {
		t.Fatal("empty verb must error")
	}
}

// 跨 workspace 纵深拒绝。
func TestCrossWorkspaceDenies(t *testing.T) {
	g := RBAC{}
	s := userSub("owner")
	mustDeny(t, g, s, Action{Verb: VerbRead, ObjectType: "issue", ObjectID: "i1", WorkspaceID: "ws2"})
	a := agentSub()
	mustDeny(t, g, a, Action{Verb: VerbWrite, ObjectType: "issue", ObjectID: "i1", WorkspaceID: "ws2"})
}

func TestWorkspaceCreateForAnyUser(t *testing.T) {
	g := RBAC{}
	s := Subject{ActorType: "user", ActorID: "u1"} // 无任何 membership
	mustAllow(t, g, s, Action{Verb: VerbWorkspaceCreate, ObjectType: "workspace"})
	mustDeny(t, g, agentSub(), Action{Verb: VerbWorkspaceCreate, ObjectType: "workspace", WorkspaceID: "ws1"})
}

// MISON-22（Must#13）：上下文写入只放人类 actor，且 readonly 不可写。
// 这条必须在 Gate 层被单测钉住——服务层也有一道 actor 断言且返回同样的 403，
// 只测服务层的话，删掉这里的 actorsFor 条目不会有任何测试变红。
func TestContextWriteGate(t *testing.T) {
	g := RBAC{}
	for _, role := range []string{"owner", "admin", "member"} {
		mustAllow(t, g, userSub(role), act(VerbContextWrite))
	}
	mustDeny(t, g, userSub("readonly"), act(VerbContextWrite))
	// agent token 一律不可写，哪怕它角色与成员相同。
	mustDeny(t, g, agentSub(), act(VerbContextWrite))
	// 读仍然随 issue 可读性走（用 VerbRead，不新增只读 verb）。
	mustAllow(t, g, agentSub(), act(VerbRead))
}
