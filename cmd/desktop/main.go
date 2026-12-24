// superade-desktop（MISON-34）：MyGo 桌面开箱入口。
//
// 子命令：
//
//	run     拉起并监管本机 server 与 embedded daemon；WebView 可用则开原生
//	        窗口承载 Web UI，不可用自动降级系统默认浏览器（--frontend 可显式）。
//	        前台运行：Ctrl-C / SIGTERM 优雅停掉全部子进程后退出。
//	doctor  桌面自检：配套二进制/端口健康/进程态/数据库/WebView 可用性/前端
//	        决策，--output json（默认）。
//	version 构建版本。
//
// 默认构建即含全部编排与降级逻辑（纯 Go）；原生窗口需 `-tags superade_mygo`
// 构建（make desktop，Go >= 1.27），行为差异只在 WebView 探测结果。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/superade/superade/internal/desktop"
	"github.com/superade/superade/internal/version"
)

func main() {
	os.Exit(runMain(context.Background(), os.Args[1:], impl{
		resolve: desktop.Resolve,
		newOrch: func(o desktop.Options, deps desktop.Deps) orchestratorAPI {
			return desktop.NewOrchestrator(o, deps)
		},
		doctor: desktop.RunDoctor,
		openBrowser: func(ctx context.Context, uri string) error {
			return desktop.OpenInSystemBrowser(ctx, runtime.GOOS, uri, nil, nil)
		},
		stdout: os.Stdout,
		stderr: os.Stderr,
	}))
}

// orchestratorAPI 是 cmd 层对编排器的依赖面（测试注 fake）。
type orchestratorAPI interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Decide() (desktop.Decision, error)
	Shell() desktop.Shell
	UIURL() string
	States() []desktop.ProcState
}

