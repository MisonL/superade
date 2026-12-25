package handler_test

// MISON-39（ADR-019）：验收门分级 HTTP 路由接线与鉴权矩阵。
// 门判定的语义在 service 层（mison39_gate_pg_test.go 钉死），这里钉传输层：
// 路由真实挂载、字段投影、agent token 的 actor 类型收口与未认证拦截。

import (
	"context"
	"net/http"
	"testing"
)

func TestMison39GateRoutesAndAuthz(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("g@x.cn", "gatews")
	implID := f.seedAgent(wsID, "impl")
	verifierID := f.seedAgent(wsID, "verifier")

	tok := f.call("POST", "/api/v1/agents/"+implID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(tok, http.StatusOK)
	vtok := f.call("POST", "/api/v1/agents/"+verifierID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(vtok, http.StatusOK)
	implTok := tok.Data["access_token"].(string)
	verifierTok := vtok.Data["access_token"].(string)

	// 种一条 PR 行以查 GET /prs/{id}/gate（分级快照投影）。
	ctx := context.Background()
	_, err := f.pool.Exec(ctx,
		`INSERT INTO repo (id, workspace_id, external_id, clone_url, host_kind) VALUES ('repo1',$1,'g/p','https://gitlab.example.com/g/p','gitlab')`, wsID)
	if err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	_, err = f.pool.Exec(ctx,
		`INSERT INTO pr_ref (id, workspace_id, repo_id, number, url, head_sha, gate_class, gate_categories)
		 VALUES ('pr1',$1,'repo1',7,'https://gitlab.example.com/g/p/-/merge_requests/7','sha-x','critical','["migration_ddl"]'::jsonb)`, wsID)
	if err != nil {
		t.Fatalf("seed pr: %v", err)
	}

	// 未认证一律 401。
	f.mustStatus(f.call("GET", "/api/v1/prs/pr1/gate", "", wsID, nil), http.StatusUnauthorized)

	// GET 状态投影：分级与类别可见，请求列表为空数组而非 null。
	r := f.call("GET", "/api/v1/prs/pr1/gate", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["gate_class"] != "critical" {
		t.Fatalf("gate_class = %v", r.Data["gate_class"])
	}
	cats, ok := r.Data["categories"].([]any)
	if !ok || len(cats) != 1 || cats[0] != "migration_ddl" {
		t.Fatalf("categories = %v", r.Data["categories"])
	}
	if r.Data["requests"] == nil {
		t.Fatal("requests 不应为 null")
	}

	// POST /gate/requests 走 VerbGateRequest（agent 可发起）。Verifier 由项目配置决定
	// （返修 P1-3），空 verifier 合法——这里 pr1 未绑 run，服务层按 409 pr_unbound 拒，
	// 证明请求确实进了服务层而不是卡在鉴权。
	r = f.call("POST", "/api/v1/prs/pr1/gate/requests", implTok, wsID, map[string]any{})
	f.mustStatus(r, http.StatusConflict)
	if r.Err == nil || r.Err.Code != "pr_unbound" {
		t.Fatalf("pr_unbound: %+v", r.Err)
	}

	// POST /gate/requests/{id}/verdict 走 VerbGateVerdict（agent-only）：
	// 人 token 403；agent token 进服务层查请求（这里种一条 pending 请求以验字段与 404）。
	_, err = f.pool.Exec(ctx,
		`INSERT INTO gate_review_request (id, workspace_id, pr_id, requester_type, requester_id, verifier_agent_id, head_sha, categories, state)
		 VALUES ('gr1',$1,'pr1','agent',$2,$3,'sha-x','["migration_ddl"]'::jsonb,'pending')`, wsID, implID, verifierID)
	if err != nil {
		t.Fatalf("seed gate request: %v", err)
	}
	r = f.call("POST", "/api/v1/gate/requests/gr1/verdict", owner, wsID, map[string]any{
		"verdict": "mergeable", "reason": "ok",
	})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "forbidden" {
		t.Fatalf("人调 verdict 应 403: %+v", r.Err)
	}
	// Verifier token 可进服务层：非法枚举 400（证明未卡在路由/鉴权）。
	r = f.call("POST", "/api/v1/gate/requests/gr1/verdict", verifierTok, wsID, map[string]any{
		"verdict": "approved", "reason": "x",
	})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err == nil || r.Err.Code != "gate_verdict_invalid" {
		t.Fatalf("verdict 枚举: %+v", r.Err)
	}
	// 跨 workspace 一律 403。
	r = f.call("GET", "/api/v1/prs/pr1/gate", verifierTok, "ws_foreign", nil)
	f.mustStatus(r, http.StatusForbidden)
}

// TestMison39GateTrustRootHTTP 钉传输层的信任根写面（返修二轮）：harness 与项目 Verifier
// 指派决定「谁是第二路、是否真异构」，路由必须挂 gate.trust_config（user-only +
// owner/admin）。实现 agent token 与普通成员一律 403，否则实现方可以自己改写异构判定
// 依据、或把 Verifier 指到自己可控的 agent，等于自己签发第二路结论。
func TestMison39GateTrustRootHTTP(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("tr@m39.cn", "m39trust")
	implID := f.seedAgent(wsID, "m39-impl")

	tok := f.call("POST", "/api/v1/agents/"+implID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(tok, http.StatusOK)
	implTok := tok.Data["access_token"].(string)
	memberTok := f.inviteAndLogin(owner, wsID, "mate@m39.cn", "member")

	// agent token 改自己的 harness：403（矩阵口就没开）。
	r := f.call("PATCH", "/api/v1/agents/"+implID, implTok, wsID, map[string]any{"harness": "codex"})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "forbidden" {
		t.Fatalf("agent 写 harness 应 403: %+v", r.Err)
	}
	// 普通成员同样不可写（治理面收紧到 owner/admin）。
	f.mustStatus(f.call("PATCH", "/api/v1/agents/"+implID, memberTok, wsID,
		map[string]any{"harness": "codex"}), http.StatusForbidden)

	// 项目 Verifier 重绑：agent 与成员都 403（服务层 gate.trust_config 拦，不是卡在可见性）。
	proj := f.createProjectViaAPI(owner, wsID, "信任根", "m39trust-p", "workspace")
	r = f.call("PATCH", "/api/v1/projects/"+proj, implTok, wsID, map[string]any{"verifier_agent_id": implID})
	f.mustStatus(r, http.StatusForbidden)
	if r.Err == nil || r.Err.Code != "permission_denied" {
		t.Fatalf("agent 重绑 Verifier 应 403 permission_denied: %+v", r.Err)
	}
	f.mustStatus(f.call("PATCH", "/api/v1/projects/"+proj, memberTok, wsID,
		map[string]any{"verifier_agent_id": implID}), http.StatusForbidden)
	// 同一条请求里只改名字不受影响：收紧只落在信任根字段。
	f.mustStatus(f.call("PATCH", "/api/v1/projects/"+proj, memberTok, wsID,
		map[string]any{"name": "只改名"}), http.StatusOK)

	// owner 真人可配置，值真的落库并投影回来看得到。
	r = f.call("PATCH", "/api/v1/agents/"+implID, owner, wsID, map[string]any{"harness": "claude-code"})
	f.mustStatus(r, http.StatusOK)
	if r.Data["harness"] != "claude-code" {
		t.Fatalf("harness 投影 = %v", r.Data["harness"])
	}
	r = f.call("PATCH", "/api/v1/projects/"+proj, owner, wsID, map[string]any{"verifier_agent_id": implID})
	f.mustStatus(r, http.StatusOK)
	if r.Data["verifier_agent_id"] != implID {
		t.Fatalf("verifier_agent_id 投影 = %v", r.Data["verifier_agent_id"])
	}
}
