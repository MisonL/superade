package main

// MISON-40：`superade daemon gc` 手动回收 daemon 工作副本（运维口子）。
// 默认 dry-run 只列动作清单，--apply 才真删；--workdir 必须显式给出并通过 gc 包安全校验
// （拒绝空值/文件系统根/用户主目录/git 检出根；无归属清单的目录只列不删）。
// 判定口径与 daemon 内嵌巡检完全一致（同一 internal/daemon/gc 实现）。
// 注意：--apply 时没有本进程的 run 占用表，正在跑的 run 只能靠清单租约保护——
// 同一 workdir 有 daemon 在跑时，先停 daemon 或把 --retention 调大。

import (
	"flag"
	"fmt"
	"io"

	"github.com/superade/superade/internal/daemon/gc"
)

func cmdDaemonGC(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daemon gc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	workdir := fs.String("workdir", envOr("SUPERADE_WORKDIR", ""),
		"daemon 工作目录根（必填；也可用 SUPERADE_WORKDIR）")
	apply := fs.Bool("apply", false, "真正执行回收（缺省 dry-run 只列动作清单）")
	retention := fs.Duration("retention", gc.DefaultRetention,
		"孤儿保留窗口：清单创建时间与目录 mtime 的较大者需超过该值才可收；<=0 不等窗口")
	output := fs.String("output", "json", "输出格式 json|text（默认 json）")
	if _, err := parseSet(fs, args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return reportError(stdout, stderr, *output, invalidArgs("daemon gc: "+err.Error()))
	}
	if *workdir == "" {
		return reportError(stdout, stderr, *output, newCliError("missing_workdir",
			"必须显式指定 --workdir（daemon 的 run 工作目录根）",
			"用 daemon 启动时同一个 --workdir；不确定时看 daemon 日志里的 gc 行", exitUsage))
	}
	logf := func(format string, args ...any) {
		if *output == "text" {
			fmt.Fprintf(stderr, format+"\n", args...)
		}
	}
	rep, err := gc.Pass(gc.Options{
		Root:      *workdir,
		Retention: *retention,
		DryRun:    !*apply,
		Logf:      logf,
	})
	if err != nil {
		return reportError(stdout, stderr, *output, newCliError("gc_root_rejected",
			err.Error(),
			"GC 根必须是 daemon 专属工作目录（拒绝空值、文件系统根、主目录与 git 检出）", exitFailure))
	}
	if rep.Failed > 0 {
		detail := gcFailureDigest(rep)
		return reportError(stdout, stderr, *output, newCliError("gc_partial_failure",
			fmt.Sprintf("回收 %d 项，%d 项失败: %s", rep.Reclaimed, rep.Failed, detail),
			"检查磁盘权限与仓库状态后重跑；daemon 的周期巡检也会再试", exitFailure))
	}
	data := map[string]any{
		"root": rep.Root, "dry_run": rep.DryRun,
		"scanned": rep.Scanned, "reclaimed": rep.Reclaimed,
		"worktrees": rep.Worktrees, "branches": rep.Branches, "dirs": rep.Dirs,
		"kept_active": rep.KeptActive, "kept_leased": rep.KeptLeased, "kept_young": rep.KeptYoung,
		"kept_unmarked": rep.KeptUnmarked, "kept_invalid": rep.KeptInvalid,
		"failed": rep.Failed, "actions": rep.Actions,
	}
	if *output == "text" {
		fmt.Fprintf(stdout, "%s（根 %s）\n", rep.Summary(), rep.Root)
		for _, a := range rep.Actions {
			fmt.Fprintf(stdout, "%-14s %s", a.Decision, a.Dir)
			if a.Reason != "" {
				fmt.Fprintf(stdout, " — %s", a.Reason)
			}
			fmt.Fprintln(stdout)
		}
		return exitOK
	}
	if e := writeJSON(stdout, map[string]any{"ok": true, "data": data}); e != nil {
		return reportError(stdout, stderr, *output, e)
	}
	return exitOK
}

// gcFailureDigest 摘要失败动作（目录: 原因，截断防刷屏；全文在 actions 与日志里）。
func gcFailureDigest(rep gc.Report) string {
	out := ""
	n := 0
	for _, a := range rep.Actions {
		if a.Decision != "error" {
			continue
		}
		if n >= 3 {
			out += "; …"
			break
		}
		if out != "" {
			out += "; "
		}
		out += a.Dir + ": " + a.Reason
		n++
	}
	return out
}
