package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/version"
	"github.com/superade/superade/migrations"
)

// superade CLI（SPEC-P1-03 §10，agent-first 最小集）。
// MISON-15 起命令面：version | init | login | migrate | issue | run | review | daemon | doctor；
// MISON-19 增补 sample（示例项目一键创建）；MISON-32 增补 claim（待认领队列）；
// MISON-33 增补 skill（技能最简集）。// 输出与退出码契约见 client.go 顶部注释。

func usage(w io.Writer) {
	fmt.Fprintln(w, `usage: superade <command> [flags]

commands:
  version                         构建版本（-json 机器可读）
  init                            首启引导（POST /auth/bootstrap，建 owner+空间）
  login                           登录并保存凭据（~/.superade/credentials.json, 0600）
  migrate up|down|ls              内嵌迁移执行（-url 或 SUPERADE_DATABASE_URL）
  issue create|list|show          需求：建（多行走 --description-file）/列/看
  sample                          一键建示例项目（项目+3 条带验收与意图示例的需求）
  run list|show|log               run：列（--issue/--active）/看/转录回放
  run cancel|interrupt            run：服务端下发取消/打断（--reason 进审计与回放；返回当前态）
  review list|approve|reject      人审：待评审清单/批准/打回（reject 必须 --reason）
  gate request|verdict|show|merge 验收门（ADR-019）：关键路径第二路评审请求/Verifier 结论/状态/实现 agent 过门自合并
  claim list|bind|dismiss         外部身份待认领队列：列/绑定（--me 或 --user）/忽略
  daemon start                    前台启动本机 runtime（token 走 SUPERADE_AGENT_TOKEN）
  daemon gc --workdir <root>      回收工作副本（默认 dry-run 列清单，--apply 才删；--retention 24h）
  doctor                          三查：server 可达、凭据有效、runtime 在线
  skill list|get|create|bind      技能：列/看（含正文）/建（多行走 --content-file）/整组绑定 agent（--agent --skills a,b；--skills "" 全解绑）
  pr show|sync                    PR：看（含来历/CI/冲突回流快照）/读回刷新（服务端向托管平台核实状态）

约定：--output json|text（默认 json）；失败输出 {"error":{"code","message","recover"}}；
退出码 0 成功 / 1 运行与 API 失败 / 2 用法参数错误。`)
}

