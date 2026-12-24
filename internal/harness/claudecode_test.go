package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 这些测试用一个本地假 CLI（脚本内容我们自己写）驱动适配器，全程离线、不需要真 Claude Code。

func writeFakeCLI(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-claude")
	src := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(src), 0o755); err != nil {
		t.Fatalf("写假 CLI 失败: %v", err)
	}
	return path
}

const fakeVersion = `case "$1" in
  --version) echo "0.0.0-test"; exit 0 ;;
esac
cat > /dev/null
printf '%s\n' "$@" > "$FAKE_ARGS_FILE"
`

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", p, err)
	}
	return string(b)
}

func TestDetectReportsMissingBinary(t *testing.T) {
	a := ClaudeCodeAdapter{ExecPath: filepath.Join(t.TempDir(), "not-installed")}
	caps, err := a.Detect(context.Background())
	if err == nil {
		t.Fatalf("二进制缺失时 Detect 应报错，实际 caps=%+v", caps)
	}
	if caps.SteerInFlight {
		t.Fatalf("失败路径不应带能力: %+v", caps)
	}
}

func TestDetectAdvertisesNegotiatedCapabilities(t *testing.T) {
	bin := writeFakeCLI(t, fakeVersion+`echo '{"type":"result","subtype":"success","result":"ok","session_id":"s"}'`)
	a := ClaudeCodeAdapter{ExecPath: bin}
	caps, err := a.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !caps.Resume || !caps.Interrupt || !caps.UsageSchema {
		t.Fatalf("resume/interrupt/usage 应可用: %+v", caps)
	}
	if caps.SteerInFlight {
		t.Fatalf("Claude Code headless 不支持运行中 steer，能力位必须为 false: %+v", caps)
	}
}

