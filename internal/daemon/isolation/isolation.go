// Package isolation 提供任务空间的 OS 级最小隔离（MISON-12 / SPEC-P1-01 §4-6、
// SPEC-P1-03 §9）：每个 run 的工作目录独立、低权限（0700、按 workspace 分区，
// 同机两个 workspace 互不可见）；子进程环境变量按白名单洗除（daemon 进程的云
// 凭据/私人 token 绝不进 harness）；出网走进程内 CONNECT 代理，默认拒绝，只放行
// per-run allowlist（模型 API 域 + 所绑 VCS 域）；root 下可选降权运行。
//
// 边界（诚实声明）：非 root 时无法创建独立 uid，降权机制自动跳过并在 Applied()
// 里缺席；出网代理是协作式（harness 需尊重 *_PROXY），不是内核级强制 —— 内核级
// namespace/cgroup 强制属容器类 EnvProvider（P1b+），本包已按同一策略接口预留。
package isolation

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// 默认透传给子进程的最小环境集合。
var defaultEnvAllow = []string{"PATH", "HOME", "LANG", "LC_ALL", "TZ", "TMPDIR", "USER", "SHELL"}

// Policy 是一个 run 的隔离策略（零值不可用，用 New 校验）。
type Policy struct {
	Root        string   // 任务空间根目录（daemon 私有）
	WorkspaceID string   // 空间分区键
	RunID       string   // run 分区键
	EgressAllow []string // 出站主机：精确名、*.example.com、IP；空 = 全部拒绝
	EnvAllow    []string // 允许从 daemon 进程透传的变量名；空 = 默认最小集
	ExtraEnv    []string // 追加注入（key=value，如模型 API key 引用）
	RunUID      *uint32  // root 下以该 uid/gid 降权运行子进程；nil = 不降权
}

// Unit 是准备好的隔离工作目录与其配套资源。
type Unit struct {
	Dir string // 0700 工作目录（harness 的 cwd 与 HOME）
	// ChildEnv 是洗除后的子进程环境（含 *_PROXY 指向出网代理）。
	ChildEnv []string
	// ProcAttr 非 nil 时子进程按该属性降权（root-only）。
	ProcAttr *syscall.SysProcAttr

	proxy *EgressProxy
}

// New 校验必填并规范化 allowlist。
func New(p Policy) (Policy, error) {
	if strings.TrimSpace(p.Root) == "" {
		return p, errors.New("isolation: Root 必填")
	}
	if strings.TrimSpace(p.WorkspaceID) == "" || strings.TrimSpace(p.RunID) == "" {
		return p, errors.New("isolation: WorkspaceID 与 RunID 必填（分区即边界）")
	}
	if containsDotSegment(p.WorkspaceID) || containsDotSegment(p.RunID) {
		return p, errors.New("isolation: 分区键不允许路径片段")
	}
	if len(p.EnvAllow) == 0 {
		p.EnvAllow = defaultEnvAllow
	}
	return p, nil
}

