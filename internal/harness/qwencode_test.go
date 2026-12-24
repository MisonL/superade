package harness

// MISON-31：qwen-code 适配契约测试。全部用本地假 CLI（脚本自写）驱动，
// 事件形态按 Qwen Code 0.30.0 实测的 stream-json 结构钉死，离线可跑。

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQwenDetectReportsMissingBinary(t *testing.T) {
	a := QwenCodeAdapter{ExecPath: filepath.Join(t.TempDir(), "not-installed")}
	caps, err := a.Detect(context.Background())
	if err == nil {
		t.Fatalf("二进制缺失时 Detect 应报错，实际 caps=%+v", caps)
	}
	if caps.SteerInFlight || caps.Resume {
		t.Fatalf("失败路径不应带能力: %+v", caps)
	}
}

func TestQwenDetectAdvertisesNegotiatedCapabilities(t *testing.T) {
	bin := writeFakeCLI(t, fakeVersion)
	a := QwenCodeAdapter{ExecPath: bin}
	caps, err := a.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !caps.Resume || !caps.Interrupt || !caps.UsageSchema {
		t.Fatalf("resume/interrupt/usage 应可用: %+v", caps)
	}
	// 能力协商（ADR-018 §6）：无头模式无运行中注入通道，steer 必须声明为 false，
	// 服务端据此把 steer 降级为后续 run（可观测降级，不静默）。
	if caps.SteerInFlight {
		t.Fatalf("qwen-code headless 不应声明 steer_in_flight: %+v", caps)
	}
	if !caps.ModelSelect {
		t.Fatal("qwen 支持 -m 模型选择")
	}
}

func TestQwenSteerDegradesToFollowUpRun(t *testing.T) {
	s, err := QwenCodeAdapter{}.NewSession(context.Background())
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	accepted, reason := s.Steer(context.Background(), "inject-1", "再改一下")
	if accepted {
		t.Fatal("qwen-code 无头模式不应接受运行中 steer")
	}
	if strings.TrimSpace(reason) == "" {
		t.Fatal("降级要给出可见原因")
	}
}

