package handler_test

// MISON-41 端到端验收（需真实 PostgreSQL）：真实 handler + WS hub + daemon 客户端 +
// 假 harness CLI（脚本自写、离线可跑），覆盖 issue 的三条验收：
//  1. 取消一个真在跑的 harness 进程：子进程树确实退出、终态 cancelled、取消来源与
//     信号链在服务端与回放里都能看见；
//  2. 取消与 run.done 的竞态以先到者为准、重放不产生二次终态；
//  3. 超限输出按有界分块上报并留截断标记，log_hash 语义不被破坏。
// 另加：掉线期间的取消在重连后补投。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/superade/superade/internal/daemon"
	"github.com/superade/superade/internal/daemon/protocol"
	"github.com/superade/superade/internal/harness"
	"github.com/superade/superade/internal/store/sqlc"
)

// waitRunState 轮询 run 状态到期望值集合之一（终态判定不用单点取样：并发落库有先后）。
// 超时把转录事件一起带出来：卡住时能直接看见"事件到没到服务端"，不用重跑猜。
func waitRunState(t *testing.T, f *fixture, wsID, runID string, want ...string) sqlc.Run {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last sqlc.Run
	var lastErr error
	for time.Now().Before(deadline) {
		last, lastErr = f.q.GetRun(context.Background(), sqlcGetRunParams(wsID, runID))
		if lastErr == nil {
			for _, w := range want {
				if last.State == w {
					return last
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	evs, _ := f.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{
		WorkspaceID: wsID, RunID: runID, Limit: 50, Offset: 0,
	})
	kinds := make([]string, 0, len(evs))
	for _, e := range evs {
		kinds = append(kinds, fmt.Sprintf("%d:%s", e.Seq, e.Kind))
	}
	states := strings.Join(want, "|")
	t.Fatalf("等 run %s 落到 %s 超时，当前 %q（last_error=%v, read_err=%v, events=%v）",
		runID, states, last.State, last.LastErrorCode, lastErr, kinds)
	return last
}

// waitPidsGone 断言给定 pid 在有界窗口内全部消失（ESRCH）。
// 不用单点取样：SIGKILL 之后到被回收之间是僵尸期，kill(pid,0) 仍会成功。
func waitPidsGone(t *testing.T, pids []int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for _, pid := range pids {
		for {
			err := syscall.Kill(pid, 0)
			if err != nil && errors.Is(err, syscall.ESRCH) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("pid %d 在 %s 内未消失（进程树没被收干净）", pid, timeout)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// waitRunEventKind 轮询到某类 run_event 落库并返回它的 payload。
// 用于"状态在意图成立时就落了、要等的是 daemon 回执"的场合（如 interrupted）。
func waitRunEventKind(t *testing.T, f *fixture, wsID, runID, kind string) json.RawMessage {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		evs, err := f.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{
			WorkspaceID: wsID, RunID: runID, Limit: 500, Offset: 0,
		})
		if err == nil {
			var hit json.RawMessage
			for _, e := range evs {
				if e.Kind == kind {
					hit = e.Payload
				}
			}
			if hit != nil {
				return hit
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等 run %s 的 %s 事件超时", runID, kind)
	return nil
}

func readPids(t *testing.T, path string, want int, timeout time.Duration) []int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			var pids []int
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				var pid int
				if _, err := fmt.Sscanf(line, "%d", &pid); err != nil {
					t.Fatalf("解析 pid %q: %v", line, err)
				}
				pids = append(pids, pid)
			}
			if len(pids) >= want {
				return pids
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("等不到 %s 里的 %d 个 pid", path, want)
	return nil
}

// writeStubbornHarness 造一个"忽略 SIGINT、自己再拉一个同组子进程"的假 harness：
// 用来验收集进程真的按 SIGINT→SIGTERM→SIGKILL 升级，而不是发个信号就算完。
func writeStubbornHarness(t *testing.T, pidFile string) string {
	t.Helper()
	script := `#!/bin/sh
case "$1" in
  --version) echo 0.0.0-fake; exit 0 ;;
esac
cat > /dev/null
trap '' INT
echo $$ >> "` + pidFile + `"
sleep 120 &
echo $! >> "` + pidFile + `"
echo '{"type":"system","subtype":"init","session_id":"sess-cancel","model":"fake-1"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"开始改动"}]}}'
wait
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-cancel","result":"不该跑到这里"}'
`
	bin := filepath.Join(t.TempDir(), "fake-stubborn")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake harness: %v", err)
	}
	return bin
}

func startDaemon(t *testing.T, f *fixture, wsURL, token, wsID, runtimeName, bin, workdir string) (*daemon.Client, context.CancelFunc) {
	t.Helper()
	return startDaemonOpts(t, f, wsURL, token, wsID, runtimeName, daemonOpts{ExecPath: bin, Workdir: workdir})
}

// daemonOpts 只暴露本组用例需要的差异：是否给仓库与测试命令（决定 run.done 的证据
// 能否核验通过 → review），以及收进程每一级信号的宽限期。
type daemonOpts struct {
	ExecPath  string
	Workdir   string
	RepoDir   string
	TestCmd   string
	StopGrace time.Duration
}

func startDaemonOpts(t *testing.T, f *fixture, wsURL, token, wsID, runtimeName string, o daemonOpts) (*daemon.Client, context.CancelFunc) {
	t.Helper()
	grace := o.StopGrace
	if grace <= 0 {
		grace = 200 * time.Millisecond
	}
	client, err := daemon.New(daemon.Config{
		ServerURL: wsURL, Token: token, WorkspaceID: wsID,
		RuntimeName: runtimeName, Slots: 1,
		Adapter:          harness.ClaudeCodeAdapter{ExecPath: o.ExecPath},
		Workdir:          o.Workdir,
		RepoDir:          o.RepoDir,
		TestCmd:          o.TestCmd,
		IdleTimeout:      30 * time.Second,
		WallTimeout:      60 * time.Second,
		StopGrace:        grace,
		HeartbeatEvery:   200 * time.Millisecond,
		ReconnectBackoff: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = client.Run(ctx) }()
	t.Cleanup(cancel)
	return client, cancel
}

func TestMison41CancelRunningHarnessE2E(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("owner@corp.cn", "cancel-e2e")
	agentID := f.seedAgent(wsID, "Ada")
	agentTok := agentToken(t, f, user, wsID, agentID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "取消在跑的 run", "description": "服务端下发 run.cancel", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{
		"issue_id": issID, "agent_id": agentID,
	})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)

	pidFile := filepath.Join(t.TempDir(), "pids")
	wsURL := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/v1/daemon/ws"
	startDaemon(t, f, wsURL, agentTok, wsID, "rt-cancel", writeStubbornHarness(t, pidFile), t.TempDir())

	// 等 run 真跑起来（working）且假 harness 把它自己和一个子进程都登记了。
	waitRunState(t, f, wsID, runID, "working")
	pids := readPids(t, pidFile, 2, 10*time.Second)
	if len(pids) < 2 {
		t.Fatalf("应至少记录 harness 与其子进程两个 pid: %v", pids)
	}

	// 服务端主动下发取消（人点的，来源 user）。
	r = f.call("POST", "/api/v1/runs/"+runID+"/cancel", user, wsID, map[string]any{"reason": "用户点了取消"})
	f.mustStatus(r, http.StatusOK)
	if st, _ := r.Data["state"].(string); st != "cancelling" {
		t.Fatalf("占用态取消应先落 cancelling，实际 %q", st)
	}
	run := waitRunState(t, f, wsID, runID, "cancelled")
	if run.EndedAt == nil {
		t.Fatal("cancelled 终态应落 ended_at")
	}

	// 进程树真的没了（harness 本体 + 它拉起的 sleep，脚本会睡 120s，没杀掉就会一直在）。
	waitPidsGone(t, pids, 10*time.Second)

	// 租约已收（不留一个还能续租的代次给后来者）。
	lease, err := f.q.GetLease(context.Background(), runID)
	if err != nil {
		t.Fatalf("get lease: %v", err)
	}
	if lease.ExpiresAt.After(time.Now()) {
		t.Fatalf("取消终态后租约应已释放: expires_at=%s", lease.ExpiresAt)
	}

	// 转录流里有 cancel_requested / cancel_acked，且写明来源与信号链。
	evs, err := f.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{
		WorkspaceID: wsID, RunID: runID, Limit: 200, Offset: 0,
	})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	var requested, acked bool
	var ackPayload struct {
		Source     string `json:"source"`
		Escalation string `json:"escalation"`
		TreeGone   bool   `json:"tree_gone"`
	}
	for _, e := range evs {
		switch e.Kind {
		case "cancel_requested":
			requested = true
		case "cancel_acked":
			acked = true
			_ = json.Unmarshal(e.Payload, &ackPayload)
		}
	}
	if !requested || !acked {
		t.Fatalf("应落 cancel_requested/cancel_acked 两类留痕，实际 requested=%v acked=%v events=%d",
			requested, acked, len(evs))
	}
	if ackPayload.Source != "user" || !ackPayload.TreeGone {
		t.Fatalf("ack 留痕应写明来源 user 与已收干净: %+v", ackPayload)
	}
	if ackPayload.Escalation != "sigterm" {
		t.Fatalf("脚本忽略 SIGINT，escalation 应为 sigterm，实际 %q", ackPayload.Escalation)
	}

	// 事件脊柱里那条到 cancelled 的迁移带取消来源与收口结果（审计自证）。
	audits, err := f.q.ListRunAuditEvents(context.Background(), sqlc.ListRunAuditEventsParams{
		WorkspaceID: wsID, RunID: &runID, Limit: 500,
	})
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	cancelTransitions := 0
	sawSource := false
	for _, a := range audits {
		if a.Verb != "run.transition" {
			continue
		}
		var p struct {
			To               string `json:"to"`
			CancelSource     string `json:"cancel_source"`
			CancelEscalation string `json:"cancel_escalation"`
			CancelTreeGone   *bool  `json:"cancel_tree_gone"`
		}
		_ = json.Unmarshal(a.Payload, &p)
		if p.To != "cancelled" {
			continue
		}
		cancelTransitions++
		if p.CancelSource == "user" && p.CancelEscalation == "sigterm" && p.CancelTreeGone != nil && *p.CancelTreeGone {
			sawSource = true
		}
	}
	if cancelTransitions != 1 || !sawSource {
		t.Fatalf("到 cancelled 的迁移应恰好 1 条且写明来源/信号链，实际 %d 条 sawSource=%v", cancelTransitions, sawSource)
	}

	// 回放时间线看得见取消（来源 + 信号链 + 收口结果）。
	r = f.call("GET", "/api/v1/runs/"+runID+"/replay", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	var replay struct {
		State    string `json:"state"`
		Timeline []struct {
			Marker string `json:"marker"`
			Text   string `json:"text"`
		} `json:"timeline"`
	}
	if err := json.Unmarshal(mustData(t, r), &replay); err != nil {
		t.Fatalf("replay decode: %v", err)
	}
	markers := map[string]string{}
	for _, it := range replay.Timeline {
		if it.Marker != "" {
			markers[it.Marker] = it.Text
		}
	}
	for _, want := range []string{"cancel_requested", "cancel_ack", "cancel"} {
		if _, ok := markers[want]; !ok {
			t.Fatalf("回放应含 %s 标记，实际 %v", want, keysOf(markers))
		}
	}
	if !strings.Contains(markers["cancel_ack"], "sigterm") || !strings.Contains(markers["cancel_ack"], "user") {
		t.Fatalf("回放的 cancel_ack 应写明来源与信号链：%q", markers["cancel_ack"])
	}

	// 重复取消幂等：仍返回 cancelled，且不再产生第二条终态迁移。
	r = f.call("POST", "/api/v1/runs/"+runID+"/cancel", user, wsID, map[string]any{"reason": "再点一次"})
	f.mustStatus(r, http.StatusOK)
	if st, _ := r.Data["state"].(string); st != "cancelled" {
		t.Fatalf("重复取消应幂等返回 cancelled，实际 %q", st)
	}
	audits2, _ := f.q.ListRunAuditEvents(context.Background(), sqlc.ListRunAuditEventsParams{
		WorkspaceID: wsID, RunID: &runID, Limit: 500,
	})
	second := 0
	for _, a := range audits2 {
		var p struct {
			To string `json:"to"`
		}
		if a.Verb == "run.transition" && json.Unmarshal(a.Payload, &p) == nil && p.To == "cancelled" {
			second++
		}
	}
	if second != 1 {
		t.Fatalf("重放不应产生二次终态，实际 %d 条", second)
	}
}

func TestMison41OfflineCancelRedeliveredOnReconnect(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("owner@corp.cn", "cancel-offline")
	agentID := f.seedAgent(wsID, "Ada")
	agentTok := agentToken(t, f, user, wsID, agentID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "掉线期间的取消", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": agentID})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)

	// 先让 run 被"某个此刻并不在线的 runtime"认领（模拟认领后掉线）。
	ctx := context.Background()
	if _, err := f.q.UpsertRuntime(ctx, sqlc.UpsertRuntimeParams{
		ID: "rt-offline", WorkspaceID: wsID, Name: "rt-offline", Capabilities: []byte(`{"slots":1}`),
	}); err != nil {
		t.Fatalf("seed runtime: %v", err)
	}
	r = f.call("POST", "/api/v1/runs/"+runID+"/claim", user, wsID, map[string]any{"runtime_id": "rt-offline"})
	f.mustStatus(r, http.StatusOK)

	// daemon 不在线时取消：意图落库（cancelling），不外发。
	r = f.call("POST", "/api/v1/runs/"+runID+"/cancel", user, wsID, map[string]any{"reason": "离线也要取消"})
	f.mustStatus(r, http.StatusOK)
	if st, _ := r.Data["state"].(string); st != "cancelling" {
		t.Fatalf("离线取消应落 cancelling，实际 %q", st)
	}

	// 现在才连上 daemon：重连后服务端按同一 request_id 补投，回执把终态收口。
	pidFile := filepath.Join(t.TempDir(), "pids")
	wsURL := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/v1/daemon/ws"
	startDaemon(t, f, wsURL, agentTok, wsID, "rt-late", writeStubbornHarness(t, pidFile), t.TempDir())

	run := waitRunState(t, f, wsID, runID, "cancelled")
	if run.State != "cancelled" {
		t.Fatalf("补投后应落 cancelled，实际 %s", run.State)
	}
	if _, err := os.Stat(pidFile); err == nil {
		t.Fatal("该 run 从没在本 daemon 上起过 harness，不该有 pid 记录")
	}
	evs, _ := f.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{
		WorkspaceID: wsID, RunID: runID, Limit: 200, Offset: 0,
	})
	var ack struct {
		Escalation string `json:"escalation"`
		Source     string `json:"source"`
		TreeGone   bool   `json:"tree_gone"`
		RequestID  string `json:"request_id"`
	}
	saw := false
	for _, e := range evs {
		if e.Kind == "cancel_acked" {
			saw = true
			_ = json.Unmarshal(e.Payload, &ack)
		}
	}
	if !saw {
		t.Fatal("补投路径也应落 cancel_acked 留痕")
	}
	// 这个 daemon 从没跟过该 run：如实报 no_record（而不是假装收过进程）。
	if ack.Escalation != "no_record" || ack.Source != "user" || !ack.TreeGone || ack.RequestID == "" {
		t.Fatalf("补投回执字段不符: %+v", ack)
	}
}

func TestMison41OversizedOutputChunkedAndLogHashIntact(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("owner@corp.cn", "big-output")
	agentID := f.seedAgent(wsID, "Ada")
	agentTok := agentToken(t, f, user, wsID, agentID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "超限输出分段留痕", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": agentID})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)

	// 造一条远超单事件上限的转录行（含大量 <，检验 JSON 转义膨胀也被收进上限内）。
	dir := t.TempDir()
	huge := strings.Repeat("结果<b>标签</b>与中文输出", 30*1024) // ~ 数百 KB
	line1 := fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"%s"}]}}`, huge)
	line2 := `{"type":"result","subtype":"success","is_error":false,"session_id":"sess-big","result":"完成","usage":{"input_tokens":11,"output_tokens":22}}`
	if len(line1) <= protocol.MaxEventPayloadBytes {
		t.Fatalf("构造用例应超限，实际 %d 字节", len(line1))
	}
	bigFile := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(bigFile, []byte(line1+"\n"+line2+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$1" in
  --version) echo 0.0.0-fake; exit 0 ;;
esac
cat > /dev/null
cat "` + bigFile + `"
`
	bin := filepath.Join(dir, "fake-big")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	wsURL := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/v1/daemon/ws"
	// 带仓库与测试命令：让这条 run 的证据能正常核验到 review，
	// 证明"分块/截断"不干扰收尾与 log_hash 语义。
	startDaemonOpts(t, f, wsURL, agentTok, wsID, "rt-big", daemonOpts{
		ExecPath: bin, Workdir: t.TempDir(), RepoDir: gitRepo(t), TestCmd: "true",
	})
	run := waitRunState(t, f, wsID, runID, "review", "blocked", "failed")
	if run.State != "review" {
		evs, _ := f.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{
			WorkspaceID: wsID, RunID: runID, Limit: 20, Offset: 0,
		})
		t.Fatalf("超限输出不应影响 run 收尾，实际 %s（events=%d, last_error=%v）", run.State, len(evs), run.LastErrorCode)
	}

	// log_hash 仍等于全量原始输出的哈希：分块只是传输形态，证据链不被削弱。
	h := sha256.Sum256([]byte(line1 + "\n" + line2 + "\n"))
	wantLogHash := "sha256:" + hex.EncodeToString(h[:])
	var evidence struct {
		LogHash string `json:"log_hash"`
	}
	if err := json.Unmarshal(run.Evidence, &evidence); err != nil {
		t.Fatalf("evidence decode: %v (%s)", err, run.Evidence)
	}
	if evidence.LogHash != wantLogHash {
		t.Fatalf("log_hash 应是全量输出的哈希（分块不得改变证据链）\n got %s\nwant %s", evidence.LogHash, wantLogHash)
	}

	// 超限那条被分成多条带 chunk 头的事件；块数有界、截断有标记、原文哈希可核。
	evs, _ := f.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{
		WorkspaceID: wsID, RunID: runID, Limit: 200, Offset: 0,
	})
	var chunkCount, keptBytes int
	var sawTruncated, sawOriginalSmall bool
	fullWanted := func() string {
		s := sha256.Sum256([]byte(line1))
		return "sha256:" + hex.EncodeToString(s[:])
	}()
	for _, e := range evs {
		meta, ok := protocol.ChunkMetaOf(e.Payload)
		if !ok {
			if e.Kind == "assistant" && len(e.Payload) < protocol.MaxEventPayloadBytes && !strings.Contains(string(e.Payload), "chunked") {
				sawOriginalSmall = true
			}
			continue
		}
		if e.Kind != "assistant" {
			t.Fatalf("分块应沿用原事件 kind，实际 %s", e.Kind)
		}
		chunkCount++
		keptBytes += len(e.Payload)
		if meta.Truncated {
			sawTruncated = true
		}
		if meta.FullSHA256 != fullWanted {
			t.Fatalf("full_sha256 应是切块前全文哈希: got %s want %s", meta.FullSHA256, fullWanted)
		}
		if meta.TotalBytes != len(line1) || meta.Count > protocol.MaxEventChunks || meta.Index >= meta.Count {
			t.Fatalf("分块头越界或有界性不成立: %+v (line1=%d)", meta, len(line1))
		}
		if len(e.Payload) > protocol.MaxEventPayloadBytes {
			t.Fatalf("单块超过上限: %d", len(e.Payload))
		}
	}
	if chunkCount == 0 {
		t.Fatal("超限事件应落为分块事件")
	}
	if !sawTruncated {
		t.Fatalf("该用例应触发截断标记，实际块数 %d", chunkCount)
	}
	if keptBytes >= len(line1) {
		t.Fatalf("截断后落库字节(%d)应小于原文(%d)", keptBytes, len(line1))
	}
	if sawOriginalSmall {
		t.Fatal("超限那条不该再以整条小事件的形式落库")
	}

	// 回放能直接看出"这里被截了"。
	r = f.call("GET", "/api/v1/runs/"+runID+"/replay", user, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	var replay struct {
		OutputTruncated bool `json:"output_truncated"`
		Timeline        []struct {
			Marker    string `json:"marker"`
			Truncated bool   `json:"truncated"`
			Chunk     *struct {
				Index      int    `json:"index"`
				Count      int    `json:"count"`
				TotalBytes int    `json:"total_bytes"`
				KeptBytes  int    `json:"kept_bytes"`
				FullSHA256 string `json:"full_sha256"`
			} `json:"chunk"`
		} `json:"timeline"`
	}
	if err := json.Unmarshal(mustData(t, r), &replay); err != nil {
		t.Fatalf("replay decode: %v", err)
	}
	if !replay.OutputTruncated {
		t.Fatal("回放应报告本场存在被截断的超限输出")
	}
	truncatedNodes := 0
	for _, it := range replay.Timeline {
		if it.Marker == "truncated" && it.Truncated && it.Chunk != nil {
			truncatedNodes++
			if it.Chunk.FullSHA256 != fullWanted || it.Chunk.TotalBytes != len(line1) {
				t.Fatalf("回放节点的分块留痕不符: %+v", it.Chunk)
			}
		}
	}
	if truncatedNodes != chunkCount {
		t.Fatalf("回放应有 %d 个截断节点，实际 %d", chunkCount, truncatedNodes)
	}
}

func TestMison41InterruptRunningHarnessE2E(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("owner@corp.cn", "interrupt-e2e")
	agentID := f.seedAgent(wsID, "Ada")
	agentTok := agentToken(t, f, user, wsID, agentID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "打断在跑的 run", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{"issue_id": issID, "agent_id": agentID})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)

	pidFile := filepath.Join(t.TempDir(), "pids")
	wsURL := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/v1/daemon/ws"
	startDaemon(t, f, wsURL, agentTok, wsID, "rt-interrupt", writeInterruptibleHarness(t, pidFile), t.TempDir())
	waitRunState(t, f, wsID, runID, "working")
	pids := readPids(t, pidFile, 1, 10*time.Second)

	r = f.call("POST", "/api/v1/runs/"+runID+"/interrupt", user, wsID, map[string]any{"reason": "先看一眼再继续"})
	f.mustStatus(r, http.StatusOK)
	if st, _ := r.Data["state"].(string); st != "interrupted" {
		t.Fatalf("打断应落 interrupted（非终态），实际 %q", st)
	}
	// 执行体确实被 SIGINT 收掉（脚本会睡 60s，没收到信号就一直活着）。
	waitPidsGone(t, pids, 10*time.Second)

	run := waitRunState(t, f, wsID, runID, "interrupted")
	if run.EndedAt != nil {
		t.Fatal("interrupted 不是终态，不该落 ended_at")
	}
	// 状态在意图成立时就落 interrupted；要等的是 daemon 的 ack（执行体已停）。
	rawAck := waitRunEventKind(t, f, wsID, runID, "interrupt_acked")
	var ack struct {
		Escalation string `json:"escalation"`
		Source     string `json:"source"`
		TreeGone   bool   `json:"tree_gone"`
		SessionRef string `json:"session_ref"`
		RequestID  string `json:"request_id"`
	}
	if err := json.Unmarshal(rawAck, &ack); err != nil {
		t.Fatalf("interrupt_acked payload: %v", err)
	}
	if ack.Escalation != "sigint" || ack.Source != "user" || !ack.TreeGone {
		t.Fatalf("打断回执应写明 SIGINT 一级就收干净: %+v", ack)
	}
	if ack.SessionRef == "" || ack.RequestID == "" {
		t.Fatalf("打断 ack 应带回会话引用与 request_id（续跑与配平用）: %+v", ack)
	}
	// 打断后不再持有运行权：租约释放（否则一个挂起的 run 还占着 runtime）。
	if lease, err := f.q.GetLease(context.Background(), runID); err == nil {
		if lease.ExpiresAt.After(time.Now()) {
			t.Fatalf("打断 ack 后租约应释放: expires_at=%s", lease.ExpiresAt)
		}
	}

	// 挂起的 run 随后被取消收口：daemon 还记得这场 run 是它按 SIGINT 收掉的，
	// 复用同一结论（不重收一次、也不谎称没见过），终态落 cancelled。
	r = f.call("POST", "/api/v1/runs/"+runID+"/cancel", user, wsID, map[string]any{"reason": "不做了"})
	f.mustStatus(r, http.StatusOK)
	final := waitRunState(t, f, wsID, runID, "cancelled")
	if final.State != "cancelled" {
		t.Fatalf("挂起后取消应收口到 cancelled，实际 %s", final.State)
	}
	evs2 := waitRunEventKind(t, f, wsID, runID, "cancel_acked")
	var lastAck struct {
		Escalation string `json:"escalation"`
		TreeGone   bool   `json:"tree_gone"`
		Source     string `json:"source"`
	}
	if err := json.Unmarshal(evs2, &lastAck); err != nil {
		t.Fatalf("cancel_acked payload: %v", err)
	}
	if lastAck.Escalation != "sigint" || !lastAck.TreeGone || lastAck.Source != "user" {
		t.Fatalf("已挂起的 run 再取消：应复用该场 run 的收口结论（sigint/tree_gone），实际 %+v", lastAck)
	}
}

// writeInterruptibleHarness 造一个"响应 SIGINT 自己收尾"的假 harness：
// 用来验打断走的是第一级信号（软停），并把会话引用带回去供续跑。
func writeInterruptibleHarness(t *testing.T, pidFile string) string {
	t.Helper()
	script := `#!/bin/sh
case "$1" in
  --version) echo 0.0.0-fake; exit 0 ;;
esac
cat > /dev/null
echo $$ >> "` + pidFile + `"
sleep 60 &
child=$!
trap 'echo "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"session_id\":\"sess-int\",\"result\":\"已按 SIGINT 停下\"}"; kill $child 2>/dev/null; exit 0' INT
echo '{"type":"system","subtype":"init","session_id":"sess-int","model":"fake-1"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"正在改动"}]}}'
wait $child
`
	bin := filepath.Join(t.TempDir(), "fake-interruptible")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake harness: %v", err)
	}
	return bin
}

func mustData(t *testing.T, r envResp) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(r.Data)
	if err != nil {
		t.Fatalf("marshal data: %v", err)
	}
	return raw
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
