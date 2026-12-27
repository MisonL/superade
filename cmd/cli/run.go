package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
)

// MISON-15：`superade run list|show|log`。log = 转录回放（GET /runs/{id}/transcript，
// SPEC-P1-03 §1 配置 CRUD 一节）。runView 字段多且会随服务端演进，CLI 不镜像建模，
// data 段原文透传，agent 直接按 JSON 契约解析。

func cmdRun(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stdout, stderr, "json", invalidArgs("用法: superade run list|show|log"))
	}
	name := "run " + args[0]
	switch args[0] {
	case "list":
		return runCommand(name, args[1:], stdout, stderr, runList)
	case "show":
		return runCommand(name, args[1:], stdout, stderr, runShow)
	case "log":
		return runCommand(name, args[1:], stdout, stderr, runLog)
	case "cancel":
		return runCommand(name, args[1:], stdout, stderr, runStop("cancel"))
	case "interrupt":
		return runCommand(name, args[1:], stdout, stderr, runStop("interrupt"))
	default:
		return reportError(stdout, stderr, "json", invalidArgs(name+": 未知子命令（可用 list|show|log|cancel|interrupt）"))
	}
}

// runStop 把"取消/打断一个在跑的 run"暴露成一条命令（MISON-41）：服务端落意图后
// 经 WS 控制帧下发给持有它的 daemon，返回的是当前态（cancel 可能是 cancelling，
// 终态 cancelled 要等 daemon 回执），所以这里回显服务端给出的状态而不是猜结果。
func runStop(action string) func(*flag.FlagSet) func(*api, []string) *cliError {
	return func(fs *flag.FlagSet) func(*api, []string) *cliError {
		reason := fs.String("reason", "", "为什么要"+action+"（进审计与回放时间线）")
		return func(a *api, pos []string) *cliError {
			if len(pos) != 1 {
				return invalidArgs("用法: superade run " + action + " <run-id> [--reason ...]")
			}
			body := map[string]any{}
			if *reason != "" {
				body["reason"] = *reason
			}
			data, e := a.call("POST", "/runs/"+url.PathEscape(pos[0])+"/"+action, nil, body)
			if e != nil {
				return e
			}
			return a.writeOK(data)
		}
	}
}

func runList(fs *flag.FlagSet) func(*api, []string) *cliError {
	issue := fs.String("issue", "", "按 issue id 过滤")
	agent := fs.String("agent", "", "按 agent id 过滤")
	active := fs.Bool("active", false, "只看未终结的 run（merged/cancelled/coalesced 之外）")
	limit := fs.Int("limit", 0, "返回条数（0 = 服务端默认 50）")
	offset := fs.Int("offset", 0, "分页偏移")
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("run list: 不接受位置参数: " + pos[0])
		}
		q := url.Values{}
		setQueryIf(q, "issue_id", *issue)
		setQueryIf(q, "agent_id", *agent)
		if *active {
			q.Set("active", "true")
		}
		setQueryIntIf(q, "limit", *limit)
		setQueryIntIf(q, "offset", *offset)
		data, e := a.call("GET", "/runs", q, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func runShow(fs *flag.FlagSet) func(*api, []string) *cliError {
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade run show <run-id>")
		}
		data, e := a.call("GET", "/runs/"+url.PathEscape(pos[0]), nil, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func runLog(fs *flag.FlagSet) func(*api, []string) *cliError {
	limit := fs.Int("limit", 0, "转录条数（0 = 服务端默认 200）")
	offset := fs.Int("offset", 0, "分页偏移（按 seq 窗口翻页）")
	tail := fs.Bool("tail", false, "只回放最后一段（先取全量再截断，便于人快速看结论）")
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade run log <run-id>")
		}
		q := url.Values{}
		setQueryIntIf(q, "limit", *limit)
		setQueryIntIf(q, "offset", *offset)
		data, e := a.call("GET", "/runs/"+url.PathEscape(pos[0])+"/transcript", q, nil)
		if e != nil {
			return e
		}
		if *tail && a.tgt.Output == "text" {
			return writeTranscriptTail(a.out, data)
		}
		return a.writeOK(data)
	}
}

// writeTranscriptTail 文本模式的快速回放：每行 seq/kind/payload 摘要。
func writeTranscriptTail(w io.Writer, data json.RawMessage) *cliError {
	var doc struct {
		Items []struct {
			Seq     int64           `json:"seq"`
			Kind    string          `json:"kind"`
			Payload json.RawMessage `json:"payload"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return newCliError("bad_response", "转录响应无法解析: "+err.Error(), "", exitFailure)
	}
	start := 0
	if len(doc.Items) > 20 {
		start = len(doc.Items) - 20
	}
	for _, it := range doc.Items[start:] {
		fmt.Fprintf(w, "%6d  %-16s %s\n", it.Seq, it.Kind, compctJSON(it.Payload))
	}
	return nil
}

func compctJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "-"
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}
