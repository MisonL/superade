package harness

// 真实 Qwen Code headless run 的证据测试（默认跳过；需要本机已登录的 qwen CLI）。
// 运行：SUPERADE_LIVE_QWEN=1 SUPERADE_QWEN_MODEL=qwen-turbo go test ./internal/harness -run TestLiveQwenHeadless -v
// 与 claude live 同口径：空临时目录里跑一句极短提示，成本极小；断言 result 与 usage。

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestLiveQwenHeadless(t *testing.T) {
	if os.Getenv("SUPERADE_LIVE_QWEN") != "1" {
		t.Skip("SUPERADE_LIVE_QWEN=1 未设置；跳过真实 Qwen Code 运行")
	}
	bin := os.Getenv("SUPERADE_QWEN_BIN")
	if bin == "" {
		if _, err := exec.LookPath("qwen"); err != nil {
			t.Skip("本机没有 qwen 二进制；跳过 live 测试")
		}
	}
	a := QwenCodeAdapter{ExecPath: bin}
	ctx := context.Background()
	caps, err := a.Detect(ctx)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if caps.SteerInFlight {
		t.Fatal("无头模式不应声明 steer_in_flight")
	}
	s, err := a.NewSession(ctx)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var events []StreamEvent
	res, err := s.Run(ctx, LaunchSpec{
		WorktreePath: t.TempDir(),
		Prompt:       "请只回复四个字：任务完成",
		Model:        os.Getenv("SUPERADE_QWEN_MODEL"),
		IdleTimeout:  60 * time.Second,
		WallTimeout:  120 * time.Second,
		OnEvent:      func(ev StreamEvent) { events = append(events, ev) },
	})
	if err != nil {
		var f *Failure
		if errors.As(err, &f) {
			t.Fatalf("live run 失败: stage=%s reason=%s msg=%s", f.Stage, f.Reason, f.Message)
		}
		t.Fatalf("live run 失败: %v", err)
	}
	t.Logf("summary=%q session_ref=%q usage(in=%d out=%d cache_read=%d) events=%d log_hash=%s",
		res.Summary, res.SessionRef, res.Usage.ModelIn, res.Usage.ModelOut, res.Usage.CacheRead,
		len(events), res.Evidence.LogHash)
	if res.Summary == "" {
		t.Fatal("真实 run 应产出 result 摘要")
	}
	if res.SessionRef == "" {
		t.Fatal("真实 run 应产出 session_id")
	}
	if res.Usage.ModelIn <= 0 || res.Usage.ModelOut <= 0 {
		t.Fatalf("真实 run 应产出 usage: %+v", res.Usage)
	}
}
