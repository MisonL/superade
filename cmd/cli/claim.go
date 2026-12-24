package main

import (
	"flag"
	"io"
	"net/url"
	"strconv"
)

// MISON-32（M3-C）：`superade claim list|bind|dismiss` —— 外部身份待认领队列。
// 只走 /api/v1/pending-claims 公开 REST；"管理员或本人"的认领权限分支由服务端
// 强制（authz.VerbClaim* + 服务层），CLI 不开特权通道、如实透出 403/409。

func cmdClaim(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return reportError(stdout, stderr, "json", invalidArgs("用法: superade claim list|bind|dismiss"))
	}
	name := "claim " + args[0]
	switch args[0] {
	case "list":
		return runCommand(name, args[1:], stdout, stderr, claimList)
	case "bind":
		return runCommand(name, args[1:], stdout, stderr, claimBind)
	case "dismiss":
		return runCommand(name, args[1:], stdout, stderr, claimDismiss)
	default:
		return reportError(stdout, stderr, "json", invalidArgs(name+": 未知子命令（可用 list|bind|dismiss）"))
	}
}

func claimList(fs *flag.FlagSet) func(*api, []string) *cliError {
	provider := fs.String("provider", "", "按 provider 过滤（如 feishu/gitlab/gitee）")
	status := fs.String("status", "", "按状态过滤 pending|bound|dropped（缺省全部）")
	limit := fs.Int("limit", 0, "返回条数（0 = 服务端默认 50）")
	offset := fs.Int("offset", 0, "分页偏移")
	return func(a *api, pos []string) *cliError {
		if len(pos) > 0 {
			return invalidArgs("claim list: 不接受位置参数: " + pos[0])
		}
		q := url.Values{}
		setQueryIf(q, "provider", *provider)
		setQueryIf(q, "status", *status)
		if *limit > 0 {
			q.Set("limit", strconv.Itoa(*limit))
		}
		if *offset > 0 {
			q.Set("offset", strconv.Itoa(*offset))
		}
		data, e := a.call("GET", "/pending-claims", q, nil)
		if e != nil {
			return e
		}
		return a.writeOK(data)
	}
}

// claimReasonFlags 在 setup 阶段注册 --reason/--reason-file（与 review reject 同一
// 口径：多行走文件）；文本收口由 claimReasonText 在执行阶段完成。
func claimReasonFlags(fs *flag.FlagSet) (*string, *string) {
	reason := fs.String("reason", "", "理由（进事件脊柱；多行用 --reason-file）")
	reasonFile := fs.String("reason-file", "", "从文件读取理由")
	return reason, reasonFile
}

func claimReasonText(reason, reasonFile *string) (string, *cliError) {
	if *reason != "" && *reasonFile != "" {
		return "", invalidArgs("--reason 与 --reason-file 二选一")
	}
	if *reasonFile != "" {
		return readFileArg(*reasonFile, "--reason-file")
	}
	return *reason, nil
}

func claimBind(fs *flag.FlagSet) func(*api, []string) *cliError {
	user := fs.String("user", "", "目标用户 user_id（管理员代认领必填）")
	me := fs.Bool("me", false, "认领给自己（取登录态 user id，需 superade login）")
	reason, reasonFile := claimReasonFlags(fs)
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade claim bind <claim-id> (--me | --user <user-id>) --reason \"...\"")
		}
		text, e := claimReasonText(reason, reasonFile)
		if e != nil {
			return e
		}
		target := *user
		if *me {
			if target != "" {
				return invalidArgs("claim bind: --me 与 --user 二选一")
			}
			creds, has, cerr := loadCreds()
			if cerr != nil {
				return cerr
			}
			if !has || creds.UserID == "" {
				return invalidArgs("claim bind: --me 需要登录态中的 user id；先 superade login，或改用 --user")
			}
			target = creds.UserID
		}
		if target == "" {
			return invalidArgs("claim bind: 必须提供 --user <user-id> 或 --me")
		}
		body := map[string]any{"user_id": target}
		setBodyIf(body, "reason", text)
		data, e2 := a.call("POST", "/pending-claims/"+url.PathEscape(pos[0])+"/claim", nil, body)
		if e2 != nil {
			return e2
		}
		return a.writeOK(data)
	}
}

func claimDismiss(fs *flag.FlagSet) func(*api, []string) *cliError {
	reason, reasonFile := claimReasonFlags(fs)
	return func(a *api, pos []string) *cliError {
		if len(pos) != 1 {
			return invalidArgs("用法: superade claim dismiss <claim-id> [--reason \"...\"]")
		}
		text, e := claimReasonText(reason, reasonFile)
		if e != nil {
			return e
		}
		body := map[string]any{}
		setBodyIf(body, "reason", text)
		data, e2 := a.call("POST", "/pending-claims/"+url.PathEscape(pos[0])+"/dismiss", nil, body)
		if e2 != nil {
			return e2
		}
		return a.writeOK(data)
	}
}
