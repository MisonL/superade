package handler_test

// MISON-33（M3-D）REST 契约验收：/api/v1/skills CRUD 与 /api/v1/agents/{id}/skills 整组替换。
// 钉住：重名 409、PATCH revision 单调、private 跨成员不可见（按不存在）、非创建成员不可
// 编辑他人 private、绑定写面按 MISON-46 收紧到 owner/admin 真人（成员与 agent 一律 403）、
// DELETE 收紧到 owner/admin、绑定整组替换的原子性（坏 id 显式 400
// 且旧绑定保留）、绑定视图名字序，以及事件脊柱四类 verb 留痕。

import (
	"net/http"
	"strings"
	"testing"
)

func TestMison33SkillsCRUDHTTP(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("own@m33.cn", "m33")
	member := f.inviteAndLogin(owner, wsID, "mem@m33.cn", "member")

	// 无 token 一律 401。
	if r := f.call("GET", "/api/v1/skills", "", wsID, nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("未认证 GET = %d", r.Status)
	}

	// 新建（多行正文随 JSON 进 content）。
	r := f.call("POST", "/api/v1/skills", owner, wsID, map[string]any{
		"name": "对账口径", "description": "月结前的对账规则",
		"content": "第一行\n第二行\n第三行",
	})
	f.mustStatus(r, http.StatusCreated)
	skillID, _ := r.Data["id"].(string)
	if skillID == "" || r.Data["revision"].(float64) != 1 {
		t.Fatalf("create 回显异常: %v", r.Data)
	}
	if r.Data["can_edit"] != true {
		t.Fatalf("创建者应可编辑")
	}

	// 重名 409（空间内唯一）。
	dup := f.call("POST", "/api/v1/skills", member, wsID, map[string]any{"name": "对账口径"})
	f.mustStatus(dup, http.StatusConflict)
	if dup.Err == nil || dup.Err.Code != "skill_name_taken" {
		t.Fatalf("重名 code = %+v", dup.Err)
	}

	// 列表不带正文；单条带正文且逐字保留换行。
	r = f.call("GET", "/api/v1/skills", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("列表为空")
	}
	row0, _ := items[0].(map[string]any)
	if c, ok := row0["content"].(string); ok && c != "" {
		t.Fatalf("列表不该带正文")
	}
	r = f.call("GET", "/api/v1/skills/"+skillID, owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["content"] != "第一行\n第二行\n第三行" {
		t.Fatalf("正文回显失真: %v", r.Data["content"])
	}

	// PATCH 只改 description：revision 单调 +1，content 不动。
	r = f.call("PATCH", "/api/v1/skills/"+skillID, owner, wsID,
		map[string]any{"description": "改过的说明"})
	f.mustStatus(r, http.StatusOK)
	if r.Data["revision"].(float64) != 2 {
		t.Fatalf("revision = %v, want 2", r.Data["revision"])
	}
	if r.Data["content"] != "第一行\n第二行\n第三行" {
		t.Fatalf("PATCH 不该动正文")
	}

	// 超限正文显式 400（不是静默截断入库）。
	r = f.call("PATCH", "/api/v1/skills/"+skillID, owner, wsID,
		map[string]any{"content": strings.Repeat("长", (32<<10)+1)})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err.Code != "invalid_content" {
		t.Fatalf("超限 code = %s", r.Err.Code)
	}

	// 审计脊柱四类 verb。
	if f.countVerbM18(wsID, "skill.create") != 1 || f.countVerbM18(wsID, "skill.update") != 1 {
		t.Fatalf("skill 审计留痕缺失: create=%d update=%d",
			f.countVerbM18(wsID, "skill.create"), f.countVerbM18(wsID, "skill.update"))
	}
}

func TestMison33PrivateVisibilityHTTP(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("o2@m33.cn", "m33b")
	member := f.inviteAndLogin(owner, wsID, "m2@m33.cn", "member")

	r := f.call("POST", "/api/v1/skills", owner, wsID, map[string]any{
		"name": "老板私有", "visibility": "private", "content": "机密",
	})
	f.mustStatus(r, http.StatusCreated)
	privID, _ := r.Data["id"].(string)

	// 成员列表不可见、GET/PATCH 按不存在。
	r = f.call("GET", "/api/v1/skills", member, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	for _, it := range r.Data["items"].([]any) {
		if m, _ := it.(map[string]any); m["id"] == privID {
			t.Fatalf("private 泄漏进成员列表")
		}
	}
	if rr := f.call("GET", "/api/v1/skills/"+privID, member, wsID, nil); rr.Status != http.StatusNotFound {
		t.Fatalf("成员读他人 private = %d, want 404", rr.Status)
	}
	if rr := f.call("PATCH", "/api/v1/skills/"+privID, member, wsID,
		map[string]any{"content": "覆盖"}); rr.Status != http.StatusNotFound {
		t.Fatalf("成员改他人 private = %d, want 404", rr.Status)
	}
	// 成员即便能过 verb，DELETE 也被 Gate 收口（delete 仅 owner/admin）。
	if rr := f.call("DELETE", "/api/v1/skills/"+privID, member, wsID, nil); rr.Status != http.StatusForbidden {
		t.Fatalf("成员 DELETE = %d, want 403", rr.Status)
	}
	// 创建者（owner）始终可见可编辑。
	if rr := f.call("GET", "/api/v1/skills/"+privID, owner, wsID, nil); rr.Status != http.StatusOK {
		t.Fatalf("owner 读自己的 private = %d", rr.Status)
	}
}

func TestMison33AgentBindingHTTP(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("o3@m33.cn", "m33c")
	member := f.inviteAndLogin(owner, wsID, "m3@m33.cn", "member")
	agentID := f.seedAgent(wsID, "worker")

	mk := func(name string) string {
		r := f.call("POST", "/api/v1/skills", owner, wsID, map[string]any{
			"name": name, "content": name + " 正文",
		})
		f.mustStatus(r, http.StatusCreated)
		id, _ := r.Data["id"].(string)
		return id
	}
	sBeta := mk("beta")
	sAlpha := mk("alpha")
	sPriv := mk("私密件")
	if r := f.call("PATCH", "/api/v1/skills/"+sPriv, owner, wsID,
		map[string]any{"visibility": "private"}); r.Status != http.StatusOK {
		t.Fatalf("转 private 失败: %+v", r.Err)
	}

	// 缺 skill_ids 显式 400（区分"忘传"与"清空"）。
	bad := f.call("PUT", "/api/v1/agents/"+agentID+"/skills", owner, wsID, map[string]any{})
	f.mustStatus(bad, http.StatusBadRequest)
	if bad.Err.Code != "skill_ids_required" {
		t.Fatalf("缺字段 code = %s", bad.Err.Code)
	}

	// 整组替换后读取按名字序。
	r := f.call("PUT", "/api/v1/agents/"+agentID+"/skills", owner, wsID,
		map[string]any{"skill_ids": []string{sBeta, sAlpha}})
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/agents/"+agentID+"/skills", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["name"] != "alpha" {
		t.Fatalf("绑定视图未按名字序: %v", items)
	}

	// 原子性：混入不存在的 id 整次失败，旧绑定原样保留。
	bad = f.call("PUT", "/api/v1/agents/"+agentID+"/skills", owner, wsID,
		map[string]any{"skill_ids": []string{sAlpha, "sk_ghost"}})
	f.mustStatus(bad, http.StatusBadRequest)
	if bad.Err.Code != "skill_not_found" {
		t.Fatalf("坏 id code = %s", bad.Err.Code)
	}
	r = f.call("GET", "/api/v1/agents/"+agentID+"/skills", owner, wsID, nil)
	if items, _ := r.Data["items"].([]any); len(items) != 2 {
		t.Fatalf("失败替换不该动旧绑定: %v", items)
	}

	// MISON-46 后绑定是治理面：成员（无论 workspace 还是他人 private 技能）一律 403，
	// 收紧落在 Gate 的 skill.bind_manage（private 的越权绑定在服务层还有内层兜底）。
	bad = f.call("PUT", "/api/v1/agents/"+agentID+"/skills", member, wsID,
		map[string]any{"skill_ids": []string{sPriv}})
	if bad.Status != http.StatusForbidden || bad.Err.Code != "forbidden" {
		t.Fatalf("成员绑他人 private = %+v, want 403 forbidden", bad.Err)
	}
	bad = f.call("PUT", "/api/v1/agents/"+agentID+"/skills", member, wsID,
		map[string]any{"skill_ids": []string{sAlpha}})
	if bad.Status != http.StatusForbidden {
		t.Fatalf("成员绑 workspace 技能也应 403: %+v", bad.Err)
	}

	// 空数组 = 全解绑（owner 真人可配）。
	r = f.call("PUT", "/api/v1/agents/"+agentID+"/skills", owner, wsID,
		map[string]any{"skill_ids": []string{}})
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/agents/"+agentID+"/skills", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if items, _ := r.Data["items"].([]any); len(items) != 0 {
		t.Fatalf("全解绑后仍有绑定: %v", items)
	}
	f.mustStatus(f.call("PUT", "/api/v1/agents/"+agentID+"/skills", owner, wsID,
		map[string]any{"skill_ids": []string{sAlpha}}), http.StatusOK)

	// 绑定动作进事件脊柱。
	if f.countVerbM18(wsID, "agent.skills_update") < 3 {
		t.Fatalf("agent.skills_update 审计缺失: %d", f.countVerbM18(wsID, "agent.skills_update"))
	}

	// 软删技能后：PUT 再绑显式 400（绑定视图此时已为空）。
	r = f.call("DELETE", "/api/v1/skills/"+sAlpha, owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	r = f.call("PUT", "/api/v1/agents/"+agentID+"/skills", owner, wsID,
		map[string]any{"skill_ids": []string{sAlpha}})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err.Code != "skill_not_found" {
		t.Fatalf("重绑软删技能 code = %s", r.Err.Code)
	}
	r = f.call("GET", "/api/v1/skills/"+sAlpha, owner, wsID, nil)
	f.mustStatus(r, http.StatusNotFound)
}