func TestQwenRunParsesStreamUsageAndEvidence(t *testing.T) {
	// 事件按 0.30.0 实形态：init / assistant / user(tool_result) / result(usage+num_turns)。
	bin := writeFakeCLI(t, fakeVersion+`
echo '{"type":"system","subtype":"init","uuid":"u1","session_id":"qsess-1","model":"qwen3-coder","tools":["read_file"],"mcp_servers":[]}'
echo '{"type":"assistant","uuid":"u2","session_id":"qsess-1","message":{"role":"assistant","model":"qwen3-coder","content":[{"type":"text","text":"先看代码"},{"type":"tool_use","name":"run_shell_command"}],"usage":{"input_tokens":40,"output_tokens":8}}}'
echo '{"type":"user","uuid":"u3","session_id":"qsess-1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}'
echo '{"type":"result","subtype":"success","uuid":"u4","session_id":"qsess-1","is_error":false,"terminal_reason":"completed","num_turns":2,"result":"完成：改动已提交","usage":{"input_tokens":120,"output_tokens":34,"cache_read_input_tokens":56},"permission_denials":[]}'
`)
	argsFile := filepath.Join(t.TempDir(), "args")
	s, err := QwenCodeAdapter{ExecPath: bin}.NewSession(context.Background())
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var kinds []string
	res, err := s.Run(context.Background(), LaunchSpec{
		Prompt:       "做点事",
		Model:        "qwen3-coder",
		WorktreePath: t.TempDir(),
		WallTimeout:  30 * time.Second,
		IdleTimeout:  10 * time.Second,
		Env:          []string{"FAKE_ARGS_FILE=" + argsFile},
		OnEvent:      func(ev StreamEvent) { kinds = append(kinds, ev.Kind) },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Summary != "完成：改动已提交" || res.SessionRef != "qsess-1" {
		t.Fatalf("summary/session_ref 解析错: %+v", res)
	}
	if res.Usage.ModelIn != 120 || res.Usage.ModelOut != 34 || res.Usage.CacheRead != 56 {
		t.Fatalf("usage 解析错: %+v", res.Usage)
	}
	if !strings.HasPrefix(res.Evidence.LogHash, "sha256:") || len(res.Evidence.LogHash) != len("sha256:")+64 {
		t.Fatalf("log_hash 不是 sha256 摘要: %q", res.Evidence.LogHash)
	}
	got := readFile(t, argsFile)
	for _, want := range []string{"--output-format", "stream-json", "--model", "qwen3-coder"} {
		if !strings.Contains(got, want) {
			t.Fatalf("命令行缺少 %q，实际:\n%s", want, got)
		}
	}
	// 提示词只走 stdin：-p 在其新版 CLI 已标 deprecated，且 argv 会进 ps 可见。
	for _, line := range strings.Split(got, "\n") {
		if strings.TrimSpace(line) == "-p" || strings.TrimSpace(line) == "claude" {
			t.Fatalf("不应传 -p 或以 argv 携带提示词: %s", got)
		}
	}
	wantKinds := []string{"init", "assistant", "user", "result"}
	if strings.Join(kinds, ",") != strings.Join(wantKinds, ",") {
		t.Fatalf("转录事件序列不符: %v", kinds)
	}
}

func TestQwenResumePassesSessionRef(t *testing.T) {
	bin := writeFakeCLI(t, fakeVersion+`
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"qsess-9","result":"返工完成","usage":{"input_tokens":1,"output_tokens":2}}'
`)
	argsFile := filepath.Join(t.TempDir(), "args")
	s, err := QwenCodeAdapter{ExecPath: bin}.NewSession(context.Background())
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	res, err := s.Resume(context.Background(), "qsess-9", LaunchSpec{
		Prompt:      "继续",
		Env:         []string{"FAKE_ARGS_FILE=" + argsFile},
		WallTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res.SessionRef != "qsess-9" {
		t.Fatalf("session_ref: %+v", res)
	}
	if got := readFile(t, argsFile); !strings.Contains(got, "--resume\nqsess-9\n") {
		t.Fatalf("resume 参数没传: %s", got)
	}
	// 空 ref 必须报错：qwen --resume 传空值会落进会话选择器的交互模式（真机实测）。
	if _, err := s.Resume(context.Background(), "  ", LaunchSpec{}); err == nil {
		t.Fatal("空 session ref 应报错")
	}
}

func TestQwenRunFailureClassification(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		wantReason  string
		wantMsgPart string
	}{
		{
			// result 错误事件带 error.message（如未配 key 的 401），失败分类要按
			// subtype 定 reason、正文取 error.message，让简报可见根因。
			name:        "result_error_with_message",
			body:        `echo '{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":"s","terminal_reason":"api_error","error":{"message":"No auth type is selected"},"usage":{"input_tokens":0,"output_tokens":0}}'`,
			wantReason:  "harness_error_during_execution",
			wantMsgPart: "No auth type is selected",
		},
		{
			name:       "result_error_no_message",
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
			s, err := QwenCodeAdapter{ExecPath: bin}.NewSession(context.Background())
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
			if tc.wantMsgPart != "" && !strings.Contains(f.Message, tc.wantMsgPart) {
				t.Fatalf("message=%q 应含 %q", f.Message, tc.wantMsgPart)
			}
			if f.Stage == "" {
				t.Fatal("失败要带 stage，供 run.failed 映射")
			}
		})
	}
}

func TestQwenNonJSONLineKeptAsRaw(t *testing.T) {
	bin := writeFakeCLI(t, fakeVersion+`
echo 'banner: 不是 JSON 的一行'
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s","result":"ok"}'
`)
	s, _ := QwenCodeAdapter{ExecPath: bin}.NewSession(context.Background())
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
	if raw.Text != "banner: 不是 JSON 的一行" {
		t.Fatalf("非 JSON 行应原样进 raw 事件: %+v", raw)
	}
	if res.Summary != "ok" {
		t.Fatalf("summary: %+v", res)
	}
}
