package service

// MISON-30：Gitee 适配的服务端到端验收（用现有 gitlab 骨架同构改写）：
// 建 PR（登记）→ pr_ref 回读 → 证据核验进 Review → 人合并门。
// 与 pr_pg_test.go 的区别：这里不注入行为替身，而是把真实的 vcs.Gitee 客户端
// 指向 httptest 假 Gitee v5 端点——请求形状、Bearer 凭据链路、ci_ref 来源
// 全部走真代码（契约形状另在 internal/vcs/gitee_test.go 钉死）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

const (
	giteeTestToken = "gitee-pass-token-test"
	giteeTestHead  = "sha-gitee-30"
)

// fakeGiteeServer 提供证据核验/合并门需要的最小 v5 端点集，并记录调用。
type fakeGiteeServer struct {
	mu     sync.Mutex
	auths  []string                    // 每次调用的 Authorization 头
	merges []string                    // "PUT /pulls/<n>"
	pulls  map[int64]map[string]any    // number -> pull JSON
	checks map[string][]map[string]any // sha -> check runs
	srv    *httptest.Server
}

func newFakeGiteeServer(t *testing.T) *fakeGiteeServer {
	t.Helper()
	f := &fakeGiteeServer{
		pulls:  map[int64]map[string]any{},
		checks: map[string][]map[string]any{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.mu.Unlock()
		p := r.URL.Path
		const repoRoot = "/api/v5/repos/acme/app"
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(p, repoRoot+"/pulls/") && strings.HasSuffix(p, "/merge"):
			f.mu.Lock()
			f.merges = append(f.merges, "PUT "+p)
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"merged": true})
		case r.Method == http.MethodGet && strings.HasPrefix(p, repoRoot+"/commits/") && strings.HasSuffix(p, "/check-runs"):
			sha := strings.TrimSuffix(strings.TrimPrefix(p, repoRoot+"/commits/"), "/check-runs")
			f.mu.Lock()
			runs := f.checks[sha]
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runs), "check_runs": runs})
		case r.Method == http.MethodGet && strings.HasPrefix(p, repoRoot+"/pulls/"):
			num, err := strconv.ParseInt(strings.TrimPrefix(p, repoRoot+"/pulls/"), 10, 64)
			f.mu.Lock()
			pull, ok := f.pulls[num]
			f.mu.Unlock()
			if err != nil || !ok {
				w.WriteHeader(404)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "404 Pull Request not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(pull)
		case r.Method == http.MethodGet && p == repoRoot:
			_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "acme/app", "human_name": "acme/app"})
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGiteeServer) seedPull(number int64, sha, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls[number] = map[string]any{
		"number": number, "state": state,
		"html_url": "https://gitee.com/acme/app/pulls/" + itoa(number),
		"head":     map[string]any{"sha": sha, "ref": "superade/run/x"},
		"base":     map[string]any{"ref": "main"},
	}
}

func (f *fakeGiteeServer) seedSuccessChecks(sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks[sha] = []map[string]any{{
		"id": 501, "name": "gitee-go/build", "head_sha": sha,
		"status": "completed", "conclusion": "success",
		"html_url": "https://gitee.com/acme/app/go/pipeline/executions/501",
	}}
}

