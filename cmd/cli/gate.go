package main

import (
	"flag"
	"io"
	"net/url"
)

// MISON-39（ADR-019）：`superade gate request|verdict|show|merge`。
// 验收门分级的 agent-first 入口：实现方在关键路径 PR 上发起第二路评审请求、
// Verifier 回写结论、自查门状态、实现 agent 过门后自合并。
// 身份约束（实现方本人 / 被指派 Verifier / P0-P1 阻断）都在服务端强制，
// CLI 只做参数形状校验与透传，不开特权通道。

func cmdGate(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stdout, stderr, "json", invalidArgs("用法: superade gate request|verdict|show|merge"))
	}
	name := "gate " + args[0]
	switch args[0] {
	case "request":
		return runCommand(name, args[1:], stdout, stderr, gateRequest)
	case "verdict":
		return runCommand(name, args[1:], stdout, stderr, gateVerdict)
	case "show":
		return runCommand(name, args[1:], stdout, stderr, gateShow)
	case "merge":
		return runCommand(name, args[1:], stdout, stderr, gateMerge)
	default:
		return reportError(stdout, stderr, "json", invalidArgs(name+": 未知子命令（可用 request|verdict|show|merge）"))
	}
}

func gateRequest(fs *flag.FlagSet) func(*api, []string) *cliError {
	verifier := fs.String("verifier", "", "指派评审的 Verifier agent id（必填，不能是实现方自己）")
	reason := fs.String("reason", "", "评审请求说明")
	reasonFile := fs.String("reason-file", "", "从文件读取评审请求说明")
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade gate request <pr-id> --verifier <agent-id> [--reason ...]")
		}
		if *verifier == "" {
			return invalidArgs("gate request: 必须 --verifier 指派第二路评审的 agent")
		}
		text, e := gateReason(*reason, *reasonFile)
		if e != nil {
			return e
		}
		body := map[string]any{"verifier_agent_id": *verifier}
		setBodyIf(body, "reason", text)
		data, e := a.call("POST", "/prs/"+url.PathEscape(pos[0])+"/gate/requests", nil, body)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func gateVerdict(fs *flag.FlagSet) func(*api, []string) *cliError {
	finding := fs.String("finding", "", "本轮最高发现级别 none|P0|P1|P2|P3（mergeable 时带 P0/P1 会被拒）")
	reason := fs.String("reason", "", "结论理由（必填；多行走 --reason-file）")
	reasonFile := fs.String("reason-file", "", "从文件读取结论理由")
	return func(a *api, pos []string) *cliError {
		if len(pos) != 2 {
			return invalidArgs("用法: superade gate verdict <request-id> mergeable|merge_after_fixes|not_mergeable --reason ...")
		}
		switch pos[1] {
		case "mergeable", "merge_after_fixes", "not_mergeable":
		default:
			return invalidArgs("gate verdict: 结论只能是 mergeable|merge_after_fixes|not_mergeable")
		}
		text, e := gateReason(*reason, *reasonFile)
		if e != nil {
			return e
		}
		if text == "" {
			return invalidArgs("gate verdict: 结论必须附理由（--reason 或 --reason-file）")
		}
		body := map[string]any{"verdict": pos[1], "reason": text}
		setBodyIf(body, "finding", *finding)
		data, e := a.call("POST", "/gate/requests/"+url.PathEscape(pos[0])+"/verdict", nil, body)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func gateShow(fs *flag.FlagSet) func(*api, []string) *cliError {
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade gate show <pr-id>")
		}
		data, e := a.call("GET", "/prs/"+url.PathEscape(pos[0])+"/gate", nil, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func gateMerge(fs *flag.FlagSet) func(*api, []string) *cliError {
	reason := fs.String("reason", "", "合并说明（进 run.merge 审计）")
	reasonFile := fs.String("reason-file", "", "从文件读取合并说明")
	headSHA := fs.String("expected-head-sha", "", "乐观锁：合并时看到的 PR head")
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade gate merge <pr-id> [--reason ...] [--expected-head-sha ...]")
		}
		text, e := gateReason(*reason, *reasonFile)
		if e != nil {
			return e
		}
		body := map[string]any{}
		setBodyIf(body, "reason", text)
		setBodyIf(body, "expected_head_sha", *headSHA)
		data, e := a.call("POST", "/prs/"+url.PathEscape(pos[0])+"/merge", nil, body)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

// gateReason 收敛 --reason/--reason-file 互斥读取（与 review 命令同一形状）。
func gateReason(inline, file string) (string, *cliError) {
	if inline != "" && file != "" {
		return "", invalidArgs("--reason 与 --reason-file 二选一")
	}
	if file != "" {
		return readFileArg(file, "--reason-file")
	}
	return inline, nil
}
