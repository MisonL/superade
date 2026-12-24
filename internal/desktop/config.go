package desktop

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Env 是只读环境视图（测试注入用）。
type Env interface{ Get(key string) string }

// OSEnv 读真实进程环境。
type OSEnv struct{}

func (OSEnv) Get(key string) string { return os.Getenv(key) }

// Flags 是桌面命令行的显式参数；空值表示未指定。
type Flags struct {
	DataDir    string
	ServerBin  string
	DaemonBin  string
	UIURL      string
	Frontend   string
	SkipDaemon bool
}

// Options 是解析后的桌面运行配置。路径均为绝对路径。
//
// 优先级统一为：显式 flag > 环境变量 > 默认值。配套二进制是「尽力解析」：
// 找不到时留空而不是报错——run 预检会以明确错误中止，doctor 则如实报告，
// 两个消费方对同一解析结果有不同的严格度。
type Options struct {
	DataDir        string
	LogsDir        string
	LockPath       string
	StatePath      string
	AgentTokenFile string
	KeyFile        string

	ServerBin string // 空 = 未找到
	DaemonBin string // 空 = 未找到

	// HTTPAddr 是传给 server 子进程的监听地址。桌面按「代码不出本机」
	// 强制回环主机：通配监听（":8080"、"0.0.0.0:…"）会被收敛为
	// 127.0.0.1 并记入 Notices，不静默改语义。
	HTTPAddr    string
	BaseURL     string
	DaemonWSURL string
	UIURL       string
	DatabaseURL string // 空 = 未配置（run 预检报错并给指引）
	Frontend    string // auto | webview | browser
	SkipDaemon  bool
	Notices     []string
}

const (
	// DefaultHTTPAddr 与 internal/config 的 server 默认端口一致（8080）。
	DefaultHTTPAddr = "127.0.0.1:8080"
	// DefaultUIURL 是 web/（Next）dev 的默认地址；生产托管位置不同时
	// 用 --ui-url / SUPERADE_DESKTOP_UI_URL 指过去。
	DefaultUIURL = "http://127.0.0.1:3000"
)

// ResolveDeps 注入宿主探测点，使 Resolve 可离线单测。
type ResolveDeps struct {
	LookPath func(file string) (string, error) // exec.LookPath
	Self     func() (string, error)            // os.Executable
	Exists   func(path string) bool            // 可执行普通文件
}

// DefaultResolveDeps 用真实文件系统与 PATH。
func DefaultResolveDeps() ResolveDeps {
	return ResolveDeps{
		LookPath: exec.LookPath,
		Self:     os.Executable,
		Exists:   defaultExists,
	}
}

func defaultExists(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return fi.Mode().Perm()&0o111 != 0
}

// Resolve 计算桌面运行配置。结构性错误（非法地址/URL、前端取值非法）直接
// 报错；「找不到二进制 / 未配置数据库」不算解析错误，交由调用方预检。
func Resolve(env Env, f Flags, d ResolveDeps) (Options, error) {
	o := Options{Frontend: FrontendAuto}

	dir := firstNonEmpty(f.DataDir, env.Get("SUPERADE_DESKTOP_DATA_DIR"))
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return o, fmt.Errorf("桌面数据目录默认位于用户主目录（~/.superade/desktop），当前无法解析主目录: %w；可用 --data-dir 或 SUPERADE_DESKTOP_DATA_DIR 指定", err)
		}
		dir = filepath.Join(home, ".superade", "desktop")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return o, fmt.Errorf("数据目录路径无法解析: %w", err)
	}
	o.DataDir = absDir
	o.LogsDir = filepath.Join(absDir, "logs")
	o.LockPath = filepath.Join(absDir, "desktop.lock")
	o.StatePath = filepath.Join(absDir, "runtime.json")
	o.AgentTokenFile = filepath.Join(absDir, "agent-token")
	// 密钥文件：显式 env 指向的文件优先；否则落在数据目录，首启自动生成。
	o.KeyFile = firstNonEmpty(env.Get("SUPERADE_KEY_FILE"), filepath.Join(absDir, "keys.json"))

	// server 监听地址：桌面场景强制回环主机（见 Options 注释）。
	httpAddr, notices, err := normalizeLoopbackAddr(env.Get("SUPERADE_HTTP_ADDR"), DefaultHTTPAddr)
	if err != nil {
		return o, err
	}
	o.Notices = append(o.Notices, notices...)
	o.HTTPAddr = httpAddr
	o.BaseURL = "http://" + httpAddr
	o.DaemonWSURL = "ws://" + httpAddr + "/api/v1/daemon/ws"

	ui := firstNonEmpty(f.UIURL, env.Get("SUPERADE_DESKTOP_UI_URL"), DefaultUIURL)
	if err := validateHTTPLocation(ui); err != nil {
		return o, fmt.Errorf("Web UI 地址非法 %q: %w", ui, err)
	}
	o.UIURL = strings.TrimRight(ui, "/")

	o.DatabaseURL = env.Get("SUPERADE_DATABASE_URL")

	pref := firstNonEmpty(f.Frontend, env.Get("SUPERADE_DESKTOP_FRONTEND"), FrontendAuto)
	switch pref {
	case FrontendAuto, FrontendWebview, FrontendBrowser:
		o.Frontend = pref
	default:
		return o, fmt.Errorf("--frontend 只能是 auto|webview|browser，收到 %q", pref)
	}
	o.SkipDaemon = f.SkipDaemon

	o.ServerBin = d.findExecutable(f.ServerBin, env.Get("SUPERADE_DESKTOP_SERVER_BIN"),
		[]string{"superade-server", "server"})
	o.DaemonBin = d.findExecutable(f.DaemonBin, env.Get("SUPERADE_DESKTOP_DAEMON_BIN"),
		[]string{"superade-daemon", "daemon"})
	return o, nil
}

