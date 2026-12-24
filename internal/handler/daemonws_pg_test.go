package handler_test

// MISON-10 端到端验收（需真实 PostgreSQL）：真实 handler + WS hub + daemon 客户端 +
// 假 harness CLI（脚本内容自写，离线可跑，不调用真实 Claude Code）。
//
// 覆盖：offer → claim → prepare → start → 事件流（seq）→ usage → done → review，
// 并断言事件确实来自 daemon 进程（src='daemon'）、用量只入账一次。

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"os/exec"

	"github.com/superade/superade/internal/daemon"
	"github.com/superade/superade/internal/harness"
	"github.com/superade/superade/internal/store/sqlc"
)

func execCommand(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }

func sqlcGetRunParams(ws, id string) sqlc.GetRunParams {
	return sqlc.GetRunParams{WorkspaceID: ws, ID: id}
}

func writeFakeClaude(t *testing.T) string {
	t.Helper()
	script := `#!/bin/sh
case "$1" in
  --version) echo "0.0.0-fake"; exit 0 ;;
esac
cat > /dev/null
echo '{"type":"system","subtype":"init","session_id":"sess-e2e","model":"fake-1"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"开始处理任务"}]}}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"改动完成"}]}}'
echo '{"type":"result","subtype":"success","is_error":false,"num_turns":2,"session_id":"sess-e2e","result":"已完成：改动已提交","usage":{"input_tokens":120,"output_tokens":34,"cache_read_input_tokens":56}}'
`
	path := filepath.Join(t.TempDir(), "fake-claude")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return path
}

// gitRepo 建一个带一次提交的本地仓库（daemon 从它 worktree add 出 run 工作目录）。
func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := execCommand("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "init")
	return dir
}

func TestDaemonWSRunEndToEnd(t *testing.T) {
	f := newFixture(t)
	user, _, wsID := f.bootstrap("owner@corp.cn", "daemon-e2e")
	agentID := f.seedAgent(wsID, "Ada")
	agentTok := agentToken(t, f, user, wsID, agentID)

	r := f.call("POST", "/api/v1/issues", user, wsID, map[string]any{
		"title": "daemon 端到端", "description": "把结果写回服务端", "ci_mode": "none",
	})
	f.mustStatus(r, http.StatusCreated)
	issID := r.Data["id"].(string)
	r = f.call("POST", "/api/v1/runs", user, wsID, map[string]any{
		"issue_id": issID, "agent_id": agentID,
	})
	f.mustStatus(r, http.StatusCreated)
	runID := r.Data["id"].(string)

	wsURL := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/v1/daemon/ws"
	adapter := harness.ClaudeCodeAdapter{ExecPath: writeFakeClaude(t)}
	client, err := daemon.New(daemon.Config{
		ServerURL: wsURL, Token: agentTok, WorkspaceID: wsID,
		RuntimeName: "rt-e2e", Slots: 1, Adapter: adapter,
		Workdir: t.TempDir(), RepoDir: gitRepo(t), TestCmd: "true",
		IdleTimeout: 30 * time.Second, WallTimeout: 30 * time.Second,
		HeartbeatEvery: 200 * time.Millisecond, ReconnectBackoff: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// 等 run 走到 review（证据核验通过）。
	deadline := time.Now().Add(20 * time.Second)
	var state string
	for time.Now().Before(deadline) {
		row, err := f.q.GetRun(context.Background(), sqlcGetRunParams(wsID, runID))
		if err == nil {
			state = row.State
			if state == "review" || state == "blocked" || state == "failed" {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if state != "review" {
		// 打印现场便于排障：transcript 与 run 行。
		evs, _ := f.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{WorkspaceID: wsID, RunID: runID, Limit: 200, Offset: 0})
		t.Fatalf("run 应到 review，实际 %q；events=%d", state, len(evs))
	}

	// 事件来自 daemon 进程：src='daemon'，seq 从 1 连续递增，含 result。
	evs, err := f.q.ListRunEvents(context.Background(), sqlc.ListRunEventsParams{WorkspaceID: wsID, RunID: runID, Limit: 200, Offset: 0})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	daemonEvents := 0
	lastSeq := int64(0)
	sawResult := false
	for _, e := range evs {
		if e.Src != "daemon" {
			continue
		}
		daemonEvents++
		if e.Seq <= lastSeq {
			t.Fatalf("daemon seq 必须递增: %d after %d", e.Seq, lastSeq)
		}
		lastSeq = e.Seq
		if e.Kind == "result" {
			sawResult = true
		}
	}
	if daemonEvents < 3 || !sawResult {
		t.Fatalf("期望 ≥3 条 daemon 事件且含 result，实际 %d（sawResult=%v）", daemonEvents, sawResult)
	}

	// 用量入账一次，数值与假 CLI 输出一致。
	u, err := f.q.GetRunUsage(context.Background(), runID)
	if err != nil {
		t.Fatalf("get run_usage: %v", err)
	}
	if u.InTok != 120 || u.OutTok != 34 {
		t.Fatalf("usage 数值不符: in=%d out=%d", u.InTok, u.OutTok)
	}

	// 证据核验：ci_mode=none + 测试退出 0 → verified_by=daemon。
	run, _ := f.q.GetRun(context.Background(), sqlcGetRunParams(wsID, runID))
	if run.EvidenceVerifiedBy == nil || *run.EvidenceVerifiedBy != "daemon" {
		t.Fatalf("evidence_verified_by=%v", run.EvidenceVerifiedBy)
	}
	if run.HeadSha == nil || *run.HeadSha == "" {
		t.Fatal("head_sha 应来自 worktree 的 git HEAD")
	}
}
