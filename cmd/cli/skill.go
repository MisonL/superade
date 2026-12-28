package main

// MISON-33：`superade skill list|get|create|bind`（SPEC-P1-02 §10 P1 Should 最简集）。
// 只走 /api/v1/skills 与 /api/v1/agents/{id}/skills 公开 REST；多行正文按 issue 同规矩
// 走 --content-file（inline --content 仅限单行），输出与退出码契约见 client.go 顶部注释。

import (
	"flag"
	"io"
	"net/url"
	"strings"
)

func cmdSkill(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stdout, stderr, "json", invalidArgs("用法: superade skill list|get|create|bind"))
	}
	name := "skill " + args[0]
	switch args[0] {
	case "list":
		return runCommand(name, args[1:], stdout, stderr, skillList)
	case "get":
		return runCommand(name, args[1:], stdout, stderr, skillGet)
	case "create":
		return runCommand(name, args[1:], stdout, stderr, skillCreate)
	case "bind":
		return runCommand(name, args[1:], stdout, stderr, skillBind)
	default:
		return reportError(stdout, stderr, "json", invalidArgs(name+": 未知子命令（可用 list|get|create|bind）"))
	}
}

func skillList(fs *flag.FlagSet) func(*api, []string) *cliError {
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("skill list: 不接受位置参数: " + pos[0])
		}
		data, e := a.call("GET", "/skills", nil, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func skillGet(fs *flag.FlagSet) func(*api, []string) *cliError {
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade skill get <skill-id>")
		}
		data, e := a.call("GET", "/skills/"+url.PathEscape(pos[0]), nil, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func skillCreate(fs *flag.FlagSet) func(*api, []string) *cliError {
	name := fs.String("name", "", "技能名（必填，空间内唯一）")
	desc := fs.String("description", "", "一句话说明（单行；上限 200 字符）")
	content := fs.String("content", "", "技能正文（单行；多行用 --content-file）")
	contentFile := fs.String("content-file", "", "从文件读取技能正文")
	visibility := fs.String("visibility", "", "workspace|private（默认 workspace）")
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("skill create: 不接受位置参数: " + pos[0])
		}
		if *name == "" {
			return invalidArgs("skill create: 必须提供 --name")
		}
		if *content != "" && *contentFile != "" {
			return invalidArgs("--content 与 --content-file 二选一")
		}
		body := map[string]any{"name": *name}
		if *desc != "" {
			body["description"] = *desc
		}
		v := *content
		if *contentFile != "" {
			var e *cliError
			v, e = readFileArg(*contentFile, "--content-file")
			if e != nil {
				return e
			}
		}
		if v != "" {
			body["content"] = v
		}
		if *visibility != "" {
			if *visibility != "workspace" && *visibility != "private" {
				return invalidArgs("--visibility 只能是 workspace|private")
			}
			body["visibility"] = *visibility
		}
		data, e := a.call("POST", "/skills", nil, body)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

func skillBind(fs *flag.FlagSet) func(*api, []string) *cliError {
	agent := fs.String("agent", "", "agent id（必填）")
	skills := fs.String("skills", "", "逗号分隔的技能 id，整组替换；空串 = 全解绑（绑定是治理面，需 workspace owner/admin 的真人 token，MISON-46）")
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("skill bind: 不接受位置参数: " + pos[0])
		}
		if *agent == "" {
			return invalidArgs("skill bind: 必须提供 --agent")
		}
		if !flagSet(fs, "skills") {
			return invalidArgs("skill bind: 必须提供 --skills（清空全部绑定传 --skills \"\"）")
		}
		ids := []string{}
		for _, raw := range strings.Split(*skills, ",") {
			if s := strings.TrimSpace(raw); s != "" {
				ids = append(ids, s)
			}
		}
		data, e := a.call("PUT", "/agents/"+url.PathEscape(*agent)+"/skills", nil,
			map[string]any{"skill_ids": ids})
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

// flagSet 判断 flag 是否被显式赋值（区分"没传"与"传了空串"）。
func flagSet(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}