func TestRunParsesStreamUsageAndEvidence(t *testing.T) {
	bin := writeFakeCLI(t, fakeVersion+`
echo '{"type":"system","subtype":"init","session_id":"sess-1","model":"fake-1"}'
echo '{"type":"assistant","message":{"content":[{"type":"text","text":"先看代码"},{"type":"tool_use","name":"Bash"}]}}'
echo '{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}'
echo '{"type":"result","subtype":"success","is_error":false,"num_turns":2,"session_id":"sess-1","result":"完成：改动已提交","usage":{"input_tokens":120,"output_tokens":34,"cache_read_input_tokens":56}}'
`)
	argsFile := filepath.Join(t.TempDir(), "args")
	a := ClaudeCodeAdapter{ExecPath: bin}
	s, err := a.NewSession(context.Background())
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var kinds []string
	res, err := s.Run(context.Background(), LaunchSpec{
		Prompt:       "做点事",
		Model:        "fake-1",
		WorktreePath: t.TempDir(),
		WallTimeout:  30 * time.Second,
		IdleTimeout:  10 * time.Second,
		Env:          []string{"FAKE_ARGS_FILE=" + argsFile},
		OnEvent: func(ev StreamEvent) {
			kinds = append(kinds, ev.Kind)
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Summary != "完成：改动已提交" || res.SessionRef != "sess-1" {
		t.Fatalf("summary/session_ref 解析错: %+v", res)
	}
	if res.Usage.ModelIn != 120 || res.Usage.ModelOut != 34 || res.Usage.CacheRead != 56 {
		t.Fatalf("usage 解析错: %+v", res.Usage)
	}
	if !strings.HasPrefix(res.Evidence.LogHash, "sha256:") || len(res.Evidence.LogHash) != len("sha256:")+64 {
		t.Fatalf("log_hash 不是 sha256 摘要: %q", res.Evidence.LogHash)
	}
	got := readFile(t, argsFile)
	for _, want := range []string{"-p", "--output-format", "stream-json", "--verbose", "--model", "fake-1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("命令行缺少 %q，实际:\n%s", want, got)
		}
	}
	wantKinds := []string{"init", "assistant", "user", "result"}
	if strings.Join(kinds, ",") != strings.Join(wantKinds, ",") {
		t.Fatalf("转录事件序列不符: %v", kinds)
	}
}

func TestResumePassesSessionRef(t *testing.T) {
	bin := writeFakeCLI(t, fakeVersion+`
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-9","result":"返工完成","usage":{"input_tokens":1,"output_tokens":2}}'
`)
	argsFile := filepath.Join(t.TempDir(), "args")
	s, err := ClaudeCodeAdapter{ExecPath: bin}.NewSession(context.Background())
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	res, err := s.Resume(context.Background(), "sess-9", LaunchSpec{
		Prompt:      "继续",
		Env:         []string{"FAKE_ARGS_FILE=" + argsFile},
		WallTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.SessionRef != "sess-9" {
		t.Fatalf("session_ref: %+v", res)
	}
	if got := readFile(t, argsFile); !strings.Contains(got, "--resume\nsess-9\n") {
		t.Fatalf("resume 参数没传: %s", got)
	}
	if _, err := s.Resume(context.Background(), "  ", LaunchSpec{}); err == nil {
		t.Fatal("空 session ref 应报错")
	}
}

func TestSteerDegradesToFollowUpRun(t *testing.T) {
	// 能力协商：headless 无注入通道，路由层要拿到 accepted=false 后改走后续 run。
	s, err := ClaudeCodeAdapter{}.NewSession(context.Background())
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	accepted, reason := s.Steer(context.Background(), "inject-1", "再改一下")
	if accepted {
		t.Fatal("Claude Code 不应接受运行中 steer")
	}
	if strings.TrimSpace(reason) == "" {
		t.Fatal("降级要给出原因")
	}
}

func TestRunFailureClassification(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantReason string
	}{
		{
			name:       "result_error",
			body:       `echo '{"type":"result","subtype":"error_max_turns","is_error":true,"session_id":"s","result":"轮次用尽"}'`,
			wantReason: "harness_error_max_turns",
		},
		{
			name:       "missing_result",
			body:       `echo '{"type":"assistant","message":{"content":[{"type":"text","text":"半句话"}]}}'`,
			wantReason: "missing_result_event",
		},
		{
			name:       "nonzero_exit",
			body:       `echo 'boom' >&2; exit 3`,
			wantReason: "harness_exit_nonzero",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeFakeCLI(t, fakeVersion+tc.body+"\nexit 0\n")
			s, err := ClaudeCodeAdapter{ExecPath: bin}.NewSession(context.Background())
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			_, err = s.Run(context.Background(), LaunchSpec{
				Prompt:      "x",
				WallTimeout: 30 * time.Second,
				IdleTimeout: 10 * time.Second,
				Env:         []string{"FAKE_ARGS_FILE=" + filepath.Join(t.TempDir(), "args")},
			})
			if err == nil {
				t.Fatal("期望失败")
			}
			var f *Failure
			if !errors.As(err, &f) {
				t.Fatalf("错误应是 *Failure, 实际 %T: %v", err, err)
			}
			if f.Reason != tc.wantReason {
				t.Fatalf("reason=%q 期望 %q", f.Reason, tc.wantReason)
			}
			if f.Stage == "" {
				t.Fatal("失败要带 stage，供 run.failed 映射")
			}
		})
	}
}

func TestNonJSONLineKeptAsRaw(t *testing.T) {
	bin := writeFakeCLI(t, fakeVersion+`
echo 'banner: 不是 JSON 的一行'
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s","result":"ok"}'
`)
	s, _ := ClaudeCodeAdapter{ExecPath: bin}.NewSession(context.Background())
	var raw StreamEvent
	res, err := s.Run(context.Background(), LaunchSpec{
		Prompt:      "x",
		WallTimeout: 30 * time.Second,
		Env:         []string{"FAKE_ARGS_FILE=" + filepath.Join(t.TempDir(), "args")},
		OnEvent: func(ev StreamEvent) {
			if ev.Kind == "raw" {
				raw = ev
			}
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !json.Valid(raw.Raw) && raw.Text != "banner: 不是 JSON 的一行" {
		t.Fatalf("非 JSON 行应原样进 raw 事件: %+v", raw)
	}
	if res.Summary != "ok" {
		t.Fatalf("summary: %+v", res)
	}
}
