package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/superade/superade/internal/daemon"
	"github.com/superade/superade/internal/harness"
	"github.com/superade/superade/internal/version"
)

// daemon 主程序（MISON-10）：连接 server 的 /api/v1/daemon/ws，注册本机 harness 能力，
// 认领 run 并拉起 Claude Code headless 进程，把转录事件/用量/结论写回服务端。
func main() {
	var (
		serverURL = flag.String("server", envOr("SUPERADE_SERVER_URL", "ws://127.0.0.1:8080/api/v1/daemon/ws"), "server WS 地址")
		token     = flag.String("token", envOr("SUPERADE_AGENT_TOKEN", ""), "agent token（也可用 SUPERADE_AGENT_TOKEN）")
		workspace = flag.String("workspace", envOr("SUPERADE_WORKSPACE_ID", ""), "workspace id")
		rtName    = flag.String("runtime", envOr("SUPERADE_RUNTIME_NAME", "local-daemon"), "runtime 名称")
		slots     = flag.Int("slots", 1, "并发槽位")
		workdir   = flag.String("workdir", "", "run 工作目录根（默认系统临时目录）")
		repoURL   = flag.String("repo", "", "仓库克隆地址（可选；MISON-11 接管 workspace_unit 生命周期）")
		branch    = flag.String("branch", "", "目标分支")
		testCmd   = flag.String("test-cmd", envOr("SUPERADE_TEST_CMD", ""), "完成后在工作目录执行的声明测试命令")
		harnessNm = flag.String("harness", "claude-code", "harness 名称")
		claudeBin = flag.String("claude-bin", envOr("SUPERADE_CLAUDE_BIN", ""), "claude 可执行文件路径（默认走 PATH）")
		idle      = flag.Duration("idle-timeout", 10*time.Minute, "无输出看门狗")
		wall      = flag.Duration("wall-timeout", 30*time.Minute, "整段运行上限")
	)
	flag.Parse()
	if *token == "" {
		log.Println("daemon: 缺少 agent token（-token 或 SUPERADE_AGENT_TOKEN）")
		os.Exit(2)
	}

	adapter := harness.ClaudeCodeAdapter{ExecPath: *claudeBin}
	client, err := daemon.New(daemon.Config{
		ServerURL: *serverURL, Token: *token, WorkspaceID: *workspace,
		RuntimeName: *rtName, Slots: *slots, HarnessName: *harnessNm, Adapter: adapter,
		Workdir: *workdir, RepoURL: *repoURL, Branch: *branch, TestCmd: *testCmd,
		IdleTimeout: *idle, WallTimeout: *wall, Log: log.Default(),
	})
	if err != nil {
		log.Fatalf("daemon: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	log.Printf("superade-daemon %s → %s（runtime=%s slots=%d harness=%s）",
		version.Get().String(), *serverURL, *rtName, *slots, *harnessNm)
	if err := client.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatalf("daemon: %v", err)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
