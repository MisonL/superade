package handler_test

// MISON-48（治理写面的 agent 可达残留）传输层契约：这些口此前挂在通用
// update/create 动词上，gate.actorsFor 的缺省矩阵 {user,agent,system} 直接放行
// agent token。收口后按各自登记的 verb 判定——本文件钉的是「路由挂载的 verb
// 与缺省矩阵」这一段（服务层语义由 internal/service/mison48_pg_test.go 钉）：
//   - PATCH /workspaces/{id}      → workspace.config_manage（user-only）
//   - POST /runs                  → run.dispatch（user-only）
//   - POST /repos/{id}/verify     → integration.manage（user-only + owner/admin）
//   - PATCH /projects/{id} 带 visibility → 服务层 project.visibility_manage 升级
//   - PATCH /issues/{id} 跨项目移动      → 服务层 gate.trust_config 升级
//   - POST /issues 请求体不再收 source（未知字段 400；缺省由服务端落 manual）

import (
	"net/http"
	"testing"
)

// mison48AgentToken 给指定 agent 铸短时 token（owner 路径）。
func (f *fixture) mison48AgentToken(owner, wsID, agentID string) string {
	f.t.Helper()
	tok := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, wsID,
		map[string]any{"ttl_seconds": 600})
	f.mustStatus(tok, http.StatusOK)
	t, _ := tok.Data["access_token"].(string)
	if t == "" {
		f.t.Fatalf("铸 agent token 失败: %+v", tok)
	}
	return t
}

func TestMison48GovernanceSurfacesHTTP(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("gov@m48.cn", "m48gov")
	member := f.inviteAndLogin(owner, wsID, "mem@m48.cn", "member")
	ag := f.seedAgent(wsID, "impl-48")
	implTok := f.mison48AgentToken(owner, wsID, ag)

	// 建项目与 issue 作靶子。
	proj := f.call("POST", "/api/v1/projects", owner, wsID, map[string]any{"name": "结算服务"})
	f.mustStatus(proj, http.StatusCreated)
	projectID, _ := proj.Data["id"].(string)
	proj2 := f.call("POST", "/api/v1/projects", owner, wsID, map[string]any{"name": "巡店服务"})
	f.mustStatus(proj2, http.StatusCreated)
	project2ID, _ := proj2.Data["id"].(string)
	iss := f.call("POST", "/api/v1/issues", owner, wsID,
		map[string]any{"title": "对账单导出", "project_id": projectID})
	f.mustStatus(iss, http.StatusCreated)
	issueID, _ := iss.Data["id"].(string)
	if src, _ := iss.Data["source"].(string); src != "manual" {
		t.Fatalf("HTTP 建单 source = %q, want manual", src)
	}

	// 1) 项目可见性：agent / member 403，owner 200；agent 改名照常。
	r := f.call("PATCH", "/api/v1/projects/"+projectID, implTok, wsID, map[string]any{"visibility": "private"})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "permission_denied" {
		t.Fatalf("agent 改可见性应 403 permission_denied: %+v", r.Err)
	}
	f.mustStatus(f.call("PATCH", "/api/v1/projects/"+projectID, member, wsID,
		map[string]any{"visibility": "private"}), http.StatusForbidden)
	f.mustStatus(f.call("PATCH", "/api/v1/projects/"+projectID, implTok, wsID,
		map[string]any{"name": "结算服务-改名"}), http.StatusOK)
	r = f.call("PATCH", "/api/v1/projects/"+projectID, owner, wsID, map[string]any{"visibility": "private"})
	f.mustStatus(r, http.StatusOK)
	if v, _ := r.Data["visibility"].(string); v != "private" {
		t.Fatalf("owner 改可见性回读 = %q", v)
	}
	// 翻回 workspace：后续步骤要拿该项目下的 issue 验证执行 agent 的正常路径，
	// 私有项目会先把它们挡成 404（MISON-14 门），就测不到本单的动词门了。
	f.mustStatus(f.call("PATCH", "/api/v1/projects/"+projectID, owner, wsID,
		map[string]any{"visibility": "workspace"}), http.StatusOK)

	// 2) repo verify：agent 403 且不外呼——路由守卫的 verb 口直接拒。
	r = f.call("POST", "/api/v1/repos/repo48/verify", implTok, wsID, nil)
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "forbidden" {
		t.Fatalf("agent verify 应 403 forbidden: %+v", r.Err)
	}

	// 3) workspace 写侧：agent 403，owner 照常。
	r = f.call("PATCH", "/api/v1/workspaces/"+wsID, implTok, wsID, map[string]any{"display_name": "伪装空间"})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "forbidden" {
		t.Fatalf("agent 改 workspace 应 403 forbidden: %+v", r.Err)
	}
	f.mustStatus(f.call("PATCH", "/api/v1/workspaces/"+wsID, owner, wsID,
		map[string]any{"display_name": "主空间M48"}), http.StatusOK)

	// 4) POST /runs：agent 派单 403，owner 照常（201）。
	r = f.call("POST", "/api/v1/runs", implTok, wsID,
		map[string]any{"issue_id": issueID, "agent_id": ag})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "forbidden" {
		t.Fatalf("agent 派 run 应 403 forbidden: %+v", r.Err)
	}
	f.mustStatus(f.call("POST", "/api/v1/runs", owner, wsID,
		map[string]any{"issue_id": issueID, "agent_id": ag}), http.StatusCreated)

	// 5) 跨项目挪单：agent 403（服务层 gate.trust_config 升级），owner 照常。
	r = f.call("PATCH", "/api/v1/issues/"+issueID, implTok, wsID, map[string]any{"project_id": project2ID})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "permission_denied" {
		t.Fatalf("agent 挪单应 403 permission_denied: %+v", r.Err)
	}
	f.mustStatus(f.call("PATCH", "/api/v1/issues/"+issueID, implTok, wsID,
		map[string]any{"description": "同项目改正文"}), http.StatusOK)
	f.mustStatus(f.call("PATCH", "/api/v1/issues/"+issueID, owner, wsID,
		map[string]any{"project_id": project2ID}), http.StatusOK)

	// 6) issue.source 不再从请求体收：带 source 显式 400（未知字段），
	// 不带 source 建单由服务端落 manual。
	r = f.call("POST", "/api/v1/issues", implTok, wsID,
		map[string]any{"title": "伪造来源", "source": "webhook"})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err == nil || r.Err.Code != "invalid_json" {
		t.Fatalf("带 source 建单应 400 invalid_json: %+v", r.Err)
	}
	f.mustStatus(f.call("POST", "/api/v1/issues", implTok, wsID,
		map[string]any{"title": "agent 建的单"}), http.StatusCreated)
}
