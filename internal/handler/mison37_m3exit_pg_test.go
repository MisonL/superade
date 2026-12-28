package handler_test

// MISON-37（M3-H）M3 exit 联合验收（PG17）：一条链串起 M3-A/B/C/D/E/F 六个子交付，
// 全部 fake/httptest、无真实外部凭据（SPEC-P1-01 §7 M3）：
//
//	飞书群 @机器人消息（假长连接出口形状）→ 未绑定挂起 → 认领闭环（M3-C API）
//	→ 建 issue(source=im) + channel_binding(in)（M3-E）→ 指派 agent 起 run
//	→ 真实 daemon WS 走国产 CLI harness（M3-B qwen-code 假 CLI fixture，注册优先级
//	qwen 在前，服务端点名即 qwen-code）→ run 注入技能正文（M3-D，提示词落盘断言）
//	→ agent 登记 Gitee PR（M3-A，假 v5 端点）→ 服务端 CI 回读核验 head_sha → review
//	→ agent 无资格评审 403 → 人 approve（合并门回读 tip + PUT merge 打到假端点）
//	→ merged 回推原 chat/原话题 + 人私聊卡片（M3-F，假发送端点断言）。
//
// 同链钉死的验收断言（SPEC-P1-01 §5）：
//   - 未绑定身份不起 run；伪造 HTTP 事件 401 且入事件脊柱；重复消息不重复建 issue；
//   - 假 done 防线（daemon 自称成功但 VCS 回读失败的产出 → Blocked 不进 Review，
//     走第二条坏回读 run 钉死）；
//   - MISON-37 观测收口：superade_run_dispatch_total{harness}（国产 harness 占比）、
//     superade_vcs_readback_total{provider,outcome}（Gitee 回读失败）分标签入账；
//   - 全链审计链自洽。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/daemon"
	"github.com/superade/superade/internal/handler"
	"github.com/superade/superade/internal/harness"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/integration/feishu"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
	"github.com/superade/superade/migrations"
)

const (
	m37AppID     = "cli_m37"
	m37AppSecret = "m37-app-pass-test" // 假凭据带 *pass*test* 标记（CONTRIBUTING 密钥扫描口径）
	m37BotOpenID = "ou_m37_bot"
	m37ChatID    = "oc_m37chat"
	m37MessageID = "om_m37msg1"
	m37RepoID    = "repo-m37"
)

// m37Platform 扮演飞书开放平台（入站自检 + 回推发送的假端点）。
type m37Platform struct {
	mu      sync.Mutex
	sends   []map[string]any // /open-apis/im/v1/messages（私聊）
	replies []map[string]any // /open-apis/im/v1/messages/{id}/reply（群话题回推）
	paths   []string
	tokens  int
}

func (p *m37Platform) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			if body["app_id"] != m37AppID || body["app_secret"] != m37AppSecret {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 10003, "msg": "bad credential"})
				return
			}
			p.tokens++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "ok", "tenant_access_token": "t-m37-fake", "expire": 7200})
		case r.URL.Path == "/open-apis/bot/v3/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "bot": map[string]any{
				"open_id": m37BotOpenID, "app_name": "SuperADE助手", "activate_status": 2}})
		case r.URL.Path == "/callback/ws/endpoint":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
				"URL": "wss://msg-fake.m37.example/ws?service_id=1"}})
		case r.URL.Path == "/open-apis/im/v1/messages":
			p.sends = append(p.sends, map[string]any{"query": r.URL.RawQuery, "body": body})
			p.paths = append(p.paths, r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"message_id": "om_m37_sent"}})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") && strings.HasSuffix(r.URL.Path, "/reply"):
			p.replies = append(p.replies, map[string]any{"path": r.URL.Path, "body": body})
			p.paths = append(p.paths, r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"message_id": "om_m37_reply"}})
		default:
			w.WriteHeader(404)
		}
	}
}

func (p *m37Platform) snapshot() (sends, replies []map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]map[string]any{}, p.sends...), append([]map[string]any{}, p.replies...)
}