// findExecutable 按 显式 flag > 显式 env > 桌面二进制同目录兄弟件 > PATH 的
// 顺序定位配套二进制（对应 `make build` 的 bin/ 布局与 dist/ 发布包布局）。
func (d ResolveDeps) findExecutable(explicit, envVal string, names []string) string {
	for _, p := range []string{explicit, envVal} {
		if p != "" {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	if self, err := d.Self(); err == nil && self != "" {
		dir := filepath.Dir(self)
		for _, n := range names {
			cand := filepath.Join(dir, n)
			if d.Exists(cand) {
				return cand
			}
		}
	}
	for _, n := range names {
		if p, err := d.LookPath(n); err == nil && p != "" {
			return p
		}
	}
	return ""
}

// normalizeLoopbackAddr 把 host:port 规范为带显式主机的监听地址。
// 空输入取默认值；通配主机（空、*、0.0.0.0、[::]）收敛到 127.0.0.1 并记
// notice；其他显式主机原样保留。
func normalizeLoopbackAddr(raw, def string) (string, []string, error) {
	in := strings.TrimSpace(raw)
	if in == "" {
		return def, nil, nil
	}
	host, port, err := net.SplitHostPort(in)
	if err != nil {
		return "", nil, fmt.Errorf("SUPERADE_HTTP_ADDR 非法 %q: %w（期望 host:port，如 127.0.0.1:8080）", raw, err)
	}
	if port == "" {
		return "", nil, fmt.Errorf("SUPERADE_HTTP_ADDR 缺端口 %q", raw)
	}
	switch host {
	case "", "*", "0.0.0.0", "[::]":
		return "127.0.0.1:" + port,
			[]string{fmt.Sprintf("SUPERADE_HTTP_ADDR=%s 是通配监听，桌面按「代码不出本机」收敛为 127.0.0.1:%s", raw, port)}, nil
	}
	return host + ":" + port, nil, nil
}

func validateHTTPLocation(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("协议需为 http/https")
	}
	if u.Host == "" {
		return errors.New("缺主机名")
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// KeyEnvReady 判断运行密钥是否已由环境提供（三者齐备才算）。缺一个都算
// 半配置状态：此时不自动生成密钥文件顶替，让调用方报错给人看。
func KeyEnvReady(env Env) bool {
	return env.Get("SUPERADE_KEY_JWT") != "" &&
		env.Get("SUPERADE_KEY_CHAIN") != "" &&
		env.Get("SUPERADE_KEY_DATA") != ""
}

// EnsureKeyFile 首启在数据目录生成 server 密钥文件（0600，三把 32 字节
// base64 key，格式同 internal/keystore 的 SUPERADE_KEY_FILE）。已存在的文件
// 原样保留、不覆盖。密钥只落本机，呼应「代码不出本机」的自托管语义。
func EnsureKeyFile(path string, rnd io.Reader) (created bool, err error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("检查密钥文件失败 %s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	encode := func() (string, error) {
		buf := make([]byte, 32)
		if _, err := io.ReadFull(rnd, buf); err != nil {
			return "", fmt.Errorf("生成密钥失败: %w", err)
		}
		return base64.StdEncoding.EncodeToString(buf), nil
	}
	out := map[string]string{}
	for _, name := range []string{"jwt", "chain", "data"} {
		v, err := encode()
		if err != nil {
			return false, err
		}
		out[name] = v
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// AgentToken 返回 embedded daemon 使用的 agent token：
// SUPERADE_AGENT_TOKEN 环境变量优先，其次数据目录下的 agent-token 文件（0600）。
// 文件存在但读失败/权限过宽按错误上抛，不静默当作未配置。
func AgentToken(env Env, o Options) (string, error) {
	if t := env.Get("SUPERADE_AGENT_TOKEN"); t != "" {
		return t, nil
	}
	raw, err := os.ReadFile(o.AgentTokenFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("读取 agent token 文件失败 %s: %w", o.AgentTokenFile, err)
	}
	if runtime.GOOS != "windows" {
		if fi, serr := os.Stat(o.AgentTokenFile); serr == nil && fi.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("%s 权限 %o 过宽（组/其他可读），请 chmod 600 或改用 SUPERADE_AGENT_TOKEN",
				o.AgentTokenFile, fi.Mode().Perm())
		}
	}
	return strings.TrimSpace(string(raw)), nil
}

// keyReader 是密钥随机源（crypto/rand；EnsureKeyFile 参数保留注入点给测试）。
func keyReader() io.Reader { return rand.Reader }
