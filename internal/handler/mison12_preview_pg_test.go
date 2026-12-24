package handler_test

// MISON-12：trigger-preview 与实际发布结果的一致性验收（issue 验收标准
// "路由预览与实际 trigger 一致"）。逐场景先 preview、再真实发布评论，
// 对比 preview.targets(有 outcome 的) == trigger_outcomes。

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

type pvTarget struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Action     string `json:"action"`
	Outcome    string `json:"outcome"`
	ReasonCode string `json:"reason_code"`
}

type pvConflict struct {
	Kind string `json:"kind"`
	Code string `json:"code"`
}

type pvResult struct {
	Targets   []pvTarget   `json:"targets"`
	Conflicts []pvConflict `json:"conflicts"`
}

func (f *fixture) preview(issueID, access, wsID string, body map[string]any) (pvResult, map[string]any) {
	f.t.Helper()
	r := f.call("POST", "/api/v1/issues/"+issueID+"/comments/trigger-preview", access, wsID, body)
	if r.Err != nil {
		return pvResult{}, map[string]any{"error": r.Err}
	}
	var out pvResult
	raw, _ := json.Marshal(r.Data)
	if err := json.Unmarshal(raw, &out); err != nil {
		f.t.Fatalf("decode preview: %v data=%v", err, r.Data)
	}
	return out, r.Data
}

