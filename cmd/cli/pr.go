package main

import (
	"flag"
	"io"
	"net/url"
)

// MISON-43：`superade pr show|sync`。
// show = GET /prs/{id}（含来历 source、CI/冲突/合并回流快照与验收门分级）；
// sync = POST /prs/{id}/sync——服务端向托管平台读回 PR 的 tip/状态/流水线并落
// 快照，回流 issue。事实只来自读回，自报不作数（SPEC-P1-03 §4 可信源规则）。

func cmdPR(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stdout, stderr, "json", invalidArgs("用法: superade pr show|sync"))
	}
	name := "pr " + args[0]
	switch args[0] {
	case "show":
		return runCommand(name, args[1:], stdout, stderr, prShow)
	case "sync":
		return runCommand(name, args[1:], stdout, stderr, prSync)
	default:
		return reportError(stdout, stderr, "json", invalidArgs(name+": 未知子命令（可用 show|sync）"))
	}
}

func prShow(fs *flag.FlagSet) func(*api, []string) *cliError {
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade pr show <pr-id>")
		}
		data, e := a.call("GET", "/prs/"+url.PathEscape(pos[0]), nil, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func prSync(fs *flag.FlagSet) func(*api, []string) *cliError {
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade pr sync <pr-id>")
		}
		data, e := a.call("POST", "/prs/"+url.PathEscape(pos[0])+"/sync", nil, map[string]any{})
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}
