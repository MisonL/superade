package main

import (
	"flag"
	"io"
)

// MISON-19（M5-F）：`superade sample` — 一键创建示例项目（POST /projects/sample）。
// 新装用户 init/login 之后跑这一条，得到项目 + 3 条带 DoR 验收与意图示例的需求，
// 用于理解「需求→run→评审→成本」闭环；输出沿用统一契约（ok/data、text 摘要行）。

func cmdSample(args []string, stdout, stderr io.Writer) int {
	return runCommand("sample", args, stdout, stderr, sampleRun)
}

func sampleRun(fs *flag.FlagSet) func(*api, []string) *cliError {
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("sample: 不接受位置参数: " + pos[0])
		}
		data, e := a.call("POST", "/projects/sample", nil, map[string]any{})
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}
