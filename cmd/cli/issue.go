package main

import (
	"flag"
	"io"
	"net/url"
	"strconv"
)

// MISON-15：`superade issue create|list|show`（SPEC-P1-03 §10 最小集）。
// 只走 /api/v1/issues 公开 REST；请求体字段与 server issueReq 契约一致
// （服务端 DecodeJSON 拒绝未知字段，拼错会立刻暴露，不会静默丢值）。

func cmdIssue(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stdout, stderr, "json", invalidArgs("用法: superade issue create|list|show"))
	}
	name := "issue " + args[0]
	switch args[0] {
	case "create":
		return runCommand(name, args[1:], stdout, stderr, issueCreate)
	case "list":
		return runCommand(name, args[1:], stdout, stderr, issueList)
	case "show":
		return runCommand(name, args[1:], stdout, stderr, issueShow)
	default:
		return reportError(stdout, stderr, "json", invalidArgs(name+": 未知子命令（可用 create|list|show）"))
	}
}

func issueCreate(fs *flag.FlagSet) func(*api, []string) *cliError {
	title := fs.String("title", "", "需求标题（必填）")
	desc := fs.String("description", "", "描述（单行；多行用 --description-file）")
	descFile := fs.String("description-file", "", "从文件读取描述")
	acceptance := fs.String("acceptance", "", "结构化验收标准")
	acceptanceFile := fs.String("acceptance-file", "", "从文件读取验收标准")
	project := fs.String("project", "", "project id")
	priority := fs.String("priority", "", "优先级")
	status := fs.String("status", "", "初始状态（默认 todo）")
	ciMode := fs.String("ci-mode", "", "ci|none（默认 ci；无流水线仓库用 none 走隔离测试+人审降级）")
	assignAgent := fs.String("assign-agent", "", "创建时指派 agent id（指派本身不起 run）")
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("issue create: 不接受位置参数: " + pos[0])
		}
		if *title == "" {
			return invalidArgs("issue create: 必须提供 --title")
		}
		body := map[string]any{"title": *title}
		for _, pair := range []struct {
			flagName, field, inline, file string
		}{
			{"--description", "description", *desc, *descFile},
			{"--acceptance", "acceptance", *acceptance, *acceptanceFile},
		} {
			if pair.inline != "" && pair.file != "" {
				return invalidArgs(pair.flagName + " 与 " + pair.flagName + "-file 二选一")
			}
			v := pair.inline
			if pair.file != "" {
				var e *cliError
				v, e = readFileArg(pair.file, pair.flagName+"-file")
				if e != nil {
					return e
				}
			}
			if v != "" {
				body[pair.field] = v
			}
		}
		setBodyIf(body, "project_id", *project)
		setBodyIf(body, "priority", *priority)
		setBodyIf(body, "status", *status)
		if *ciMode != "" {
			if *ciMode != "ci" && *ciMode != "none" {
				return invalidArgs("--ci-mode 只能是 ci|none")
			}
			body["ci_mode"] = *ciMode
		}
		if *assignAgent != "" {
			body["assignee_type"] = "agent"
			body["assignee_id"] = *assignAgent
		}
		data, e := a.call("POST", "/issues", nil, body)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func issueList(fs *flag.FlagSet) func(*api, []string) *cliError {
	project := fs.String("project", "", "按 project id 过滤")
	status := fs.String("status", "", "按状态过滤")
	assignee := fs.String("assignee", "", "按 assignee id 过滤")
	limit := fs.Int("limit", 0, "返回条数（0 = 服务端默认 50）")
	offset := fs.Int("offset", 0, "分页偏移")
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("issue list: 不接受位置参数: " + pos[0])
		}
		q := url.Values{}
		setQueryIf(q, "project_id", *project)
		setQueryIf(q, "status", *status)
		setQueryIf(q, "assignee_id", *assignee)
		setQueryIntIf(q, "limit", *limit)
		setQueryIntIf(q, "offset", *offset)
		data, e := a.call("GET", "/issues", q, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func issueShow(fs *flag.FlagSet) func(*api, []string) *cliError {
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade issue show <issue-id>")
		}
		data, e := a.call("GET", "/issues/"+url.PathEscape(pos[0]), nil, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func setBodyIf(m map[string]any, k, v string) {
	if v != "" {
		m[k] = v
	}
}

func setQueryIf(q url.Values, k, v string) {
	if v != "" {
		q.Set(k, v)
	}
}

func setQueryIntIf(q url.Values, k string, v int) {
	if v > 0 {
		q.Set(k, strconv.Itoa(v))
	}
}