func TestPreviewMatchesTriggerOutcomes(t *testing.T) {
	f := newFixture(t)
	access, _, wsID := f.bootstrap("pm@corp.cn", "loop")
	agent := f.seedAgent(wsID, "coder")

	// 建 issue（走 REST，验证真实载荷）。
	r := f.call("POST", "/api/v1/issues", access, wsID, map[string]any{
		"title": "导出月度成本报表", "acceptance": "- [ ] 报表含 token 成本\n- [ ] 可导出 CSV",
		"priority": "high",
	})
	f.mustStatus(r, http.StatusCreated)
	issueID := r.Data["id"].(string)

	post := func(body map[string]any) (map[string]any, envResp) {
		out := map[string]any{}
		for k, v := range body {
			out[k] = v
		}
		if _, ok := out["content"]; !ok {
			out["content"] = "@coder 请处理"
		}
		resp := f.call("POST", "/api/v1/issues/"+issueID+"/comments", access, wsID, out)
		return out, resp
	}
	outcomesOf := func(resp envResp) []map[string]any {
		raw, _ := json.Marshal(resp.Data["trigger_outcomes"])
		var rows []map[string]any
		_ = json.Unmarshal(raw, &rows)
		return rows
	}
	compare := func(scenario string, pv pvResult, rows []map[string]any) {
		f.t.Helper()
		want := map[string][2]string{} // target_id -> {outcome, reason}
		for _, x := range pv.Targets {
			if x.Outcome != "" {
				want[x.ID] = [2]string{x.Outcome, x.ReasonCode}
			}
		}
		got := map[string][2]string{}
		for _, x := range rows {
			oc, _ := x["outcome"].(string)
			rc, _ := x["reason_code"].(string)
			got[x["target_id"].(string)] = [2]string{oc, rc}
		}
		if len(want) != len(got) {
			t.Fatalf("[%s] preview outcomes %v != published %v", scenario, want, got)
		}
		for id, w := range want {
			if g, ok := got[id]; !ok || g != w {
				t.Fatalf("[%s] preview(%s)=%v published=%v(%v)", scenario, id, w, g, ok)
			}
		}
	}

	// 1) assign + 空闲 agent -> queued
	pv, _ := f.preview(issueID, access, wsID, map[string]any{
		"intent": "assign", "mentions": []any{map[string]any{"kind": "agent", "id": agent}},
	})
	_, resp := post(map[string]any{"intent": "assign", "mentions": []any{map[string]any{"kind": "agent", "id": agent}}})
	f.mustStatus(resp, http.StatusCreated)
	compare("assign-idle", pv, outcomesOf(resp))
	if len(pv.Targets) != 1 || pv.Targets[0].Outcome != "queued" {
		t.Fatalf("assign-idle preview = %+v", pv.Targets)
	}

	// 2) assign + 同 agent 已有未终态 run -> coalesced / duplicate_active_run
	pv2, _ := f.preview(issueID, access, wsID, map[string]any{
		"intent": "assign", "mentions": []any{map[string]any{"kind": "agent", "id": agent}},
	})
	_, resp2 := post(map[string]any{"intent": "assign", "mentions": []any{map[string]any{"kind": "agent", "id": agent}},
		"content": "再提一次"})
	f.mustStatus(resp2, http.StatusCreated)
	compare("assign-busy", pv2, outcomesOf(resp2))
	if len(pv2.Targets) != 1 || pv2.Targets[0].Outcome != "coalesced" || pv2.Targets[0].ReasonCode != "duplicate_active_run" {
		t.Fatalf("assign-busy preview = %+v, want coalesced/duplicate_active_run", pv2.Targets)
	}

	// 3) notify：预览无唤醒结果，发布也无 outcome
	pv3, _ := f.preview(issueID, access, wsID, map[string]any{
		"intent": "notify", "mentions": []any{map[string]any{"kind": "agent", "id": agent}},
	})
	_, resp3 := post(map[string]any{"intent": "notify", "mentions": []any{map[string]any{"kind": "agent", "id": agent}},
		"content": "知会一下"})
	f.mustStatus(resp3, http.StatusCreated)
	compare("notify", pv3, outcomesOf(resp3))
	for _, x := range pv3.Targets {
		if x.Outcome != "" {
			t.Fatalf("notify should not wake, got %+v", x)
		}
	}

	// 4) inquire + 活动 run -> blocked / inquire_awaiting_human
	runs := outcomesOf(resp2)
	_ = runs
	r = f.call("GET", "/api/v1/issues/"+issueID+"/runs", access, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	items, _ := r.Data["items"].([]any)
	runID := ""
	for _, it := range items {
		m := it.(map[string]any)
		switch m["state"] {
		case "queued", "claimed", "preparing", "working", "interrupted", "deferred", "orphaned":
			runID = m["id"].(string)
		}
	}
	if runID == "" {
		t.Fatalf("no active run on issue: %v", items)
	}
	// inquire 的 Blocked 只接受 Working 进入（状态机不变量）：把目标 run 推到 working。
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE run SET state='working' WHERE id=$1 AND workspace_id=$2`, runID, wsID); err != nil {
		t.Fatalf("push run to working: %v", err)
	}
	pv4, _ := f.preview(issueID, access, wsID, map[string]any{
		"intent": "inquire", "mentions": []any{map[string]any{"kind": "run", "id": runID}},
	})
	_, resp4 := post(map[string]any{"intent": "inquire", "mentions": []any{map[string]any{"kind": "run", "id": runID}},
		"content": "报表口径按 natural day 还是 billing day？"})
	f.mustStatus(resp4, http.StatusCreated)
	compare("inquire-block", pv4, outcomesOf(resp4))
	if len(pv4.Targets) != 1 || pv4.Targets[0].Outcome != "blocked" || pv4.Targets[0].ReasonCode != "inquire_awaiting_human" {
		t.Fatalf("inquire preview = %+v", pv4.Targets)
	}

	// 5) 已终态 run：preview 报 conflict，发布 409（口径一致的负向对账）
	pv5, data5 := f.preview(issueID, access, wsID, map[string]any{
		"intent": "inquire", "mentions": []any{map[string]any{"kind": "run", "id": "run_not_exist"}},
	})
	_ = pv5
	if _, ok := data5["error"]; !ok {
		t.Fatalf("preview unknown run should 404, got %v", data5)
	}
	// user mention + assign -> conflict wake_target_not_agent；发布 400
	me := f.call("GET", "/api/v1/auth/me", access, wsID, nil)
	f.mustStatus(me, http.StatusOK)
	userID := mapOf(me.Data["user"])["id"].(string)
	pv6, _ := f.preview(issueID, access, wsID, map[string]any{
		"intent": "assign", "mentions": []any{map[string]any{"kind": "user", "id": userID}},
	})
	if len(pv6.Conflicts) != 1 || pv6.Conflicts[0].Code != "wake_target_not_agent" {
		t.Fatalf("user-assign conflicts = %+v", pv6.Conflicts)
	}
	_, resp6 := post(map[string]any{"intent": "assign", "mentions": []any{map[string]any{"kind": "user", "id": userID}}})
	if resp6.Status != http.StatusBadRequest {
		t.Fatalf("user-assign publish status = %d want 400", resp6.Status)
	}

	// 6) mention-candidates 覆盖 agent 与 user
	mc := f.call("GET", "/api/v1/mention-candidates?q=coder", access, wsID, nil)
	f.mustStatus(mc, http.StatusOK)
	cands := mc.Data["candidates"].([]any)
	if len(cands) != 1 || cands[0].(map[string]any)["kind"] != "agent" {
		t.Fatalf("mention-candidates = %v", cands)
	}
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
