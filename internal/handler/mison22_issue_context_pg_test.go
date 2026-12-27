package handler_test

// MISON-22（M5-G）REST 端到端验收：GET/PATCH /api/v1/issues/{id}/context。
// 钉死：乐观并发（同 revision 后者 409 + reason_code）、revision 单调、字段 allowlist
// 显式 400、agent token 不能写、跨 workspace 按不存在、私有项目非成员按不存在、
// 打回（带返工要求）与 human_override 同事务写入上下文且审计链自洽。

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/superade/superade/internal/daemon"
	"github.com/superade/superade/internal/harness"
	"github.com/superade/superade/internal/store/sqlc"
)

func TestMison22IssueContextHTTP(t *testing.T) {
	f := newFixture(t)
	owner, _, wsID := f.bootstrap("ctx@m22.cn", "m22")
	proj := f.createProjectViaAPI(owner, wsID, "对账", "recon", "workspace")
	issueID := f.createIssueViaAPI(owner, wsID, proj, "对账导出")

	// 没 token 一律 401。
	r := f.call("GET", "/api/v1/issues/"+issueID+"/context", "", wsID, nil)
	f.mustStatus(r, http.StatusUnauthorized)

	// 还没记过上下文：200 + revision 0 + 空态（不是 404）。
	r = f.call("GET", "/api/v1/issues/"+issueID+"/context", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["revision"].(float64) != 0 {
		t.Fatalf("空上下文 revision = %v", r.Data["revision"])
	}
	if r.Data["schema_version"].(float64) != 1 {
		t.Fatalf("schema_version = %v", r.Data["schema_version"])
	}

	// 首次写入：expected_revision 0 -> revision 1。
	r = f.call("PATCH", "/api/v1/issues/"+issueID+"/context", owner, wsID, map[string]any{
		"expected_revision": 0, "reason": "记下已确认决策",
		"state": map[string]any{"decisions": []map[string]any{{"text": "导出走异步任务", "source": "manual"}}},
	})
	f.mustStatus(r, http.StatusOK)
	if r.Data["revision"].(float64) != 1 {
		t.Fatalf("revision = %v, want 1", r.Data["revision"])
	}
	if summary, _ := r.Data["summary"].(string); !strings.Contains(summary, "导出走异步任务") {
		t.Fatalf("summary 没带上决策: %q", summary)
	}

	// 同一个 expected_revision 再打：409 + reason_code=revision_conflict（并发写不覆盖）。
	stale := f.call("PATCH", "/api/v1/issues/"+issueID+"/context", owner, wsID, map[string]any{
		"expected_revision": 0, "reason": "并发的另一次改",
		"state": map[string]any{"decisions": []map[string]any{{"text": "被覆盖的决策"}}},
	})
	f.mustStatus(stale, http.StatusConflict)
	if stale.Err == nil || stale.Err.Code != "revision_conflict" {
		t.Fatalf("409 code = %+v", stale.Err)
	}
	if stale.Err.Details["reason_code"] != "revision_conflict" {
		t.Fatalf("409 details = %v", stale.Err.Details)
	}
	if stale.Err.Details["current_revision"].(float64) != 1 {
		t.Fatalf("409 current_revision = %v", stale.Err.Details["current_revision"])
	}
	// 没被覆盖：读回来还是原决策。
	r = f.call("GET", "/api/v1/issues/"+issueID+"/context", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if r.Data["revision"].(float64) != 1 {
		t.Fatalf("冲突写不该改到 revision: %v", r.Data["revision"])
	}
	if s, _ := r.Data["summary"].(string); !strings.Contains(s, "导出走异步任务") || strings.Contains(s, "被覆盖") {
		t.Fatalf("冲突写污染了状态: %q", s)
	}

	// 缺 expected_revision 与缺 reason：显式 400。
	r = f.call("PATCH", "/api/v1/issues/"+issueID+"/context", owner, wsID, map[string]any{
		"reason": "忘了带租约", "state": map[string]any{"decisions": []any{}},
	})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err.Code != "expected_revision_required" {
		t.Fatalf("缺 expected_revision code = %s", r.Err.Code)
	}
	r = f.call("PATCH", "/api/v1/issues/"+issueID+"/context", owner, wsID, map[string]any{
		"expected_revision": 1, "state": map[string]any{"decisions": []any{}},
	})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err.Code != "reason_required" {
		t.Fatalf("缺 reason code = %s", r.Err.Code)
	}
	// 未知字段：allowlist 之外的键显式 400（不静默丢）。
	r = f.call("PATCH", "/api/v1/issues/"+issueID+"/context", owner, wsID, map[string]any{
		"expected_revision": 1, "reason": "塞自由文本",
		"state": map[string]any{"notes": "一整段自由文本"},
	})
	f.mustStatus(r, http.StatusBadRequest)
	if r.Err.Code != "unknown_context_field" {
		t.Fatalf("未知字段 code = %s", r.Err.Code)
	}

	// agent token：能读（随 issue 可读性），不能写（P1a Must#13 的边界）。
	agentID := f.seedAgent(wsID, "ctxbot")
	tr := f.call("POST", "/api/v1/agents/"+agentID+"/tokens", owner, "", map[string]any{"ttl_seconds": 600})
	f.mustStatus(tr, http.StatusOK)
	agentTok := tr.Data["access_token"].(string)
	r = f.call("GET", "/api/v1/issues/"+issueID+"/context", agentTok, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	r = f.call("PATCH", "/api/v1/issues/"+issueID+"/context", agentTok, wsID, map[string]any{
		"expected_revision": 1, "reason": "agent 自述",
		"state": map[string]any{"decisions": []map[string]any{{"text": "agent 写的决策"}}},
	})
	f.mustStatus(r, http.StatusForbidden)
	// 断到具体 code 才钉得住是哪一层挡的。HTTP 上先撞的是 Gate 的
	// authz.VerbContextWrite（actorsFor 只放 user），所以 code 是 forbidden 且原因串里
	// 带 issue_context.write；若那条 actorsFor 被删，actorsForDefault 会退回放行 agent，
	// 这请求就会走到服务层、拿到 actor_not_allowed —— 两条 code 不一样，本断言会红。
	// 服务层那道的正身由 internal/service 的用例钉（直接调服务，绕过中间件）。
	if r.Err == nil || r.Err.Code != "forbidden" ||
		!strings.Contains(r.Err.Message, "issue_context.write") {
		t.Fatalf("agent 写上下文应被 Gate 的 VerbContextWrite 挡下，得到 %+v", r.Err)
	}

	// 跨 workspace：Require 把不属于本空间的 token 挡在门外（403），
	// 服务层再用作用域过滤把跨空间读与写都按不存在处理（见服务层用例）。
	otherTok := f.inviteAndLogin(owner, wsID, "ctx-other@m22.cn", "member")
	r = f.call("GET", "/api/v1/issues/"+issueID+"/context", otherTok, "ws_foreign", nil)
	f.mustStatus(r, http.StatusForbidden)
	r = f.call("PATCH", "/api/v1/issues/"+issueID+"/context", otherTok, "ws_foreign", map[string]any{
		"expected_revision": 1, "reason": "越界写", "state": map[string]any{"decisions": []map[string]any{{"text": "x"}}},
	})
	f.mustStatus(r, http.StatusForbidden)

	// 私有项目：非成员对上下文同样按不存在处理（复用 MISON-14 的 guardIssue）。
	plebTok := f.inviteAndLogin(owner, wsID, "pleb-ctx@m22.cn", "member")
	priv := f.createProjectViaAPI(owner, wsID, "薪酬私有", "payroll-priv", "private")
	privIssue := f.createIssueViaAPI(owner, wsID, priv, "薪酬核算")
	r = f.call("GET", "/api/v1/issues/"+privIssue+"/context", plebTok, wsID, nil)
	f.mustStatus(r, http.StatusNotFound)
	r = f.call("PATCH", "/api/v1/issues/"+privIssue+"/context", plebTok, wsID, map[string]any{
		"expected_revision": 0, "reason": "非成员写", "state": map[string]any{"decisions": []map[string]any{{"text": "x"}}},
	})
	f.mustStatus(r, http.StatusNotFound)
	// 成员（owner）自己能写。
	r = f.call("PATCH", "/api/v1/issues/"+privIssue+"/context", owner, wsID, map[string]any{
		"expected_revision": 0, "reason": "成员写", "state": map[string]any{"rejected_options": []map[string]any{{"text": "同步导出", "reason": "会拖垮对账任务"}}},
	})
	f.mustStatus(r, http.StatusOK)

	// 打回（经评审端点，带返工要求）-> 上下文出现 rework 且带 reason/head_sha/要求。
	// 这里用真实建需求/入队 API 铺数据，避免 seedRun 写死 issue.number=1 撞号。
	revIssue := f.createIssueViaAPI(owner, wsID, proj, "评审打回用例")
	rr := f.call("POST", "/api/v1/runs", owner, wsID, map[string]any{
		"issue_id": revIssue, "agent_id": agentID, "ci_mode": "ci",
	})
	f.mustStatus(rr, http.StatusCreated)
	revRun := rr.Data["id"].(string)
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE run SET state='review', evidence_head_sha='sha-http', evidence_verified_by='ci', head_sha='sha-http' WHERE id=$1`,
		revRun); err != nil {
		t.Fatal(err)
	}
	r = f.call("POST", "/api/v1/runs/"+revRun+"/review", owner, wsID, map[string]any{
		"decision": "reject", "reason": "金额对平口径错了", "requirements": []string{"补跨店汇总用例"},
	})
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/issues/"+revIssue+"/context", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if s, _ := r.Data["summary"].(string); !strings.Contains(s, "金额对平口径错了") ||
		!strings.Contains(s, "sha-http") || !strings.Contains(s, "补跨店汇总用例") {
		t.Fatalf("打回后 summary = %q", s)
	}

	// human_override 同事务写入上下文（测试台与 main 同一条装配）。
	ovIssue := f.createIssueViaAPI(owner, wsID, proj, "人工旁路口径")
	rr = f.call("POST", "/api/v1/runs", owner, wsID, map[string]any{
		"issue_id": ovIssue, "agent_id": agentID, "ci_mode": "ci",
	})
	f.mustStatus(rr, http.StatusCreated)
	ovRun := rr.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs/"+ovRun+"/human-override", owner, wsID, map[string]any{
		"reason": "人工核验通过", "head_sha": "deadbeef",
	})
	f.mustStatus(r, http.StatusOK)
	r = f.call("GET", "/api/v1/issues/"+ovIssue+"/context", owner, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	if s, _ := r.Data["summary"].(string); !strings.Contains(s, "人工旁路证据核验") ||
		!strings.Contains(s, "deadbeef") {
		t.Fatalf("override 后 summary = %q", s)
	}

	// 审计链自洽：context 写入与业务写同事务，链不断。
	if _, err := f.chain.VerifyWorkspace(context.Background(), f.q, wsID, 0, 0); err != nil {
		t.Fatalf("chain verify: %v", err)
	}
}

// TestMison22ReworkPromptAcrossRealDaemon 是 Must#13 的最末端验收：真 daemon +
// 假 harness（脚本把 stdin 收到的 prompt 追加落盘）跑完首轮 -> 人打回并取消该 run ->
// 在同一 issue 上派第二个 run -> 断言第二个 run 真送进 harness 的 prompt 里带上了
// 上一轮的打回原因、返工要求与 head_sha（断言的是提示词内容，不是调用次数）。
func TestMison22ReworkPromptAcrossRealDaemon(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("rework@daemon.cn", "rework-daemon")
	agentID := f.seedAgent(wsID, "worker")
	agentTok := agentToken(t, f, user, wsID, agentID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "对账导出", "ci_mode": "none", "acceptance": "金额对平",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)

	// 假 harness：把每轮收到的 prompt 追加进同一个文件（按轮次顺序），再输出一段
	// 合法 CLI JSON，让 daemon 自己走完 done -> review。
	promptDir := t.TempDir()
	promptLog := filepath.Join(promptDir, "prompts.log")
	script := "#!/bin/sh\n" +
		"echo " + `"` + "=== PROMPT ===" + `"` + " >> " + `"` + promptLog + `"` + "\n" +
		"cat >> " + `"` + promptLog + `"` + "\n" +
		"echo '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"sess-rework\",\"model\":\"fake-1\"}'\n" +
		"echo '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"num_turns\":1,\"session_id\":\"sess-rework\",\"result\":\"done\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}'\n"
	claudePath := filepath.Join(t.TempDir(), "fake-claude")
	if err := os.WriteFile(claudePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m22Work, m22Repo := t.TempDir(), gitRepo(t)
	client, err := daemon.New(daemon.Config{
		ServerURL: "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/v1/daemon/ws",
		Token:     agentTok, WorkspaceID: wsID,
		RuntimeName: "rt-rework", Slots: 1, Adapter: harness.ClaudeCodeAdapter{ExecPath: claudePath},
		Workdir: m22Work, RepoDir: m22Repo, TestCmd: "true",
		IdleTimeout: 30 * time.Second, WallTimeout: 30 * time.Second,
		HeartbeatEvery: 200 * time.Millisecond, ReconnectBackoff: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// waitRunStates 轮询到某 run 进入 wants 里的任一状态。
	// 两点是踩过的：一是轨迹必须按 run 分开记，共用一份会把两个 run 的历史串成一条
	// （排查时看着像同一个 run 反复返工）；二是只能等稳定态——claimed/preparing 这类
	// 中间态在 CI runner 上能在两次 50ms 采样之间就走完，等它会把时序抖动变成假失败。
	traces := map[string][]string{}
	waitRunStates := func(runID string, wants ...string) sqlc.Run {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			got, err := f.q.GetRun(context.Background(), sqlcGetRunParams(wsID, runID))
			if err == nil {
				tr := traces[runID]
				if len(tr) == 0 || tr[len(tr)-1] != got.State {
					traces[runID] = append(tr, got.State)
				}
				for _, w := range wants {
					if got.State == w {
						return got
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		row, _ := f.q.GetRun(context.Background(), sqlcGetRunParams(wsID, runID))
		t.Fatalf("run %s 未到 %v：实际 %q attempt=%d 轨迹=%v", runID, wants, row.State, row.Attempt, traces[runID])
		return row
	}

	mkRun := func() string {
		t.Helper()
		rr := f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": agentID})
		f.mustStatus(rr, http.StatusCreated)
		return rr.Data["id"].(string)
	}

	run1 := mkRun()
	first := waitRunStates(run1, "review")
	headSHA := deref(first.HeadSha)
	if headSHA == "" {
		t.Fatal("首轮应带回 head_sha")
	}
	// 首轮 prompt 不该有上下文段。
	if rounds := readPromptRounds(t, promptLog); len(rounds) != 1 || strings.Contains(rounds[0], "## 前次上下文") {
		t.Fatalf("首轮 prompt 不该带前次上下文: %q", rounds[0])
	}

	const reason = "首轮遗漏了跨店汇总，金额没有对平"
	r = f.call("POST", "/api/v1/runs/"+run1+"/review", user, wsID, map[string]any{
		"decision": "reject", "reason": reason, "expected_head_sha": headSHA,
		"requirements": []string{"补一条跨店汇总用例"},
	})
	f.mustStatus(r, http.StatusOK)
	// 打回后 run1 回队列；这里取消它，用同一 issue 上的第二个 run 验证继承
	//（同一 run 的返工 prompt 已在服务层用例覆盖）。
	r = f.call("POST", "/api/v1/runs/"+run1+"/cancel", user, wsID, map[string]any{"reason": "改由新 run 返工"})
	f.mustStatus(r, http.StatusOK)

	run2 := mkRun()
	// 等第二轮 prompt 落盘——这才是"新 run 起了并且带上了上下文"的信号。
	// 早先这里等 claimed，那个中间态可能在两次采样之间就走完，会把时序抖动变成假失败。
	rounds := waitPromptRounds(t, promptLog, 2, 60*time.Second)
	second := rounds[1]
	for _, want := range []string{"## 前次上下文", reason, headSHA, "补一条跨店汇总用例"} {
		if !strings.Contains(second, want) {
			t.Fatalf("二次 run 真送进 harness 的 prompt 缺 %q:\n%s", want, second)
		}
	}
	// 上下文版本也一起带上（人复盘时能看出继承自哪一版）。
	if !strings.Contains(second, "revision 1") {
		t.Fatalf("二次 prompt 未标 issue_context revision:\n%s", second)
	}
	// 二次 run 自己也要能走完（说明继承的是事实、没把 harness 卡住）。
	secondRun := waitRunStates(run2, "review")
	if deref(secondRun.HeadSha) == "" {
		t.Fatalf("二次 run 应带回自己的 head_sha: %+v", secondRun)
	}
	// MISON-40：两个 run 都到过终态（review），收尾前等 daemon 的工作副本回收落定
	// （回收是终态 ack 后的异步 git 操作，避免与 t.TempDir 清理抢同一个 .git 目录）。
	waitWorkcopyReclaimed(t, m22Work, m22Repo, run1, run2)
}

// readPromptRounds 按分隔标记切出每轮 harness 实际收到的 prompt。
func readPromptRounds(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []string
	for _, chunk := range strings.Split(string(raw), "=== PROMPT ===") {
		if c := strings.TrimSpace(strings.TrimPrefix(chunk, "\n")); c != "" {
			out = append(out, c)
		}
	}
	return out
}

func waitPromptRounds(t *testing.T, path string, want int, timeout time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if rounds := readPromptRounds(t, path); len(rounds) >= want {
			return rounds
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等了 %s 仍没拿到 %d 轮 prompt", timeout, want)
	return nil
}

func deref(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
