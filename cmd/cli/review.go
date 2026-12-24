package main

import (
	"encoding/json"
	"flag"
	"io"
	"net/url"
)

// MISON-15：`superade review list|approve|reject`。
// review/merge 的 user-only 约束由服务端强制（SPEC-P1-03 §1 端点级鉴权），
// CLI 不开特权通道：拿 agent token 来调就如实透出 403 forbidden。
//
// list 的实现说明：/runs 无 status 过滤参数，但 active=true 已排除
// merged/cancelled/coalesced（review 态必在未终结集合内），CLI 在客户端筛
// state=="review"，扫描窗口由 limit 有界。

func cmdReview(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stdout, stderr, "json", invalidArgs("用法: superade review list|approve|reject"))
	}
	name := "review " + args[0]
	switch args[0] {
	case "list":
		return runCommand(name, args[1:], stdout, stderr, reviewList)
	case "approve":
		return runCommand(name, args[1:], stdout, stderr, reviewDecide("approve"))
	case "reject":
		return runCommand(name, args[1:], stdout, stderr, reviewDecide("reject"))
	default:
		return reportError(stdout, stderr, "json", invalidArgs(name+": 未知子命令（可用 list|approve|reject）"))
	}
}

func reviewList(fs *flag.FlagSet) func(*api, []string) *cliError {
	limit := fs.Int("limit", 0, "未终结 run 的扫描条数（0 = 服务端默认 50）")
	offset := fs.Int("offset", 0, "分页偏移")
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("review list: 不接受位置参数: " + pos[0])
		}
		q := url.Values{"active": {"true"}}
		setQueryIntIf(q, "limit", *limit)
		setQueryIntIf(q, "offset", *offset)
		data, e := a.call("GET", "/runs", q, nil)
		if e != nil {
			return e
		}
		items, scanned := filterByState(data, "review")
		out, err := json.Marshal(map[string]any{
			"items": items, "scanned_active": scanned,
		})
		if err != nil {
			return newCliError("render_failed", err.Error(), "", exitFailure)
		}
		return a.writeOK(out)
	}
}

// filterByState 按 state 字段筛选项；runView 字段不进 CLI 模型，解成 map 再回编。
func filterByState(data json.RawMessage, state string) ([]json.RawMessage, int) {
	var doc struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return []json.RawMessage{}, 0
	}
	out := make([]json.RawMessage, 0, len(doc.Items))
	for _, m := range doc.Items {
		if s, _ := m["state"].(string); s == state {
			raw, err := json.Marshal(m)
			if err != nil {
				continue
			}
			out = append(out, raw)
		}
	}
	return out, len(doc.Items)
}

func reviewDecide(decision string) func(*flag.FlagSet) func(*api, []string) *cliError {
	return func(fs *flag.FlagSet) func(*api, []string) *cliError {
		reason := fs.String("reason", "", "评审意见（reject 必填；多行用 --reason-file）")
		reasonFile := fs.String("reason-file", "", "从文件读取评审意见")
		headSHA := fs.String("expected-head-sha", "", "乐观锁：评审时看到的证据 head，防看旧 diff 批新提交")
		return func(a *api, pos []string) *cliError {
			if len(pos) != 1 {
				return invalidArgs("用法: superade review " + decision + " <run-id> [--reason ...]")
			}
			if *reason != "" && *reasonFile != "" {
				return invalidArgs("--reason 与 --reason-file 二选一")
			}
			text := *reason
			if *reasonFile != "" {
				var e *cliError
				text, e = readFileArg(*reasonFile, "--reason-file")
				if e != nil {
					return e
				}
			}
			if decision == "reject" && text == "" {
				// 服务端同样强制 reason_required；客户端先拦给更明确的用法提示。
				return invalidArgs("review reject: 打回必须给出原因（--reason 或 --reason-file）")
			}
			body := map[string]any{"decision": decision}
			setBodyIf(body, "reason", text)
			setBodyIf(body, "expected_head_sha", *headSHA)
			data, e := a.call("POST", "/runs/"+url.PathEscape(pos[0])+"/review", nil, body)
			if e != nil {
				return e
			}
			return a.writeOK(data)
		}
	}
}