func (f *fakeGiteeServer) snapshot() (auths, merges []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auths...), append([]string(nil), f.merges...)
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// newGiteeService 在标准 harness 上换装：真实 GitLab(未用)+真实 Gitee 客户端经
// vcs.Router 分派到假 Gitee 端点，凭据走 secret 信封（与 cmd/server 装配同构）。
func newGiteeService(t *testing.T) (*prHarness2, *fakeGiteeServer) {
	t.Helper()
	h := newHarness(t)
	api := newFakeGiteeServer(t)
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("D", 32)), 1)
	if err != nil {
		t.Fatalf("envelope: %v", err)
	}
	ctx := context.Background()
	if _, err := h.q.CreateEncryptionKey(ctx, sqlc.CreateEncryptionKeyParams{
		ID: "key-g30", Provider: "env", KeyVersion: 1, Alg: "AES-256-GCM", Active: true,
	}); err != nil {
		t.Fatalf("encryption key: %v", err)
	}
	ct, err := env.Encrypt("key-g30", []byte(" "+giteeTestToken+"\n"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := h.q.CreateSecret(ctx, sqlc.CreateSecretParams{
		ID: "sec-g30", WorkspaceID: h.ws, Name: "gitee-token", Ciphertext: ct, KeyID: "key-g30", Scope: "repo",
	}); err != nil {
		t.Fatalf("secret: %v", err)
	}
	secID := "sec-g30"
	if _, err := h.q.CreateRepo(ctx, sqlc.CreateRepoParams{
		ID: "repo-g30", WorkspaceID: h.ws, HostKind: "gitee", ExternalID: "acme/app",
		CloneUrl: api.srv.URL + "/acme/app.git", DefaultBranch: "main", AuthSecretID: &secID,
		EvidenceTrusted: true,
	}); err != nil {
		t.Fatalf("repo: %v", err)
	}
	gitee := &vcs.Gitee{HTTP: api.srv.Client()}
	svc, err := New(h.pool, h.appender(), Options{
		VCS:       vcs.NewRouter(vcs.NewGitLab(), gitee),
		VCSTokens: &SecretRepoTokenSource{Env: env},
		LeaseTTL:  45 * time.Second,
		Now:       h.clock.Now,
	})
	if err != nil {
		t.Fatalf("service: %v", err)
	}
	h.svc = svc
	return &prHarness2{harness: h, api: api, pid: ""}, api
}

// prHarness2 复用 gitlab 骨架里的 run 编排助手（认领/完成/取证），但 VCS 是真客户端。
type prHarness2 struct {
	*harness
	api *fakeGiteeServer
	pid string
}

func (p *prHarness2) startRun(ciMode string) (sqlc.Issue, sqlc.Run) {
	p.t.Helper()
	if p.pid == "" {
		p.pid = p.project().ID
	}
	iss := p.issueWith(p.user, p.pid, ciMode)
	run, _ := p.enqueue(p.user, iss.ID, "agent-1")
	return iss, run
}

// TestGiteeEvidenceReviewMergeE2E 钉死 gitee 版正路：登记 PR -> 服务端按 gitee v5
// 回读 PR tip 与 CI 结论 -> 证据核验进 Review（ci_ref 来自流水线页面而非调用方自称）
// -> 人过合并门（合并调用真实打到假端点，Bearer 带解密后的凭据）。
func TestGiteeEvidenceReviewMergeE2E(t *testing.T) {
	ctx := context.Background()
	p, api := newGiteeService(t)
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)

	// 未登记 PR：证据再全也不能进评审（与 gitlab 骨架同语义）。
	forged := goodEvidence()
	forged.HeadSHA = giteeTestHead
	if _, err := p.done(p.agent1, run.ID, epoch, forged); err == nil {
		t.Fatal("未登记 PR 的证据不得放行进评审")
	}
	epoch = p.resumeWorking(run.ID)

	// 建 PR（登记）：gitee PR URL。
	pr, replayed, err := p.svc.RegisterPR(ctx, p.agent1, run.ID, PRInput{
		RepoID: "repo-g30", URL: "https://gitee.com/acme/app/pulls/7",
		HeadSHA: giteeTestHead, BaseSHA: "sha-base", Reason: "对账导出",
	})
	if err != nil {
		t.Fatalf("register pr: %v", err)
	}
	if replayed || pr.Number != 7 || pr.HeadSha != giteeTestHead {
		t.Fatalf("pr = %+v", pr)
	}
	got, err := p.svc.GetPR(ctx, p.user, pr.ID)
	if err != nil || got.Url != "https://gitee.com/acme/app/pulls/7" {
		t.Fatalf("pr_ref 回读: %+v err=%v", got, err)
	}

	// 假 Gitee 侧：PR tip + 流水线 success。
	api.seedPull(7, giteeTestHead, "open")
	api.seedSuccessChecks(giteeTestHead)

	ev := goodEvidence()
	ev.HeadSHA = giteeTestHead
	ev.CIRef = "caller-self-claimed"
	rev, err := p.done(p.agent1, run.ID, epoch, ev)
	if err != nil {
		t.Fatalf("done: %v", err)
	}
	if rev.State != domain.RunReview || derefStr(rev.EvidenceVerifiedBy) != domain.VerifiedByCI {
		t.Fatalf("state=%s verified_by=%s", rev.State, derefStr(rev.EvidenceVerifiedBy))
	}
	doc := evidenceDoc(t, rev)
	if doc["ci_ref"] != "https://gitee.com/acme/app/go/pipeline/executions/501" {
		t.Fatalf("ci_ref 必须是 gitee check run 页面回读值, got %v", doc["ci_ref"])
	}
	if !p.mustPR2(pr.ID).HeadShaVerified {
		t.Fatal("核验通过后应标 head_sha_verified")
	}
	auths, _ := api.snapshot()
	if len(auths) < 2 {
		t.Fatalf("核验没有回读 gitee: auths=%v", auths)
	}
	for _, a := range auths {
		if a != "Bearer "+giteeTestToken {
			t.Fatalf("gitee 调用未带解密后的信封凭据: %q", a)
		}
	}

	// 合并门：先回读 tip，再 PUT merge。
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{ExpectedHeadSHA: giteeTestHead, Reason: "LGTM"}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	_, merges := api.snapshot()
	if len(merges) != 1 || merges[0] != "PUT /api/v5/repos/acme/app/pulls/7/merge" {
		t.Fatalf("merges = %v", merges)
	}

	// 凭据明文不进事件脊柱。
	for _, e := range p.events(p.ws) {
		if strings.Contains(string(e.Payload), giteeTestToken) || strings.Contains(derefStr(e.Reason), giteeTestToken) {
			t.Fatalf("审计泄漏凭据: %s", e.Verb)
		}
	}
}