type impl struct {
	resolve     func(env desktop.Env, f desktop.Flags, d desktop.ResolveDeps) (desktop.Options, error)
	newOrch     func(o desktop.Options, deps desktop.Deps) orchestratorAPI
	doctor      func(ctx context.Context, o desktop.Options, d desktop.DoctorDeps) desktop.DoctorReport
	openBrowser func(ctx context.Context, uri string) error
	stdout      io.Writer
	stderr      io.Writer
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: superade-desktop <command> [flags]

commands:
  run     拉起本机 server + embedded daemon，WebView/浏览器承载 Web UI（前台）
  doctor  桌面自检（--output json|text，默认 json）
  version 构建版本

run 常用 flags:
  --frontend auto|webview|browser   承载方式（默认 auto：WebView 可用走窗口，否则降级浏览器）
  --ui-url <url>                    Web UI 地址（默认 http://127.0.0.1:3000）
  --data-dir <dir>                  数据目录（默认 ~/.superade/desktop）
  --server-bin / --daemon-bin       配套二进制（默认取同目录兄弟件或 PATH）
  --skip-daemon                     不启动 embedded daemon
`)
}

func runMain(ctx context.Context, args []string, in impl) int {
	if len(args) == 0 {
		usage(in.stderr)
		return exitUsage
	}
	switch args[0] {
	case "run":
		return cmdRun(ctx, args[1:], in)
	case "doctor":
		return cmdDoctor(ctx, args[1:], in)
	case "version":
		info := version.Get()
		fmt.Fprintln(in.stdout, "superade-desktop "+info.String())
		return exitOK
	case "help", "-h", "--help":
		usage(in.stdout)
		return exitOK
	default:
		fmt.Fprintf(in.stderr, "unknown command: %s\n", args[0])
		usage(in.stderr)
		return exitUsage
	}
}

const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

func cmdRun(ctx context.Context, args []string, in impl) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(in.stderr)
	frontend := fs.String("frontend", "", "auto|webview|browser（默认 auto，或 SUPERADE_DESKTOP_FRONTEND）")
	uiURL := fs.String("ui-url", "", "Web UI 地址（默认 http://127.0.0.1:3000，或 SUPERADE_DESKTOP_UI_URL）")
	dataDir := fs.String("data-dir", "", "数据目录（默认 ~/.superade/desktop，或 SUPERADE_DESKTOP_DATA_DIR）")
	serverBin := fs.String("server-bin", "", "server 可执行文件路径")
	daemonBin := fs.String("daemon-bin", "", "daemon 可执行文件路径")
	skipDaemon := fs.Bool("skip-daemon", false, "不启动 embedded daemon")
	err := fs.Parse(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		fmt.Fprintf(in.stderr, "run: %v\n", err)
		return exitUsage
	}
	pos := fs.Args()
	if len(pos) > 0 {
		fmt.Fprintf(in.stderr, "run: 不接受位置参数: %s\n", pos[0])
		return exitUsage
	}

	opts, err := in.resolve(desktop.OSEnv{}, desktop.Flags{
		Frontend:   *frontend,
		UIURL:      *uiURL,
		DataDir:    *dataDir,
		ServerBin:  *serverBin,
		DaemonBin:  *daemonBin,
		SkipDaemon: *skipDaemon,
	}, desktop.DefaultResolveDeps())
	if err != nil {
		fmt.Fprintf(in.stderr, "配置解析失败: %v\n", err)
		return exitUsage
	}

	orch := in.newOrch(opts, desktop.Deps{Out: in.stderr})
	runCtx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	if err := orch.Start(runCtx); err != nil {
		printGuide(in.stderr, err)
		return exitFailed
	}
	fmt.Fprintf(in.stderr, "SuperADE 桌面已就绪\n  server:  %s\n  Web UI:  %s\n  数据目录: %s\n  退出方式: Ctrl-C（会优雅停止本机服务）\n",
		opts.BaseURL, orch.UIURL(), opts.DataDir)

	shutdown := func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(runCtx), 20*time.Second)
		defer cancel()
		if err := orch.Stop(sctx); err != nil {
			fmt.Fprintf(in.stderr, "停止本机服务时有告警: %v\n", err)
		} else {
			fmt.Fprintln(in.stderr, "本机服务已停止")
		}
	}

	dec, derr := orch.Decide()
	if derr == nil && dec.Kind == desktop.FrontendWebview {
		shell := orch.Shell()
		if showErr := shell.Show(runCtx, orch.UIURL()); showErr == nil {
			fmt.Fprintf(in.stderr, "正在打开桌面窗口: %s\n", orch.UIURL())
			runErr := shell.Run(runCtx) // 主 goroutine 阻塞；窗口全关或收到停止信号返回
			if runErr != nil && runCtx.Err() == nil {
				// 窗口起不来绝不白屏挂死：提示后走浏览器降级。
				fmt.Fprintf(in.stderr, "WebView 窗口循环失败: %v，降级为系统浏览器\n", runErr)
			} else {
				shutdown()
				return exitOK
			}
		} else {
			fmt.Fprintf(in.stderr, "打开桌面窗口失败: %v，降级为系统浏览器\n", showErr)
		}
		dec = desktop.Decision{Kind: desktop.FrontendBrowser, Notice: "窗口路径失败后的降级"}
		derr = nil
	}
	if derr != nil {
		// 两条 UI 路都不通：给出明确指引后停掉服务退出，不留无 UI 的前台挂死。
		printGuide(in.stderr, derr)
		fmt.Fprintf(in.stderr, "server 本次已可正常访问（%s）；处理指引后可重跑 superade-desktop run\n", opts.BaseURL)
		shutdown()
		return exitFailed
	}

	if dec.Notice != "" {
		fmt.Fprintf(in.stderr, "降级提示: %s\n", dec.Notice)
	}
	if err := in.openBrowser(runCtx, orch.UIURL()); err != nil {
		fmt.Fprintf(in.stderr, "系统浏览器拉起失败: %v\n请在浏览器手动打开: %s\n", err, orch.UIURL())
	} else {
		fmt.Fprintf(in.stderr, "已在系统默认浏览器打开 %s；若无窗口，请手动访问该地址\n", orch.UIURL())
	}
	fmt.Fprintln(in.stderr, "（前台等待中：Ctrl-C 停止本机服务）")
	<-runCtx.Done()
	shutdown()
	return exitOK
}

func cmdDoctor(ctx context.Context, args []string, in impl) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(in.stderr)
	uiURL := fs.String("ui-url", "", "Web UI 地址")
	dataDir := fs.String("data-dir", "", "数据目录")
	frontend := fs.String("frontend", "", "auto|webview|browser")
	output := fs.String("output", "json", "输出格式 json|text")
	err := fs.Parse(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		fmt.Fprintf(in.stderr, "doctor: %v\n", err)
		return exitUsage
	}
	pos := fs.Args()
	if len(pos) > 0 {
		fmt.Fprintf(in.stderr, "doctor: 不接受位置参数: %s\n", pos[0])
		return exitUsage
	}
	if *output != "json" && *output != "text" {
		fmt.Fprintln(in.stderr, "--output 只能是 json|text")
		return exitUsage
	}

	opts, err := in.resolve(desktop.OSEnv{}, desktop.Flags{UIURL: *uiURL, DataDir: *dataDir, Frontend: *frontend},
		desktop.DefaultResolveDeps())
	if err != nil {
		fmt.Fprintf(in.stderr, "配置解析失败: %v\n", err)
		return exitUsage
	}
	report := in.doctor(ctx, opts, desktop.DoctorDeps{})
	if *output == "json" {
		enc := json.NewEncoder(in.stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintf(in.stderr, "输出失败: %v\n", err)
			return exitFailed
		}
	} else {
		fmt.Fprintf(in.stdout, "superade-desktop doctor  (data_dir=%s server=%s ui=%s)\n",
			report.DataDir, report.BaseURL, report.UIURL)
		for _, c := range report.Checks {
			line := "  " + c.Name + ": " + c.Status
			if c.Detail != "" {
				line += " — " + c.Detail
			}
			if c.Recover != "" {
				line += "（recover: " + c.Recover + "）"
			}
			fmt.Fprintln(in.stdout, line)
		}
	}
	if !report.OK {
		return exitFailed
	}
	return exitOK
}

// printGuide 输出带恢复指引的错误（对齐 CLI 的 code/message/recover 语义）。
func printGuide(w io.Writer, err error) {
	var ge *desktop.GuideError
	if errors.As(err, &ge) {
		fmt.Fprintf(w, "错误 [%s]: %s\n恢复指引: %s\n", ge.Code, ge.Message, ge.Recover)
		return
	}
	fmt.Fprintf(w, "错误: %v\n", err)
}