func main() {
	os.Exit(runCLI(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

// runCLI 是 main 的可测内核：测试注入 args/stdout/stderr/ctx，不起真进程。
func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "version":
		return cmdVersion(args[1:], stdout, stderr)
	case "init":
		return cmdAuth("init", args[1:], true, stdout, stderr)
	case "login":
		return cmdAuth("login", args[1:], false, stdout, stderr)
	case "migrate":
		return cmdMigrate(ctx, args[1:], stdout, stderr)
	case "issue":
		return cmdIssue(args[1:], stdout, stderr)
	case "sample":
		return cmdSample(args[1:], stdout, stderr)
	case "run":
		return cmdRun(args[1:], stdout, stderr)
	case "review":
		return cmdReview(args[1:], stdout, stderr)
	case "gate":
		return cmdGate(args[1:], stdout, stderr)
	case "pr":
		return cmdPR(args[1:], stdout, stderr)
	case "claim":
		return cmdClaim(args[1:], stdout, stderr)
	case "daemon":
		return cmdDaemon(args[1:], stdout, stderr)
	case "doctor":
		return cmdDoctor(args[1:], stdout, stderr)
	case "skill":
		return cmdSkill(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return exitOK
	default:
		fmt.Fprintf(stderr, "unknown command: %s\n", args[0])
		usage(stderr)
		return exitUsage
	}
}

// ------------------------------------------------------------- version

func cmdVersion(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	if _, err := parseSet(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return reportError(stdout, stderr, "json", invalidArgs("version: "+err.Error()))
	}
	info := version.Get()
	if *asJSON {
		if e := writeJSON(stdout, info); e != nil {
			return reportError(stdout, stderr, "json", e)
		}
		return exitOK
	}
	fmt.Fprintln(stdout, info.String())
	return exitOK
}

// ------------------------------------------------------------ init / login

// cmdAuth 实现首启引导（POST /auth/bootstrap）与登录（POST /auth/login）。
// 凭据保存到 ~/.superade/credentials.json (0600)；MISON-15 起同时记 workspace_id，
// 后续命令缺省沿用登录态。口令只接受 --password 或 SUPERADE_PASSWORD 环境变量
// ——非 TTY 场景（CI/agent）不可交互，口令也不进 shell 历史的参数位。
func cmdAuth(mode string, args []string, bootstrap bool, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(mode, flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", envStr("SUPERADE_SERVER_URL", "http://127.0.0.1:8080"), "server base URL")
	email := fs.String("email", "", "account email")
	name := fs.String("name", "", "display name (init only)")
	password := fs.String("password", "", "password (or env SUPERADE_PASSWORD)")
	wsSlug := fs.String("workspace", "", "workspace slug (init only)")
	wsName := fs.String("workspace-name", "", "workspace display name (init only)")
	out := fs.String("output", "json", "output format: json")
	if _, err := parseSet(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return reportError(stdout, stderr, "json", invalidArgs(mode+": "+err.Error()))
	}
	_ = out // P1a 固定 JSON 输出（机器可读）

	pw := *password
	if pw == "" {
		pw = os.Getenv("SUPERADE_PASSWORD")
	}
	if *email == "" || pw == "" {
		return reportError(stdout, stderr, "json", invalidArgs(mode+": --email and --password (or SUPERADE_PASSWORD) required"))
	}
	if bootstrap && *wsSlug == "" {
		return reportError(stdout, stderr, "json", invalidArgs("init: --workspace required"))
	}

	path := "/api/v1/auth/login"
	body := map[string]string{"email": *email, "password": pw}
	if bootstrap {
		path = "/api/v1/auth/bootstrap"
		body["name"] = *name
		body["workspace_slug"] = *wsSlug
		body["workspace_name"] = *wsName
	}
	raw, e := postJSON(*server+path, body)
	if e != nil {
		return reportError(stdout, stderr, "json", e)
	}
	var envelope struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return reportError(stdout, stderr, "json",
			newCliError("bad_response", mode+": unparsable response: "+err.Error(), recoverFor("bad_response"), exitFailure))
	}
	if envelope.Error != nil {
		return reportError(stdout, stderr, "json",
			newCliError(firstNonEmpty(envelope.Error.Code, "request_failed"),
				mode+": "+envelope.Error.Message,
				recoverFor(firstNonEmpty(envelope.Error.Code, "")), exitFailure))
	}
	var data authData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return reportError(stdout, stderr, "json",
			newCliError("bad_response", mode+": unexpected response shape: "+err.Error(), recoverFor("bad_response"), exitFailure))
	}
	// 登录态补齐 workspace_id：bootstrap 直接带；login 回源 /auth/me（尽力而为，
	// 多空间返回空就留空，后续用 --workspace/SUPERADE_WORKSPACE_ID 指定）。
	wsID := data.Workspace.WorkspaceID
	if wsID == "" {
		wsID = fetchWorkspaceID(*server, data.Bundle.AccessToken)
	}
	if err := saveCreds(*server, data, wsID); err != nil {
		return reportError(stdout, stderr, "json",
			newCliError("credentials_save_failed", err.Error(), "检查 HOME 可写或重新登录", exitFailure))
	}
	_ = json.NewEncoder(stdout).Encode(map[string]any{
		"ok": true, "mode": mode, "user": data.User,
		"access_token":     data.Bundle.AccessToken, // agent-first：stdout 即凭据，文件同样可取
		"refresh_token":    data.Bundle.RefreshToken,
		"expires_in":       data.Bundle.ExpiresIn,
		"workspace_id":     wsID,
		"credentials_file": credsPath(),
	})
	return exitOK
}

func postJSON(url string, body map[string]string) ([]byte, *cliError) {
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, invalidArgs(err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, newCliError("server_unreachable",
			fmt.Sprintf("request %s: %v", url, unwrapURLSError(err)),
			"确认 server 可达；superade doctor", exitFailure)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, newCliError("bad_response", "读取响应失败: "+err.Error(), "", exitFailure)
	}
	if resp.StatusCode >= 500 && !bytes.Contains(data, []byte(`"error"`)) {
		return nil, newCliError("server_error",
			fmt.Sprintf("server error %d on %s", resp.StatusCode, url), recoverFor("server_error"), exitFailure)
	}
	return data, nil
}

// fetchWorkspaceID 从 /auth/me 取当前空间（多空间时为空，调用方自行兜底）。
func fetchWorkspaceID(server, token string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/api/v1/auth/me", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env struct {
		Data struct {
			Workspace string `json:"workspace"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return ""
	}
	return env.Data.Workspace
}

type savedCreds struct {
	Server       string    `json:"server"`
	UserID       string    `json:"user_id"`
	Email        string    `json:"email"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	WorkspaceID  string    `json:"workspace_id,omitempty"`
	SavedAt      time.Time `json:"saved_at"`
}

func credsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".superade-credentials.json"
	}
	return filepath.Join(home, ".superade", "credentials.json")
}