// m37Gitee 是 Gitee v5 假端点：证据核验的 PR tip / check-runs 回读 + 合并门 PUT。
type m37Gitee struct {
	mu      sync.Mutex
	pulls   map[int64]map[string]any
	checks  map[string][]map[string]any
	failPrs map[int64]bool // number → 回读 500（模拟 Gitee 侧故障）
	merges  []string
	reads   int
}

func newM37Gitee() *m37Gitee {
	return &m37Gitee{
		pulls: map[int64]map[string]any{}, checks: map[string][]map[string]any{},
		failPrs: map[int64]bool{},
	}
}

func (g *m37Gitee) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const root = "/api/v5/repos/acme/app"
		p := r.URL.Path
		g.mu.Lock()
		defer g.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && p == root:
			_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "acme/app", "human_name": "acme/app"})
		case r.Method == http.MethodGet && strings.HasPrefix(p, root+"/pulls/"):
			g.reads++
			num, err := parseInt64(strings.TrimPrefix(p, root+"/pulls/"))
			if err != nil {
				w.WriteHeader(404)
				return
			}
			if g.failPrs[num] {
				w.WriteHeader(500)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "gitee upstream error"})
				return
			}
			pull, ok := g.pulls[num]
			if !ok {
				w.WriteHeader(404)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "404 Pull Request not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(pull)
		case r.Method == http.MethodPut && strings.HasPrefix(p, root+"/pulls/") && strings.HasSuffix(p, "/merge"):
			g.merges = append(g.merges, "PUT "+p)
			_ = json.NewEncoder(w).Encode(map[string]any{"merged": true})
		case r.Method == http.MethodGet && strings.HasPrefix(p, root+"/commits/") && strings.HasSuffix(p, "/check-runs"):
			g.reads++
			sha := strings.TrimSuffix(strings.TrimPrefix(p, root+"/commits/"), "/check-runs")
			runs := g.checks[sha]
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "check_runs": runs})
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}
}

func parseInt64(s string) (int64, error) {
	var n int64
	_, err := fmt.Sscan(s, &n)
	return n, err
}

func (g *m37Gitee) seedPull(num int64, sha string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pulls[num] = map[string]any{
		"number": num, "state": "open",
		"html_url": fmt.Sprintf("https://gitee.com/acme/app/pulls/%d", num),
		"head":     map[string]any{"sha": sha, "ref": "superade/run/x"},
		"base":     map[string]any{"ref": "main"},
	}
	g.checks[sha] = []map[string]any{{
		"id": 701, "name": "gitee-go/build", "head_sha": sha,
		"status": "completed", "conclusion": "success",
		"html_url": "https://gitee.com/acme/app/go/pipeline/executions/701",
	}}
}

func (g *m37Gitee) failPull(num int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failPrs[num] = true
}

func (g *m37Gitee) snap() (reads int, merges []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reads, append([]string{}, g.merges...)
}

type fixtureM37 struct {
	*fixture
	domain   *service.Service
	platform *m37Platform
	gitee    *m37Gitee
	giteeURL string
}

