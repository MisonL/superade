package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/superade/superade/internal/daemon"
	"github.com/superade/superade/internal/harness"
)

// MISON-15：`superade daemon start` 封装现 daemon 二进制的逻辑与参数
// （cmd/daemon 同一套 flag/env，复用 internal/daemon 客户端本身，不复制协议逻辑）。
// 前台运行、SIGINT/SIGTERM 停止；agent token 只从 SUPERADE_AGENT_TOKEN 环境变量读取，
// 不作为命令行参数（AGENTS §7：ps/shell 历史会明文留痕）。

func cmdDaemon(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "gc" {
		return cmdDaemonGC(args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "start" {
		return reportError(stdout, stderr, "json", invalidArgs("用法: superade daemon start|gc"))
	}
	return runDaemonStart(context.Background(), args[1:], stdout, stderr)
}

func runDaemonStart(parent context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daemon start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", "", "server 地址（http/https 自动转 /api/v1/daemon/ws 的 ws 地址；默认 env SUPERADE_SERVER_URL 或登录态）")
	workspace := fs.String("workspace", "", "workspace id（默认 env SUPERADE_WORKSPACE_ID 或登录态）")
	output := fs.String("output", "", "输出格式 json|text（默认 json）")
	runtimeName := fs.String("runtime", envOr("SUPERADE_RUNTIME_NAME", "local-daemon"), "runtime 名称")
	slots := fs.Int("slots", 1, "并发槽位")
	harnessNm := fs.String("harness", "auto",
		"harness 名称：auto=按注册表优先级自动选型（claude-code → qwen-code）；显式名称=只用该 harness")
	claudeBin := fs.String("claude-bin", envOr("SUPERADE_CLAUDE_BIN", ""), "claude 可执行文件路径（默认走 PATH）")
	qwenBin := fs.String("qwen-bin", envOr("SUPERADE_QWEN_BIN", ""), "qwen（Qwen Code）可执行文件路径（默认走 PATH）")
	workdir := fs.String("workdir", "", "run 工作目录根（默认系统临时目录）")
	repoURL := fs.String("repo", "", "仓库克隆地址（可选）")
	branch := fs.String("branch", "", "目标分支")
	testCmd := fs.String("test-cmd", envOr("SUPERADE_TEST_CMD", ""), "完成后执行的声明测试命令")
	idle := fs.Duration("idle-timeout", 10*time.Minute, "无输出看门狗")
	wall := fs.Duration("wall-timeout", 30*time.Minute, "整段运行上限")
	egress := fs.String("egress-allow", envOr("SUPERADE_EGRESS_ALLOW", ""), "逗号分隔出网主机 allowlist")
	envAllow := fs.String("env-allow", envOr("SUPERADE_ENV_ALLOW", ""), "逗号分隔允许透传的环境变量名")
	runUID := fs.Uint("run-uid", 0, "非 0 且本进程为 root 时，子进程以该 uid 降权运行")
	gcInterval := fs.Duration("gc-interval", durationOr("SUPERADE_GC_INTERVAL", 30*time.Minute),
		"工作副本孤儿巡检间隔（<0 关闭巡检；run 终态即时回收仍生效）")
	gcRetention := fs.Duration("gc-retention", durationOr("SUPERADE_GC_RETENTION", 24*time.Hour),
		"孤儿工作副本保留窗口（超过才收；<=0 租约过期即收）")

	pos, err := parseSet(fs, args)
	if err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return reportError(stdout, stderr, "json", invalidArgs("daemon start: "+err.Error()))
	}
	if len(pos) > 0 {
		return reportError(stdout, stderr, "json", invalidArgs("daemon start: 不接受位置参数: "+pos[0]))
	}
	t, terr := resolveTarget(*server, *workspace, *output)
	if terr != nil {
		return reportError(stdout, stderr, "json", terr)
	}
	token := os.Getenv("SUPERADE_AGENT_TOKEN")
	if token == "" {
		return reportError(stdout, stderr, t.Output, newCliError("missing_agent_token",
			"未设置 SUPERADE_AGENT_TOKEN",
			"先经 POST /api/v1/agents/{id}/tokens 签发 agent token，再 export SUPERADE_AGENT_TOKEN=... 重跑（不要把 token 写进命令行）",
			exitFailure))
	}
	wsURL, werr := daemonWSURL(t.Server)
	if werr != nil {
		return reportError(stdout, stderr, t.Output, werr)
	}
	// MISON-31：与 cmd/daemon 相同的 registry 装配（auto 按优先级探测选型）。
	reg := harness.StandardRegistry(*claudeBin, *qwenBin)
	var runUIDP *uint32
	if *runUID > 0 {
		u := uint32(*runUID)
		runUIDP = &u
	}
	client, derr := daemon.New(daemon.Config{
		ServerURL: wsURL, Token: token, WorkspaceID: t.Workspace,
		RuntimeName: *runtimeName, Slots: *slots, HarnessName: *harnessNm, Registry: reg,
		Workdir: *workdir, RepoURL: *repoURL, Branch: *branch, TestCmd: *testCmd,
		IdleTimeout: *idle, WallTimeout: *wall,
		Log:         log.New(stderr, "daemon: ", log.LstdFlags),
		EgressAllow: splitList(*egress), EnvAllow: splitList(*envAllow), RunUID: runUIDP,
		GCInterval: *gcInterval, GCRetention: *gcRetention,
	})
	if derr != nil {
		return reportError(stdout, stderr, t.Output,
			newCliError("daemon_config", derr.Error(), "按 --help 修正 daemon 参数", exitUsage))
	}
	notice := map[string]any{
		"ok": true, "event": "daemon_started", "server": wsURL,
		"runtime": *runtimeName, "slots": *slots, "harness": *harnessNm,
	}
	if t.Output == "json" {
		if e := writeJSON(stdout, notice); e != nil {
			return reportError(stdout, stderr, t.Output, e)
		}
	} else {
		fmt.Fprintf(stderr, "daemon: 连接 %s（runtime=%s slots=%d harness=%s）\n",
			wsURL, *runtimeName, *slots, *harnessNm)
	}
	// 与 cmd/daemon 相同的停止语义：SIGINT/SIGTERM 取消运行上下文；
	// 测试传入自己的 ctx，不发信号也能通过 cancel 收尾。
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if rerr := client.Run(ctx); rerr != nil && ctx.Err() == nil {
		return reportError(stdout, stderr, t.Output,
			newCliError("daemon_run_failed", rerr.Error(), "superade doctor 查 server/runtime 状态后重试", exitFailure))
	}
	if t.Output == "json" {
		_ = writeJSON(stdout, map[string]any{"ok": true, "event": "daemon_stopped"})
	}
	return exitOK
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// durationOr 读时长型环境变量（MISON-40：SUPERADE_GC_INTERVAL / SUPERADE_GC_RETENTION）。
// 写了非法值时回退默认并打到 stderr——不静默吞。
func durationOr(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "superade: 环境变量 %s=%q 不是合法时长（%v），用默认 %s\n", key, v, err, def)
		return def
	}
	return d
}

// splitList 解析逗号分隔清单（与 cmd/daemon 口径一致：去空白、小写、忽略空项）。
func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, strings.ToLower(t))
		}
	}
	return out
}

// daemonWSURL 把 server 基址换算成 daemon WS 端点：
// ws/wss 原样接受；http/https 换 schema 并挂 /api/v1/daemon/ws。
func daemonWSURL(base string) (string, *cliError) {
	if strings.HasPrefix(base, "ws://") || strings.HasPrefix(base, "wss://") {
		return base, nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", invalidArgs("server 地址无法解析: " + base)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", invalidArgs("server 地址协议需为 http(s) 或 ws(s): " + base)
	}
	if !strings.HasSuffix(u.Path, "/api/v1/daemon/ws") {
		u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/daemon/ws"
	}
	return u.String(), nil
}