func containsDotSegment(s string) bool {
	return s == "." || s == ".." || strings.ContainsAny(s, `/\`)
}

// PrepareUnit 建目录（0700）并按需启动出网代理。目录逃逸防护：结果路径必须
// 仍在 Root 之下（symlink 解析后同判），否则拒绝 —— 这是"读不到别的 workspace"
// 的物理前提。
//
// 返回 created 区分「本次新建」与「路径上已有目录」：既有目录可能是旧版本崩溃留下的
// 唯一现场（无清单、有内容），调用方据此决定能否写清单认领、失败时能否清理
// （MISON-40 F1：路径属于本 daemon 的布局 ≠ 目录是本 daemon 建的）。
func (p Policy) PrepareUnit() (*Unit, bool, error) {
	dir := filepath.Join(p.Root, p.WorkspaceID, p.RunID)
	absRoot, err := filepath.Abs(p.Root)
	if err != nil {
		return nil, false, err
	}
	// Root 尚未存在时 MkdirAll 创建；已存在则先解析 symlink 防 Root 本身被换走。
	if err := os.MkdirAll(absRoot, 0o700); err != nil {
		return nil, false, err
	}
	if real, rerr := filepath.EvalSymlinks(absRoot); rerr == nil {
		absRoot = real
	}
	created := false
	if _, serr := os.Lstat(dir); serr != nil {
		if !errors.Is(serr, os.ErrNotExist) {
			return nil, false, fmt.Errorf("isolation: 单元目录状态不可确认: %w", serr)
		}
		created = true
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, created, err
	}
	if real, rerr := filepath.EvalSymlinks(dir); rerr == nil {
		if !within(absRoot, real) {
			return nil, created, fmt.Errorf("isolation: 单元目录逸出 Root: %s", real)
		}
		dir = real
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, created, err
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, created, fmt.Errorf("isolation: 单元目录权限过宽: %o", perm)
	}
	u := &Unit{Dir: dir}
	if len(p.EgressAllow) > 0 {
		px, err := StartEgressProxy(p.EgressAllow)
		if err != nil {
			return nil, created, err
		}
		u.proxy = px
	}
	return u, created, nil
}

func within(root, target string) bool {
	t, err := filepath.Rel(root, target)
	return err == nil && t != ".." && !strings.HasPrefix(t, ".."+string(filepath.Separator))
}

// CloseProxy 只关出网代理、保留单元目录（幂等）。MISON-40 起目录回收按终态/保留窗口
// 口径由 daemon GC 负责（gc 包），代理关闭与目录删除解耦：runLoop 任何退出路径都要关代理，
// 但目录在非终态退出时要保留现场。
func (u *Unit) CloseProxy() {
	if u != nil && u.proxy != nil {
		u.proxy.Close()
	}
}

// Recycle 删除单元目录并关代理（幂等）。工作产物必须在回收前完成 push——
// 回收即销毁，对齐"每 run 独立工作副本 + 回收"的生命周期。
func (u *Unit) Recycle() error {
	if u == nil {
		return nil
	}
	u.CloseProxy()
	return os.RemoveAll(u.Dir)
}

// Env 返回洗除后的子进程环境：白名单透传 + HOME 指向单元目录 +
// 出网代理（若有）。daemon 进程的其余变量一律不进。
func (p Policy) Env(u *Unit) []string {
	out := make([]string, 0, len(p.EnvAllow)+len(p.ExtraEnv)+4)
	allow := map[string]bool{}
	for _, k := range p.EnvAllow {
		allow[k] = true
	}
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || !allow[k] {
			continue
		}
		if k == "HOME" {
			kv = "HOME=" + u.Dir
		}
		out = append(out, kv)
	}
	if !allow["HOME"] {
		out = append(out, "HOME="+u.Dir)
	}
	out = append(out, p.ExtraEnv...)
	if u.proxy != nil {
		px := u.proxy.URL()
		out = append(out, "HTTP_PROXY="+px, "HTTPS_PROXY="+px, "http_proxy="+px, "https_proxy="+px)
	}
	return out
}

// SysProcAttr 给出降权属性：仅当本进程是 root 且配置了 RunUID 时生效，
// 否则返回 nil（沿用 daemon 用户 —— 个人档默认非 root，daemon 用户本身就是低权身份）。
func (p Policy) SysProcAttr() *syscall.SysProcAttr {
	if p.RunUID == nil || os.Geteuid() != 0 {
		return nil
	}
	uid := *p.RunUID
	return &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
}

// Applied 报告本策略实际生效的机制集合（进 daemon 日志与能力上报，可审计）。
func (p Policy) Applied(u *Unit) []string {
	means := []string{"unit_dir_0700", "env_scrub"}
	if u != nil && u.proxy != nil {
		means = append(means, "egress_proxy")
	}
	if p.SysProcAttr() != nil {
		means = append(means, "privdrop_uid")
	}
	return means
}

// ------------------------------------------------------------------ egress

// EgressProxy 是进程内 CONNECT 出网代理：allowlist 外的目标一律 403。
// 匹配规则：精确主机名、"*.example.com"（含子域）、"example.com"（含子域匹配时
// 显式用通配写法）、IP 字面量。
type EgressProxy struct {
	srv  *http.Server
	ln   net.Listener
	host string
}

// StartEgressProxy 在 127.0.0.1 随机端口起代理。allow 为空视为误用（全拒应由
// 不启用代理+防火墙承担），返回错误。
func StartEgressProxy(allow []string) (*EgressProxy, error) {
	if len(allow) == 0 {
		return nil, errors.New("isolation: EgressAllow 为空")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	m := newAllowMatcher(allow)
	p := &EgressProxy{ln: ln, host: ln.Addr().String()}
	p.srv = &http.Server{
		Handler:           m,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

// URL 是可直接填进 *_PROXY 的地址。
func (p *EgressProxy) URL() string { return "http://" + p.host }

// Close 停代理。
func (p *EgressProxy) Close() {
	_ = p.srv.Close()
}

type allowMatcher struct {
	exact    map[string]bool
	wildcard []string
}

func newAllowMatcher(allow []string) *allowMatcher {
	m := &allowMatcher{exact: map[string]bool{}}
	for _, a := range allow {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" {
			continue
		}
		if strings.HasPrefix(a, "*.") {
			m.wildcard = append(m.wildcard, a[2:])
			continue
		}
		m.exact[a] = true
	}
	return m
}

func (m *allowMatcher) allows(host string) bool {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if m.exact[host] {
		return true
	}
	for _, w := range m.wildcard {
		if host == w || strings.HasSuffix(host, "."+w) {
			return true
		}
	}
	return false
}

func (m *allowMatcher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		m.serveConnect(w, r)
		return
	}
	// 明文 HTTP：只接受 absolute-form。
	target := r.URL.Host
	if target == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !m.allows(target) {
		http.Error(w, "egress denied", http.StatusForbidden)
		return
	}
	u := &url.URL{Scheme: "http", Host: target, Path: r.URL.Path, RawQuery: r.URL.RawQuery}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), r.Body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req.Header = r.Header.Clone()
	req.Header.Del("Proxy-Connection")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func (m *allowMatcher) serveConnect(w http.ResponseWriter, r *http.Request) {
	if !m.allows(r.Host) {
		http.Error(w, "egress denied", http.StatusForbidden)
		return
	}
	upstream, err := net.DialTimeout("tcp", r.Host, 10*time.Second)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "not supported", http.StatusInternalServerError)
		return
	}
	client, _, err := hj.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	go func() {
		defer client.Close()
		defer upstream.Close()
		_, _ = io.Copy(upstream, client)
	}()
	go func() {
		defer client.Close()
		defer upstream.Close()
		_, _ = io.Copy(client, upstream)
	}()
}

// ParseHostPort 给测试与调用方规范化 "host:port" 用。
func ParseHostPort(v string) (string, int, error) {
	h, ps, err := net.SplitHostPort(v)
	if err != nil {
		return "", 0, err
	}
	p, err := strconv.Atoi(ps)
	return h, p, err
}
