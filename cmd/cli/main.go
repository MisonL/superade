package main

import (
	"bytes"
	"context"
	"encoding/json"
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

func usage() {
	fmt.Fprintln(os.Stderr, "usage: superade <version|init|login|migrate up|down|ls> [flags]")
}

// printVersion 输出构建版本；-json 供脚本与 agent 解析（stdout 即机器可读，AGENTS 要求）。
func printVersion(args []string) {
	fs := flag.NewFlagSet("version", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "以 JSON 输出")
	_ = fs.Parse(args)
	info := version.Get()
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(info); err != nil {
			fatal(err)
		}
		return
	}
	fmt.Println(info.String())
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		printVersion(os.Args[2:])
	case "init":
		authFlags("init", os.Args[2:], true)
	case "login":
		authFlags("login", os.Args[2:], false)
	case "migrate":
		fs := flag.NewFlagSet("migrate", flag.ExitOnError)
		url := fs.String("url", os.Getenv("SUPERADE_DATABASE_URL"), "database DSN")
		_ = fs.Parse(os.Args[2:])
		sub := fs.Arg(0)
		switch sub {
		case "ls":
			files, err := store.Files(migrations.Dir(), ".")
			if err != nil {
				fatal(err)
			}
			for _, f := range files {
				fmt.Println(f)
			}
		case "up", "down":
			if *url == "" {
				fatal(fmt.Errorf("SUPERADE_DATABASE_URL or -url required"))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			pool, err := store.Open(ctx, *url)
			if err != nil {
				fatal(err)
			}
			defer pool.Close()
			if err := store.Migrate(ctx, pool, migrations.Dir(), ".", sub == "up"); err != nil {
				fatal(err)
			}
			fmt.Println("migrate", sub, "ok")
		default:
			usage()
			os.Exit(2)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// ------------------------------------------------------------ init / login

// authFlags 实现 SPEC-P1-03 §10 的首启引导：superade init（POST /auth/bootstrap）
// 与 superade login（POST /auth/login）。凭据保存到 ~/.superade/credentials.json (0600)。
// 口令只接受 flag 或 SUPERADE_PASSWORD 环境变量——非 TTY 场景（CI/agent）不可交互。
func authFlags(mode string, args []string, bootstrap bool) {
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	server := fs.String("server", envStr("SUPERADE_SERVER_URL", "http://127.0.0.1:8080"), "server base URL")
	email := fs.String("email", "", "account email")
	name := fs.String("name", "", "display name (init only)")
	password := fs.String("password", "", "password (or env SUPERADE_PASSWORD)")
	wsSlug := fs.String("workspace", "", "workspace slug (init only)")
	wsName := fs.String("workspace-name", "", "workspace display name (init only)")
	out := fs.String("output", "json", "output format: json")
	_ = fs.Parse(args)

	pw := *password
	if pw == "" {
		pw = os.Getenv("SUPERADE_PASSWORD")
	}
	if *email == "" || pw == "" {
		fatal(fmt.Errorf("%s: --email and --password (or SUPERADE_PASSWORD) required", mode))
	}
	if bootstrap && *wsSlug == "" {
		fatal(fmt.Errorf("init: --workspace required"))
	}

	path := "/api/v1/auth/login"
	body := map[string]string{"email": *email, "password": pw}
	if bootstrap {
		path = "/api/v1/auth/bootstrap"
		body["name"] = *name
		body["workspace_slug"] = *wsSlug
		body["workspace_name"] = *wsName
	}
	resp := postJSON(*server+path, body)

	var envelope struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp, &envelope); err != nil {
		fatal(fmt.Errorf("%s: unparsable response: %v", mode, err))
	}
	if envelope.Error != nil {
		fatal(fmt.Errorf("%s: %s: %s", mode, envelope.Error.Code, envelope.Error.Message))
	}
	var data authData
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		fatal(fmt.Errorf("%s: unexpected response shape: %v", mode, err))
	}
	if err := saveCreds(*server, data); err != nil {
		fatal(err)
	}
	_ = out // P1a 固定 JSON 输出（机器可读）
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"ok": true, "mode": mode, "user": data.User,
		"access_token":     data.Bundle.AccessToken, // agent-first：stdout 即凭据，文件同样可取
		"refresh_token":    data.Bundle.RefreshToken,
		"expires_in":       data.Bundle.ExpiresIn,
		"credentials_file": credsPath(),
	})
}

func postJSON(url string, body map[string]string) []byte {
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fatal(fmt.Errorf("request %s: %w", url, err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		fatal(err)
	}
	if resp.StatusCode >= 500 {
		fatal(fmt.Errorf("server error %d on %s", resp.StatusCode, url))
	}
	return data
}

type savedCreds struct {
	Server       string    `json:"server"`
	UserID       string    `json:"user_id"`
	Email        string    `json:"email"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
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
}

func saveCreds(server string, d authData) error {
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
		SavedAt: time.Now(),
	})
}

func envStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
