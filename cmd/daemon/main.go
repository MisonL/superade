package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/superade/superade/internal/daemon"
	"github.com/superade/superade/internal/harness"
	"github.com/superade/superade/internal/version"
)

// daemon 主程序（MISON-10）：连接 server 的 /api/v1/daemon/ws，注册本机 harness 能力，
// 认领 run 并按 registry 选型拉起 harness headless 进程（MISON-31：Claude Code / Qwen Code），
// 把转录事件/用量/结论写回服务端。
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
		harnessNm = flag.String("harness", "auto",
			"harness 名称：auto=按注册表优先级自动选型（claude-code → qwen-code）；显式名称=只用该 harness")
		claudeBin = flag.String("claude-bin", envOr("SUPERADE_CLAUDE_BIN", ""), "claude 可执行文件路径（默认走 PATH）")
		qwenBin   = flag.String("qwen-bin", envOr("SUPERADE_QWEN_BIN", ""), "qwen（Qwen Code）可执行文件路径（默认走 PATH）")
		idle      = flag.Duration("idle-timeout", 10*time.Minute, "无输出看门狗")
		wall      = flag.Duration("wall-timeout", 30*time.Minute, "整段运行上限")

		// MISON-12 OS 级最小隔离参数。
		egress = flag.String("egress-allow", envOr("SUPERADE_EGRESS_ALLOW", ""),
			"逗号分隔出网主机 allowlist（模型 API 域 + 所绑 VCS 域；空 = 不启用出网代理）")
		envAllow = flag.String("env-allow", envOr("SUPERADE_ENV_ALLOW", ""),
			"逗号分隔允许透传给 harness 的环境变量名（空 = 最小集 PATH/HOME/LANG/TZ...）")
		runUID = flag.Uint("run-uid", 0, "非 0 且本进程为 root 时，子进程以该 uid 降权运行")

		// MISON-40 工作副本回收参数。
		gcInterval = flag.Duration("gc-interval", durationOr("SUPERADE_GC_INTERVAL", 30*time.Minute),
			"工作副本孤儿巡检间隔（<0 关闭巡检；run 终态即时回收仍生效）")
		gcRetention = flag.Duration("gc-retention", durationOr("SUPERADE_GC_RETENTION", 24*time.Hour),
			"孤儿工作副本保留窗口（超过才收；<=0 租约过期即收）")
	)
	flag.Parse()
	if *token == "" {
		log.Println("daemon: 缺少 agent token（-token 或 SUPERADE_AGENT_TOKEN）")
		os.Exit(2)
	}

	// MISON-31：daemon 从 registry 取适配器；--harness auto 按优先级探测选型，
	// hello 上报全部可用 harness 及能力，run.prepare 点名后本机按名执行。
	reg := harness.StandardRegistry(*claudeBin, *qwenBin)
	var runUIDP *uint32
	if *runUID > 0 {
		u := uint32(*runUID)
		runUIDP = &u
	}
	client, err := daemon.New(daemon.Config{
		ServerURL: *serverURL, Token: *token, WorkspaceID: *workspace,
		RuntimeName: *rtName, Slots: *slots, HarnessName: *harnessNm, Registry: reg,
		Workdir: *workdir, RepoURL: *repoURL, Branch: *branch, TestCmd: *testCmd,
		IdleTimeout: *idle, WallTimeout: *wall, Log: log.Default(),
		EgressAllow: splitList(*egress), EnvAllow: splitList(*envAllow), RunUID: runUIDP,
		GCInterval: *gcInterval, GCRetention: *gcRetention,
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

// durationOr 读时长型环境变量（MISON-40：SUPERADE_GC_INTERVAL / SUPERADE_GC_RETENTION）；
// 非法值回退默认并打到 stderr，不静默吞。
func durationOr(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "daemon: 环境变量 %s=%q 不是合法时长（%v），用默认 %s\n", key, v, err, def)
		return def
	}
	return d
}

// splitList 解析逗号分隔清单（去空白、忽略空项）。
func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, strings.ToLower(t))
		}
	}
	return out
}