// newFixtureM37 与生产 main 同构装配：VCS router 指假 Gitee、FeishuBaseURL 指假开放平台、
// 密钥信封 + 指标 + daemon hub 同一套；PG17 每测试独立 schema。
func newFixtureM37(t *testing.T) *fixtureM37 {
	t.Helper()
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	schema := fmt.Sprintf("m37test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool, migrations.Dir(), ".", true); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		c2, cancel2 := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel2()
		_, _ = admin.Exec(c2, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		admin.Close(c2)
	})

	iss, err := identity.NewTokenIssuer([]byte(strings.Repeat("J", 32)))
	if err != nil {
		t.Fatal(err)
	}
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("D", 32)), 1)
	if err != nil {
		t.Fatal(err)
	}
	m := observability.NewMetrics()
	chain := &audit.Appender{Key: []byte(strings.Repeat("C", 32)), OnAppend: m.ObserveAuditAppend}
	idsvc, err := identity.NewService(identity.Deps{Pool: pool, Issuer: iss, Envelope: env, Chain: chain})
	if err != nil {
		t.Fatal(err)
	}
	gate := authz.RBAC{}
	ov, err := service.NewOverride(pool, gate, chain)
	if err != nil {
		t.Fatal(err)
	}
	platform := &m37Platform{}
	apiSrv := httptest.NewServer(platform.handler())
	t.Cleanup(apiSrv.Close)
	gitee := newM37Gitee()
	giteeSrv := httptest.NewServer(gitee.handler())
	t.Cleanup(giteeSrv.Close)

	hub := handler.NewDaemonHub(nil)
	domain, err := service.New(pool, chain, service.Options{
		Steer:                hub,
		VCS:                  vcs.NewRouter(nil, &vcs.Gitee{HTTP: giteeSrv.Client()}),
		Secrets:              &service.EnvelopeSecrets{Env: env},
		Metrics:              m,
		FeishuBaseURL:        apiSrv.URL,
		FeishuCoalesceWindow: time.Millisecond, // 联合链里逐事件结算，不做并条窗口等待
	})
	if err != nil {
		t.Fatal(err)
	}
	hub.SetService(domain)
	ov.SetIssueContextSink(domain)
	h, err := handler.New(handler.Deps{Identity: idsvc, Issuer: iss, Gate: gate, Override: ov, Domain: domain, Hub: hub, Metrics: m})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.Register(mux)
	srv := httptest.NewServer(observability.Wrap(mux, m))
	t.Cleanup(srv.Close)
	base := &fixture{t: t, srv: srv, pool: pool, iss: iss, chain: chain, q: sqlc.New(pool), h: h, metrics: m}
	return &fixtureM37{fixture: base, domain: domain, platform: platform, gitee: gitee, giteeURL: giteeSrv.URL}
}

func m37Event(eventID, messageID, unionID, text string, mentionBot bool) feishu.Event {
	ev := feishu.Event{
		EventID: eventID, EventType: "im.message.receive_v1", AppID: m37AppID,
		Sender: feishu.Sender{UnionID: unionID, OpenID: "ou_" + unionID, SenderType: "user"},
	}
	ev.Message = feishu.Message{
		MessageID: messageID, ChatID: m37ChatID, ChatType: "group", Type: "text", Text: text,
	}
	if mentionBot {
		ev.Message.MentionOpenIDs = []string{m37BotOpenID}
		ev.Message.MentionsNonEmployee = true
	}
	return ev
}

func (f *fixtureM37) rawInbound(body string, headers map[string]string) envResp {
	f.t.Helper()
	req, err := http.NewRequest("POST", f.srv.URL+"/api/v1/integrations/feishu/events", strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var flat map[string]any
	if json.Unmarshal(raw, &flat) != nil {
		flat = map[string]any{}
	}
	if d, ok := flat["data"].(map[string]any); ok && d != nil {
		return envResp{Status: resp.StatusCode, Data: d}
	}
	return envResp{Status: resp.StatusCode, Data: flat}
}

// m37Counter 汇总某指标名下所有标签组合的计数值（key 为标签值按 | 拼接）。
func m37Counter(t *testing.T, m *observability.Metrics, name string) map[string]int {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, metric := range mf.GetMetric() {
			var vals []string
			for _, l := range metric.GetLabel() {
				vals = append(vals, l.GetValue())
			}
			out[strings.Join(vals, "|")] += int(metric.GetCounter().GetValue())
		}
	}
	return out
}

// m37FakeQwen 写一个 qwen-code 假 CLI：读 stdin 提示词落盘（断言技能注入），
// 输出 0.30.0 实测 stream-json 事件（init/assistant/result+usage）。
func m37FakeQwen(t *testing.T, promptFile string) string {
	t.Helper()
	script := `#!/bin/sh
case "$1" in
  --version) echo "0.30.0-fake"; exit 0 ;;
esac
cat > "` + promptFile + `"
echo '{"type":"system","subtype":"init","uuid":"u1","session_id":"qsess-m37","model":"qwen3-coder","tools":["read_file"],"mcp_servers":[]}'
echo '{"type":"assistant","uuid":"u2","session_id":"qsess-m37","message":{"role":"assistant","model":"qwen3-coder","content":[{"type":"text","text":"先看收银机日志"},{"type":"tool_use","name":"run_shell_command"}],"usage":{"input_tokens":40,"output_tokens":8}}}'
echo '{"type":"result","subtype":"success","uuid":"u3","session_id":"qsess-m37","is_error":false,"terminal_reason":"completed","num_turns":2,"result":"完成：已定位根因并提交改动","usage":{"input_tokens":120,"output_tokens":34,"cache_read_input_tokens":56},"permission_denials":[]}'
`
	path := filepath.Join(t.TempDir(), "fake-qwen")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake qwen: %v", err)
	}
	return path
}