func (p *prHarness2) mustPR2(prID string) sqlc.PrRef {
	p.t.Helper()
	pr, err := p.svc.GetPR(context.Background(), p.user, prID)
	if err != nil {
		p.t.Fatalf("get pr: %v", err)
	}
	return pr
}

// TestGiteeCINoneParity 钉死"ci_mode=ci|none 语义与 GitLab 完全一致"：
// none 降级走 daemon 隔离执行结论、零 VCS 调用、仍需人合并。
func TestGiteeCINoneParity(t *testing.T) {
	ctx := context.Background()
	p, api := newGiteeService(t)
	_, run := p.startRun("none")
	epoch := p.toWorking(run.ID)
	rev, err := p.done(p.agent1, run.ID, epoch, goodEvidence())
	if err != nil {
		t.Fatalf("done(none): %v", err)
	}
	if rev.State != domain.RunReview || derefStr(rev.EvidenceVerifiedBy) != domain.VerifiedByDaemon {
		t.Fatalf("none 降级应 verified_by=daemon: %+v", rev)
	}
	if auths, merges := api.snapshot(); len(auths) != 0 || len(merges) != 0 {
		t.Fatalf("ci_mode=none 不应有 gitee 调用: %v %v", auths, merges)
	}
	// 无登记 PR 时合并门同样拒绝（与 gitlab 一致，不因 host 变严或放松）。
	if _, _, err := p.svc.MergePR(ctx, p.user, "pr-none", MergePRInput{}); err == nil {
		t.Fatal("不存在的 PR 不应可合并")
	}
}

// TestGiteeHostKindInference 覆盖 repo 注册链路：PR 登记未显式给 host_kind 时，
// 按 URL host 推导 gitee（含 /pulls/N 尾段剥离），gitlab 行为不变。
func TestGiteeHostKindInference(t *testing.T) {
	ctx := context.Background()
	p, _ := newGiteeService(t)
	_, run := p.startRun("")
	p.toWorking(run.ID)
	pr, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID, PRInput{
		URL: "https://gitee.com/acme/widget/pulls/42", HeadSHA: "sha-x",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	repo, err := p.q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: p.ws, ID: pr.RepoID})
	if err != nil {
		t.Fatalf("get repo: %v", err)
	}
	if repo.HostKind != "gitee" || repo.ExternalID != "acme/widget" {
		t.Fatalf("按 URL 应推导为 gitee + owner/repo: %+v", repo)
	}
	// gitlab URL 维持原推导（回归保护）。
	_, run2 := p.startRun("")
	p.toWorking(run2.ID)
	pr2, _, err := p.svc.RegisterPR(ctx, p.agent1, run2.ID, PRInput{
		URL: "https://gitlab.example.com/g/p/-/merge_requests/9", HeadSHA: "sha-y",
	})
	if err != nil {
		t.Fatalf("register gl: %v", err)
	}
	repo2, err := p.q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: p.ws, ID: pr2.RepoID})
	if err != nil || repo2.HostKind != "gitlab" || repo2.ExternalID != "g/p" {
		t.Fatalf("gitlab 推导回归: %+v err=%v", repo2, err)
	}
}