type authData struct {
	User struct {
		ID    string `json:"id"`
		Email string `json:"email"`
		Name  string `json:"name"`
	} `json:"user"`
	Bundle struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	} `json:"bundle"`
	Workspace struct {
		WorkspaceID string `json:"workspace_id"`
	} `json:"workspace"`
}

func saveCreds(server string, d authData, wsID string) error {
	p := credsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open creds: %w", err)
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(savedCreds{
		Server: server, UserID: d.User.ID, Email: d.User.Email,
		AccessToken: d.Bundle.AccessToken, RefreshToken: d.Bundle.RefreshToken,
		WorkspaceID: wsID, SavedAt: time.Now(),
	})
}

func envStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// ------------------------------------------------------------ migrate

func cmdMigrate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", os.Getenv("SUPERADE_DATABASE_URL"), "database DSN")
	pos, err := parseSet(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return reportError(stdout, stderr, "json", invalidArgs("migrate: "+err.Error()))
	}
	sub := ""
	if len(pos) > 0 {
		sub = pos[0]
	}
	switch sub {
	case "ls":
		files, err := store.Files(migrations.Dir(), ".")
		if err != nil {
			return reportError(stdout, stderr, "json",
				newCliError("migrate_ls", err.Error(), "", exitFailure))
		}
		for _, f := range files {
			fmt.Fprintln(stdout, f)
		}
	case "up", "down":
		if *url == "" {
			return reportError(stdout, stderr, "json",
				invalidArgs("migrate: SUPERADE_DATABASE_URL or -url required"))
		}
		mctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		pool, err := store.Open(mctx, *url)
		if err != nil {
			return reportError(stdout, stderr, "json",
				newCliError("db_unreachable", err.Error(), "确认 DSN 指向可达的 PostgreSQL 17", exitFailure))
		}
		defer pool.Close()
		if err := store.Migrate(mctx, pool, migrations.Dir(), ".", sub == "up"); err != nil {
			return reportError(stdout, stderr, "json",
				newCliError("migrate_failed", err.Error(), "迁移按序整文件执行、无版本表；确认库状态后重试", exitFailure))
		}
		fmt.Fprintln(stdout, "migrate", sub, "ok")
	default:
		return reportError(stdout, stderr, "json", invalidArgs("migrate: 子命令需为 up|down|ls"))
	}
	return exitOK
}