// m37WaitRunState 轮询 run 到目标状态（或任一终止态），返回最终状态。
func m37WaitRunState(t *testing.T, f *fixtureM37, wsID, runID string, want string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var state string
	for time.Now().Before(deadline) {
		row, err := f.q.GetRun(context.Background(), sqlc.GetRunParams{WorkspaceID: wsID, ID: runID})
		if err == nil {
			state = row.State
			if state == want || state == "blocked" || state == "failed" || state == "merged" {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if state != want {
		t.Fatalf("run %s 状态 = %s, want %s", runID, state, want)
	}
	return state
}

func TestMison37M3ExitJointE2E(t *testing.T) {
	f := newFixtureM37(t)
	ctx := context.Background()
	owner, _, wsID := f.bootstrap("boss@m37.cn", "m37joint")

	// 外部来件人（待认领→认领到 carol）与指派执行的数字员工。
	carolTok := f.inviteAndLogin(owner, wsID, "carol@m37.cn", "member")
	carolID := f.userIDByEmail("m37joint", "carol@m37.cn")
	agentID := f.seedAgent(wsID, "Ada")
	agentTok := agentToken(t, f.fixture, owner, wsID, agentID)

	// 项目（飞书群绑定目标）+ Gitee 仓库行（API 根指向假 v5 端点）。
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO project (id, workspace_id, name, slug) VALUES ('prj_m37',$1,'门店收银系统','m37-store')`, wsID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO repo (id, workspace_id, host_kind, external_id, clone_url, default_branch)
		 VALUES ($1,$2,'gitee','acme/app',$3,'main')`, m37RepoID, wsID, f.giteeBase(t)); err != nil {
		t.Fatal(err)
	}

	// --- (1) 飞书集成配置（M3-E 配置面）+ 连通性自检置 active（三步真实外呼假平台）。
	f.mustStatus(f.call("PUT", "/api/v1/integrations/feishu", owner, wsID, map[string]any{
		"app_id": m37AppID, "app_secret": m37AppSecret,
		"chat_bindings": []map[string]any{{"chat_id": m37ChatID, "project_id": "prj_m37"}},
	}), http.StatusOK)
	f.mustStatus(f.call("POST", "/api/v1/integrations/feishu/verify", owner, wsID, nil), http.StatusOK)
	var integrationID string
	if err := f.pool.QueryRow(ctx,
		`SELECT id FROM integration WHERE workspace_id=$1 AND provider='feishu' AND status='active'`, wsID).Scan(&integrationID); err != nil {
		t.Fatalf("integration 未激活: %v", err)
	}

	// --- (2) 未绑定身份来件 → pending_claim，不建单也不起 run（验收断言）。
	first := m37Event("ev_m37_1", m37MessageID, "on_carol37", "帮我修下收银机\n验收：给出根因与修复", true)
	res, err := f.domain.IngestFeishuEvent(ctx, integrationID, first)
	if err != nil || res.Verdict != "pending_claim" || res.IssueID != "" {
		t.Fatalf("unbound ingest = %+v err=%v, want pending_claim 无 issue", res, err)
	}
	f.mustRunCount(wsID, 0)
	f.mustIssueCount(wsID, 0)

	// --- (3) 伪造 HTTP 事件 → 401 且入事件脊柱（回调安全）。
	forged := f.rawInbound(`{"event":"im.message.receive_v1","external_user_id":"on_carol37"}`, map[string]string{
		"X-Signature":       "sha256=" + strings.Repeat("f", 64),
		"X-Event-Timestamp": fmt.Sprintf("%d", time.Now().Unix()),
		"X-Event-Id":        "http_m37_forged",
	})
	if forged.Status != http.StatusUnauthorized || forged.Data["error"] != "signature_invalid" {
		t.Fatalf("伪造事件应 401 signature_invalid: %+v", forged)
	}

	// --- (4) 认领队列（M3-C API）：列表可见 → 绑定到 carol。
	lc := f.call("GET", "/api/v1/pending-claims?provider=feishu&status=pending", owner, wsID, nil)
	f.mustStatus(lc, http.StatusOK)
	var claimID string
	for _, raw := range lc.Data["items"].([]any) {
		it := raw.(map[string]any)
		if it["external_user_id"] == "on_carol37" {
			claimID, _ = it["id"].(string)
		}
	}
	if claimID == "" {
		t.Fatalf("pending-claims 列表缺 on_carol37: %v", lc.Data)
	}
	f.mustStatus(f.call("POST", "/api/v1/pending-claims/"+claimID+"/claim", owner, wsID,
		map[string]any{"user_id": carolID}), http.StatusOK)

	// --- (5) 绑定后重投（新 event_id）→ 建 issue(source=im) + channel_binding(in)。
	bound := m37Event("ev_m37_2", m37MessageID, "on_carol37", "帮我修下收银机\n验收：给出根因与修复", true)
	res, err = f.domain.IngestFeishuEvent(ctx, integrationID, bound)
	if err != nil || res.Verdict != "accept" || res.IssueID == "" {
		t.Fatalf("bound ingest = %+v err=%v, want accept+issue", res, err)
	}
	issueID := res.IssueID
	iss, err := f.q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: issueID})
	if err != nil {
		t.Fatal(err)
	}
	if iss.Source != "im" || iss.Title != "帮我修下收银机" || iss.CiMode != "ci" ||
		derefStrS(iss.OriginatorUserID) != carolID || derefStrS(iss.ProjectID) != "prj_m37" {
		t.Fatalf("issue = %+v（期望 source=im / originator=carol / project / ci_mode=ci）", iss)
	}

	// --- (6) 重复消息（新 event_id 同 message_id）→ duplicate，不重复建 issue。
	dup, err := f.domain.IngestFeishuEvent(ctx, integrationID,
		m37Event("ev_m37_3", m37MessageID, "on_carol37", "帮我修下收银机\n验收：给出根因与修复", true))
	if err != nil || dup.Verdict != "duplicate" {
		t.Fatalf("same-message replay = %+v err=%v", dup, err)
	}
	f.mustIssueCount(wsID, 1)

	// --- (7) 技能绑定（M3-D）：run 注入正文经真实 daemon 到 harness 提示词。
	sk := f.call("POST", "/api/v1/skills", owner, wsID, map[string]any{
		"name": "收银排障手册", "description": "门店收银机故障排查",
		"content": "M37-SKILL-MARKER：先看收银机日志，再核对打印机与小票模板。",
	})
	f.mustStatus(sk, http.StatusCreated)
	skillID := sk.Data["id"].(string)
	f.mustStatus(f.call("PUT", "/api/v1/agents/"+agentID+"/skills", owner, wsID,
		map[string]any{"skill_ids": []string{skillID}}), http.StatusOK)

	// carol 开启飞书私聊偏好（回推行在业务事务里按当时 pref 判定，必须先开）。
	f.mustStatus(f.call("PUT", "/api/v1/notifications/prefs", carolTok, wsID,
		map[string]any{"channel": "feishu", "kind": "*", "enabled": true}), http.StatusOK)

	// --- (8) 本地 git 仓库（daemon 的 RepoDir）与确定性 head：假 CLI 不提交，worktree HEAD
	// 即仓库 HEAD 的 sha——证据 head_sha 由测试在开跑前即可预知。
	repoDir := gitRepo(t)
	headSHA := strings.TrimSpace(execOut(t, "git", "-C", repoDir, "rev-parse", "HEAD"))

	// --- (9) 指派 agent 起 run（API），agent 登记 Gitee PR（M3-A）并预置假 Gitee 侧 CI 绿。
	rr := f.call("POST", "/api/v1/runs", owner, wsID, map[string]any{"issue_id": issueID, "agent_id": agentID})
	f.mustStatus(rr, http.StatusCreated)
	runA := rr.Data["id"].(string)
	prA := f.call("POST", "/api/v1/runs/"+runA+"/pr", agentTok, wsID, map[string]any{
		"repo_id": m37RepoID, "url": "https://gitee.com/acme/app/pulls/7",
		"head_sha": headSHA, "base_sha": headSHA, "reason": "修复收银机报错",
	})
	f.mustStatus(prA, http.StatusCreated)
	prAID := prA.Data["id"].(string)
	f.gitee.seedPull(7, headSHA)

	// --- (10) 真实 daemon WS：registry 注册优先级 qwen-code 在前（国产 CLI 为第一选型），
	// 服务端 run.prepare 点名 qwen-code，假 qwen CLI 跑完上报事件/用量/证据。
	promptFile := filepath.Join(t.TempDir(), "qwen-prompt.txt")
	reg := harness.NewRegistry()
	reg.Register(harness.QwenCodeAdapter{ExecPath: m37FakeQwen(t, promptFile)})
	reg.Register(harness.ClaudeCodeAdapter{ExecPath: writeFakeClaude(t)})
	wsURL := "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/api/v1/daemon/ws"
	m37WorkRoot := t.TempDir()
	client, err := daemon.New(daemon.Config{
		ServerURL: wsURL, Token: agentTok, WorkspaceID: wsID,
		RuntimeName: "rt-m37", Slots: 1, Registry: reg, HarnessName: "auto",
		Workdir: m37WorkRoot, RepoDir: repoDir, TestCmd: "true",
		IdleTimeout: 30 * time.Second, WallTimeout: 30 * time.Second,
		HeartbeatEvery: 200 * time.Millisecond, ReconnectBackoff: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	dctx, dcancel := context.WithCancel(context.Background())
	defer dcancel()
	go func() { _ = client.Run(dctx) }()
	// MISON-40：runA 终态（review）后工作副本应被 daemon 回收；收尾前先等回收落定
	// （异步 git 操作与 t.TempDir 清理抢同一 .git 会假失败），runB 的 blocked 副本另行断言。
	t.Cleanup(func() { waitWorkcopyReclaimed(t, m37WorkRoot, repoDir, runA) })

	// --- (11) 国产 harness 跑完 → Gitee CI 回读核验 head_sha → 进待评审（review）。
	m37WaitRunState(t, f, wsID, runA, "review")
	got, err := f.q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: runA})
	if err != nil {
		t.Fatal(err)
	}
	if derefStrS(got.EvidenceVerifiedBy) != "ci" || derefStrS(got.EvidenceHeadSha) != headSHA {
		t.Fatalf("证据核验 = verified_by:%q head:%q, want ci + %s",
			derefStrS(got.EvidenceVerifiedBy), derefStrS(got.EvidenceHeadSha), headSHA)
	}
	if !strings.Contains(string(got.Evidence), "gitee.com/acme/app/go/pipeline/executions/701") {
		t.Fatalf("ci_ref 应取 Gitee check run 页面回读值: %s", got.Evidence)
	}
	var verified bool
	if err := f.pool.QueryRow(ctx,
		`SELECT head_sha_verified FROM pr_ref WHERE workspace_id=$1 AND id=$2`, wsID, prAID).Scan(&verified); err != nil {
		t.Fatal(err)
	}
	if !verified {
		t.Fatal("核验通过后 PR 应标 head_sha_verified")
	}
	// 技能注入正文确实进了发给 harness 的提示词（M3-D 经真实 daemon 链路）。
	pb, rerr := os.ReadFile(promptFile)
	if rerr != nil {
		t.Fatalf("读 qwen 提示词落盘失败: %v", rerr)
	}
	if !strings.Contains(string(pb), "M37-SKILL-MARKER") || !strings.Contains(string(pb), "帮我修下收银机") {
		t.Fatalf("提示词缺技能注入或 issue 正文: %s", pb)
	}

	// --- (12) 回推（M3-F）：进评审节点回原 chat/原话题；carol 已开飞书私聊偏好 → 收 DM。
	sender := service.NewFeishuSender(f.domain, service.SenderOptions{})
	if settled, perr := sender.PumpOnce(ctx); perr != nil || settled < 2 {
		t.Fatalf("评审回推泵: settled=%d err=%v, want >=2（群话题 + 私聊）", settled, perr)
	}
	sends, replies := f.platform.snapshot()
	if len(replies) < 1 || replies[0]["path"] != "/open-apis/im/v1/messages/"+m37MessageID+"/reply" {
		t.Fatalf("群回推未落原话题: %v", replies)
	}
	if len(sends) < 1 || !strings.Contains(fmt.Sprint(sends[0]["query"]), "union_id") ||
		!strings.Contains(fmt.Sprint(sends[0]["body"]), "on_carol37") {
		t.Fatalf("私聊回推目标错: %v", sends)
	}
	if bodyText := m37PlatformText(sends, replies); !strings.Contains(bodyText, "待评审") ||
		!strings.Contains(bodyText, "#1") {
		t.Fatalf("回推文案缺待评审/#1: %s", bodyText)
	}

	// --- (13) 评审门：agent token 403；人 approve → 合并门回读 tip + PUT merge 打假 Gitee → merged。
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runA+"/review", agentTok, wsID,
		map[string]any{"decision": "approve"}), http.StatusForbidden)
	ap := f.call("POST", "/api/v1/runs/"+runA+"/review", owner, wsID,
		map[string]any{"decision": "approve", "expected_head_sha": headSHA, "reason": "LGTM"})
	f.mustStatus(ap, http.StatusOK)
	if ap.Data["state"] != "merged" {
		t.Fatalf("approve 后 state = %v, want merged", ap.Data["state"])
	}
	_, merges := f.gitee.snap()
	if len(merges) != 1 || merges[0] != "PUT /api/v5/repos/acme/app/pulls/7/merge" {
		t.Fatalf("合并门未把 merge 打到假 Gitee: %v", merges)
	}
	// merged 节点回推（同 chat 话题）。
	if settled, perr := sender.PumpOnce(ctx); perr != nil || settled < 1 {
		t.Fatalf("merged 回推泵: settled=%d err=%v", settled, perr)
	}
	_, replies = f.platform.snapshot()
	if !strings.Contains(m37PlatformText(nil, replies), "已合并完成") {
		t.Fatalf("merged 回推文案缺失: %v", replies)
	}

	// --- (14) 假 done 防线 + Gitee 回读失败指标：第二个 run 的 PR 回读 500（VCS 故障），
	// daemon 自称成功但服务端核验不过 → Blocked，绝不进 Review。
	ib := f.call("POST", "/api/v1/issues", owner, wsID, map[string]any{
		"project_id": "prj_m37", "title": "收银机退货小票打印", "ci_mode": "ci",
	})
	f.mustStatus(ib, http.StatusCreated)
	issueB := ib.Data["id"].(string)
	rb := f.call("POST", "/api/v1/runs", owner, wsID, map[string]any{"issue_id": issueB, "agent_id": agentID})
	f.mustStatus(rb, http.StatusCreated)
	runB := rb.Data["id"].(string)
	f.mustStatus(f.call("POST", "/api/v1/runs/"+runB+"/pr", agentTok, wsID, map[string]any{
		"repo_id": m37RepoID, "url": "https://gitee.com/acme/app/pulls/8",
		"head_sha": headSHA, "base_sha": headSHA,
	}), http.StatusCreated)
	f.gitee.failPull(8)

	m37WaitRunState(t, f, wsID, runB, "blocked")
	gotB, err := f.q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: runB})
	if err != nil {
		t.Fatal(err)
	}
	if gotB.EvidenceVerifiedBy != nil && *gotB.EvidenceVerifiedBy == "ci" {
		t.Fatalf("回读失败不得标 ci 核验通过: %+v", gotB)
	}

	// MISON-40 反向口径：blocked 不是终态（run.done 被证据门拒），daemon 保留工作副本现场——
	// 等人答复续跑复用同一副本（MISON-11「blocked 保留 active」），不在此处回收。
	m37Real := m37WorkRoot
	if rr, rerr := filepath.EvalSymlinks(m37WorkRoot); rerr == nil {
		m37Real = rr
	}
	if _, serr := os.Stat(filepath.Join(m37Real, runB)); serr != nil {
		t.Fatalf("blocked 的工作副本应保留现场（续跑复用同一副本）: %v", serr)
	}
	if _, serr := os.Stat(filepath.Join(m37Real, runB) + ".superade-workcopy.json"); serr != nil {
		t.Fatalf("blocked 的归属清单应保留: %v", serr)
	}

	// --- (15) 观测收口（MISON-37）：指标按有限枚举标签入账。
	dispatch := m37Counter(t, f.metrics, "superade_run_dispatch_total")
	if dispatch["qwen-code"] < 2 {
		t.Fatalf("run_dispatch{qwen-code} = %v, want >=2（两条 run 都点名国产 harness）", dispatch)
	}
	// m37Counter 的 key 是标签值按标签名（op|outcome|provider）字典序拼接——
	// Prometheus DTO 的 label 集按名排序返回。
	readback := m37Counter(t, f.metrics, "superade_vcs_readback_total")
	if readback["pr_tip|ok|gitee"] < 1 || readback["ci_pipeline|ok|gitee"] < 1 {
		t.Fatalf("vcs_readback ok 计数缺: %v", readback)
	}
	if readback["pr_tip|error|gitee"] < 1 {
		t.Fatalf("vcs_readback{gitee,pr_tip,error} 未入账（Gitee 回读失败）: %v", readback)
	}
	feishuOut := m37Counter(t, f.metrics, "superade_feishu_outbound_total")
	if feishuOut["sent|chat"] < 2 {
		t.Fatalf("feishu_outbound chat sent = %v, want >=2（待评审 + 已合并）", feishuOut)
	}
	inbound := inboundFeishuLabels(t, f.metrics)
	for _, l := range []string{"pending_claim", "accept", "duplicate"} {
		if inbound[l] == 0 {
			t.Fatalf("inbound feishu 指标缺 %s: %v", l, inbound)
		}
	}

	// --- (16) 事件脊柱：伪造拒绝与各关键判定留痕，链自洽。
	events, err := f.q.ListAuditEvents(ctx, sqlc.ListAuditEventsParams{WorkspaceID: wsID, Seq: 0, Limit: 2000})
	if err != nil {
		t.Fatal(err)
	}
	verbs := map[string]int{}
	for _, e := range events {
		verbs[e.Verb]++
	}
	for _, v := range []string{"inbound.pending_claim", "inbound.accept", "inbound.reject",
		"external_identity.bind", "integration.config", "integration.verify", "pr.create", "run.merge"} {
		if verbs[v] == 0 {
			t.Fatalf("审计动词缺失 %s: %v", v, verbs)
		}
	}
	if _, err := f.chain.VerifyWorkspace(ctx, f.q, wsID, 0, 0); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
}

func m37PlatformText(sends, replies []map[string]any) string {
	var sb strings.Builder
	for _, m := range append(append([]map[string]any{}, sends...), replies...) {
		b, _ := json.Marshal(m)
		sb.Write(b)
		sb.WriteString("\n")
	}
	return sb.String()
}

func (f *fixtureM37) giteeBase(t *testing.T) string {
	t.Helper()
	// 仓库 clone_url 指向假 Gitee server；BaseURLFromCloneURL 反推回 API 根。
	return f.giteeURL + "/acme/app.git"
}

func (f *fixtureM37) mustRunCount(wsID string, want int) {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM run WHERE workspace_id=$1`, wsID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	if n != want {
		f.t.Fatalf("run 数 = %d, want %d", n, want)
	}
}

func (f *fixtureM37) mustIssueCount(wsID string, want int) {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM issue WHERE workspace_id=$1 AND source='im'`, wsID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	if n != want {
		f.t.Fatalf("im issue 数 = %d, want %d", n, want)
	}
}

func execOut(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := execCommand(name, args...).Output()
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	return string(out)
}
