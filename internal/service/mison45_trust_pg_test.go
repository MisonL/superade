package service

// MISON-45（关键路径证据与分级的受信源）：agent 在 PR 登记时自建的 repo 行
// （host 由自带 URL 决定、无凭据、从未被管理员核验）不得成为 CI 证据回读与验收门
// 分级的可信源。本文件钉三条：
//  1. 假 host 伪造 pipeline=success 的完整绕过链：登记即 unknown（且服务端根本不去
//     问它要变更清单）、证据拒绝（repo_untrusted，拿不到 verified_by=ci）；即便把
//     run 造出「CI 已核验 + 分级 standard」的现场，agent 自合并仍在合并门被拦
//     （409 repo_untrusted），人终审不受影响（人是最高判定）；
//  2. 管理员 verify（token 校验通过 + 已绑定托管凭据）转正后：登记重放重算分级
//     （unknown -> standard）、证据走通、常规路径自合并按 MISON-39 原语义放行；
//  3. 转正只认管理员动作：agent 与非 owner/admin 的人调 verify 不授信；token 校验
//     不过也不授信（422）；repo 未绑定托管凭据（auth_secret_id 为空）同样不授信——
//     否则管理员对匿名可达的假 host 一次 Ping 成功就签发出了证据源。
// 受信 repo 的常规/关键路径行为不变由 mison39_gate_pg_test.go 全量兜底（夹具已预置
// 受信默认 repo，见 pr_pg_test.go seedTrustedDefaultRepo）。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

// m45EvilURL 是"攻击者主机"上的 PR：host 不在任何管理员登记过的 repo 行里，
// resolvePRRepo 会自动建一条未受信 repo。
const m45EvilURL = "https://evil.example.com/corp/ledger/-/merge_requests/7"

// trustVCS 在 gateVCS 之上补 Pinger（verify 的 token 校验面）并记录分级取清单的调用，
// 用来证明未受信 repo 时服务端连问都不问那个 host。
type trustVCS struct {
	*gateVCS
	changesCalls int
	pingErr      error
	pingCalls    int
}

func (tv *trustVCS) MergeRequestChangeFiles(ctx context.Context, ref vcs.RepoRef, iid int64) (vcs.ChangeFiles, error) {
	tv.changesCalls++
	return tv.gateVCS.MergeRequestChangeFiles(ctx, ref, iid)
}

func (tv *trustVCS) Ping(_ context.Context, _ vcs.RepoRef) error {
	tv.pingCalls++
	return tv.pingErr
}

// newTrustHarness 造一个 MISON-45 场景夹具：真实 DefaultVerifier + 带 ChangeFiles
// 与 Pinger 能力的假 VCS + 信封密钥（verify 要铸 webhook 密钥），并且【不】预置
// 受信默认 repo——正路里 registerPR 复用的受信行这里没有，走的就是 agent 自建路径。
func newTrustHarness(t *testing.T) (*gateHarness, *trustVCS) {
	t.Helper()
	h := newHarness(t)
	base := newFakeVCS()
	tv := &trustVCS{gateVCS: &gateVCS{fakeVCS: base,
		files:           map[int64][]vcs.DiffFile{},
		changesOverride: map[int64]vcs.ChangeFiles{},
		comments:        map[int64][]string{}}}
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("K", 32)), 1)
	if err != nil {
		t.Fatalf("envelope: %v", err)
	}
	svc, err := New(h.pool, h.appender(), Options{
		VCS: tv, Secrets: &EnvelopeSecrets{Env: env},
		LeaseTTL: 45 * time.Second, Now: h.clock.Now,
	})
	if err != nil {
		t.Fatalf("trust service: %v", err)
	}
	h.svc = svc
	gh := &gateHarness{p: &prHarness{harness: h, fake: base}, g: tv.gateVCS}
	gh.p.pid = h.project().ID
	return gh, tv
}

// m45SeedEvilHost 把"攻击者主机"按 GitLab API 形状铺满：MR tip 对得上、流水线
// success、变更清单声称只碰非关键文件——复现 issue 里绕过链的假 host 应答。
func m45SeedEvilHost(t *testing.T, p *prHarness, tv *trustVCS) {
	t.Helper()
	tv.files[7] = m39StandardFiles
	p.seedMR(7, prTestHead, "opened")
	p.seedPipeline(prTestHead, "success")
}

// m45AttachCreds 模拟部署侧动作：给 repo 行绑定托管凭据。代码里没有任何能写
// auth_secret_id 的入口（MISON-45 转正的第二条件就靠这一点），所以测试只能直接改库。
func m45AttachCreds(t *testing.T, p *prHarness, repoID string) {
	t.Helper()
	tag, err := p.pool.Exec(context.Background(),
		`UPDATE repo SET auth_secret_id = $1 WHERE id = $2`, "sec-m45-provisioned", repoID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("绑定凭据失败: rows=%v err=%v", tag, err)
	}
}

// ---------------------------------------------------------------- 绕过链负向

func TestMison45UntrustedRepoBlocksFakeCIChain(t *testing.T) {
	ctx := context.Background()
	gh, tv := newTrustHarness(t)
	p := gh.p
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)
	m45SeedEvilHost(t, p, tv)

	// (1) 登记：假 host 说"只改了非关键文件"换不来 standard——未受信 repo 分级直接
	// unknown（fail closed），且服务端不会向该 host 取变更清单。
	pr, _ := p.registerPR(run.ID, PRInput{URL: m45EvilURL, HeadSHA: prTestHead, Reason: "对账导出"})
	if c := derefStr(gh.gateRow(pr.ID).GateClass); c != domain.GateClassUnknown {
		t.Fatalf("未受信 repo 的分级 = %s, want unknown", c)
	}
	if tv.changesCalls != 0 {
		t.Fatalf("未受信 repo 仍被当分级 oracle 查询了 %d 次（应一个电话都不打）", tv.changesCalls)
	}
	created := lastEvent(t, p.events(p.ws), "pr.create")
	pl := eventPayload(t, created)
	if pl["gate_class"] != domain.GateClassUnknown || pl["gate_note"] != "repo_untrusted" {
		t.Fatalf("pr.create 审计 = %v", pl)
	}
	var trusted bool
	var cloneURL, hostKind, externalID string
	if err := p.pool.QueryRow(ctx,
		`SELECT evidence_trusted, clone_url, host_kind, external_id FROM repo WHERE workspace_id=$1 AND id=$2`,
		p.ws, pr.RepoID).Scan(&trusted, &cloneURL, &hostKind, &externalID); err != nil {
		t.Fatalf("读 repo 受信标记: %v", err)
	}
	if trusted {
		t.Fatal("agent 自建 repo 行必须 evidence_trusted=false")
	}
	// 自建行的 URL 推导口径不因受信收口而变（clone_url 原样落、host_kind/external_id
	// 按 URL 推）——变的只是它不再配当可信源。
	if cloneURL != m45EvilURL || hostKind != "gitlab" || externalID != "corp/ledger" {
		t.Fatalf("自建 repo 行推导 = %s/%s/%s", hostKind, externalID, cloneURL)
	}

	// (2) 证据核验：假 host 的 pipeline=success 不给 verified_by=ci。拒绝原因进
	// reason_code，run 落 blocked（不是静默放行，也不是 500）。
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	_, err := p.done(p.agent1, run.ID, epoch, ev)
	se := mustSvcErr(t, err)
	if se.Status != 409 || se.Code != "evidence_unverified" || se.Details["reason_code"] != "repo_untrusted" {
		t.Fatalf("done = %d/%s/%v, want 409 evidence_unverified repo_untrusted", se.Status, se.Code, se.Details)
	}
	got := p.mustRun(run.ID)
	if got.State != domain.RunBlocked || derefStr(got.EvidenceVerifiedBy) != "" {
		t.Fatalf("被拒后 run = %s verified_by=%s", got.State, derefStr(got.EvidenceVerifiedBy))
	}
	if len(p.fake.refs) != 0 {
		t.Fatalf("未受信 repo 不应发生任何 VCS 回读: %+v", p.fake.refs)
	}

	// (3) 即便把现场伪造到「review + CI 已核验 + 分级 standard」（模拟旧数据或旁路写库），
	// agent 自合并也在合并门再被拦一次——分级快照不是唯一防线，合并时重核受信源。
	if _, err := p.pool.Exec(ctx,
		`UPDATE run SET state=$3, evidence_verified_by=$4, evidence_head_sha=$2::text, head_sha=$2::text,
		 evidence=jsonb_build_object('head_sha',$2::text,'verified_by',$4::text,'ci_ref','https://evil.example.com/pipeline/9')
		 WHERE workspace_id=$1 AND id=$5`,
		p.ws, prTestHead, domain.RunReview, domain.VerifiedByCI, run.ID); err != nil {
		t.Fatalf("伪造 review 现场: %v", err)
	}
	if _, err := p.pool.Exec(ctx,
		`UPDATE pr_ref SET gate_class=$3 WHERE workspace_id=$1 AND id=$2`,
		p.ws, pr.ID, domain.GateClassStandard); err != nil {
		t.Fatalf("伪造分级快照: %v", err)
	}
	if _, _, merr := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "自评自评"}); merr == nil {
		t.Fatal("未受信 repo 的 agent 自合并必须被拒")
	} else if mse := mustSvcErr(t, merr); mse.Status != 409 || mse.Code != "repo_untrusted" {
		t.Fatalf("未受信合并 = %d/%s, want 409 repo_untrusted", mse.Status, mse.Code)
	}
	if len(p.fake.mergeReqs) != 0 {
		t.Fatalf("合并被拒不应调 VCS 合并: %v", p.fake.mergeReqs)
	}

	// (4) 人终审不受此限：人是最高判定（ADR-019 口径），未受信标记只锁 agent 自合。
	if _, _, merr := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{ExpectedHeadSHA: prTestHead, Reason: "人工确认合并"}); merr != nil {
		t.Fatalf("人终审合并未受信 repo 的 PR: %v", merr)
	}
	if !p.mustPR(pr.ID).Merged {
		t.Fatal("人终审后 PR 应已合并")
	}
}

// ---------------------------------------------------------------- verify 转正

func TestMison45AdminVerifyPromotesRepoToEvidenceSource(t *testing.T) {
	ctx := context.Background()
	gh, tv := newTrustHarness(t)
	p := gh.p
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)
	m45SeedEvilHost(t, p, tv)

	pr, _ := p.registerPR(run.ID, PRInput{URL: m45EvilURL, HeadSHA: prTestHead, Reason: "对账导出"})
	if derefStr(gh.gateRow(pr.ID).GateClass) != domain.GateClassUnknown {
		t.Fatalf("初始分级 = %v, want unknown", derefStr(gh.gateRow(pr.ID).GateClass))
	}
	repoID := pr.RepoID

	// 转正要两样管理员动作：先由部署侧绑定托管凭据，再由 owner/admin 的真人 verify
	// （token 校验通过）。缺凭据那一半在 TestMison45VerifyTrustRequiresCredentials 里单独钉。
	m45AttachCreds(t, p, repoID)

	// 管理员 verify（token 校验通过）→ 转正。
	out, err := p.svc.VerifyRepo(ctx, p.admin, repoID)
	if err != nil {
		t.Fatalf("admin verify: %v", err)
	}
	if out["token_verified"] != true || out["evidence_trusted"] != true || out["trust_promoted"] != true {
		t.Fatalf("verify 响应 = %v", out)
	}
	repo, err := p.q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: p.ws, ID: repoID})
	if err != nil || !repo.EvidenceTrusted {
		t.Fatalf("转正后 repo = %+v err=%v", repo, err)
	}
	// 转正必须留得开审计：处置要看清"谁把哪条 repo 转成了受信证据源"。
	verifyEv := lastEvent(t, p.events(p.ws), "repo.verify")
	if pl := eventPayload(t, verifyEv); pl["evidence_trusted"] != true ||
		pl["evidence_trust_promoted"] != true {
		t.Fatalf("repo.verify 审计载荷 = %v", pl)
	}

	// 同 head 重放登记：unknown 是临时态，受信后即重算分级（MISON-39 的重放重算机制
	// 正好接住这里）——不用重新推提交就能回到正路。
	again, replayed, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: m45EvilURL, HeadSHA: prTestHead})
	if err != nil || !replayed || again.ID != pr.ID {
		t.Fatalf("重放登记 = %+v replayed=%v err=%v", again, replayed, err)
	}
	if derefStr(gh.gateRow(pr.ID).GateClass) != domain.GateClassStandard {
		t.Fatalf("转正后重算分级 = %v, want standard", derefStr(gh.gateRow(pr.ID).GateClass))
	}

	// 证据走通 + 常规路径自合并（MISON-39 原语义）。
	if _, err := p.done(p.agent1, run.ID, epoch, ev45Evidence()); err != nil {
		t.Fatalf("转正后 done: %v", err)
	}
	merged, mergedRun, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{Reason: "常规路径自合"})
	if err != nil {
		t.Fatalf("转正后 agent 自合并: %v", err)
	}
	if !merged.Merged || mergedRun.State != domain.RunMerged {
		t.Fatalf("合并结果 = %+v run=%s", merged, mergedRun.State)
	}
	mergeEv := lastEvent(t, p.events(p.ws), "run.merge")
	if eventPayload(t, mergeEv)["gate_mode"] != "standard" {
		t.Fatalf("run.merge 审计 = %v", eventPayload(t, mergeEv))
	}
}

func TestMison45VerifyTrustGrantIsAdminOnly(t *testing.T) {
	ctx := context.Background()
	gh, tv := newTrustHarness(t)
	p := gh.p
	_, run := p.startRun("")
	p.toWorking(run.ID)
	m45SeedEvilHost(t, p, tv)
	pr, _ := p.registerPR(run.ID, PRInput{URL: m45EvilURL, HeadSHA: prTestHead, Reason: "对账导出"})
	repoID := pr.RepoID

	// MISON-48：verify 整口收 integration.manage（user-only + owner/admin）——agent
	// 调 verify 一律 403，拒绝无痕：不外呼校验（不烧仓库凭据）、不落 repo_webhook、
	// 不授信（否则等于实现方给自己签发证据源；MISON-45 时验的是"照做但不授信"，
	// 收口后连照做都不给）。
	if _, err := p.svc.VerifyRepo(ctx, p.agent1, repoID); err == nil {
		t.Fatal("agent verify 必须 403")
	} else if se := mustSvcErr(t, err); se.Status != 403 {
		t.Fatalf("agent verify = %d/%s, want 403", se.Status, se.Code)
	}
	if tv.pingCalls != 0 {
		t.Fatalf("被拒的 verify 不该外呼 token 校验: ping=%d", tv.pingCalls)
	}
	if _, herr := p.q.GetRepoWebhookByRepo(ctx, repoID); !errors.Is(herr, pgx.ErrNoRows) {
		t.Fatalf("被拒的 verify 不得落 repo_webhook 行: %v", herr)
	}
	repoBefore, rerr := p.q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: p.ws, ID: repoID})
	if rerr != nil || repoBefore.EvidenceTrusted {
		t.Fatalf("被拒的 verify 不得改授信: %+v err=%v", repoBefore, rerr)
	}

	// 非 owner/admin 的真人调 verify：同属 integration.manage 角色矩阵，403。
	member := authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-member",
		ExplicitRole: "member", WorkspaceID: p.ws}
	if _, err := p.svc.VerifyRepo(ctx, member, repoID); err == nil {
		t.Fatal("member verify 必须 403")
	} else if se := mustSvcErr(t, err); se.Status != 403 {
		t.Fatalf("member verify = %d/%s, want 403", se.Status, se.Code)
	}

	// token 校验不过：422，不授信，也不留下半成品。
	tv.pingErr = errors.New("401 unauthorized")
	if _, terr := p.svc.VerifyRepo(ctx, p.admin, repoID); terr == nil {
		t.Fatal("token 校验失败必须报错")
	} else if se := mustSvcErr(t, terr); se.Status != 422 || se.Code != "repo_token_invalid" {
		t.Fatalf("token 失败 = %d/%s", se.Status, se.Code)
	}
	tv.pingErr = nil

	// 管理员 + token 校验通过，但该 repo 还没绑定托管凭据：不转正。缺这一半，管理员对
	// 匿名可达的公共仓库一次 Ping 成功，就把 agent 挑好的 host 变成了证据源。
	out, err := p.svc.VerifyRepo(ctx, p.admin, repoID)
	if err != nil || out["evidence_trusted"] != false {
		t.Fatalf("无凭据的 admin verify = %v err=%v, want 不转正", out, err)
	}
	note, _ := out["trust_note"].(string)
	if out["repo_has_credentials"] != false || out["trust_blocker"] != "no_credentials" ||
		!strings.Contains(note, "凭据") {
		t.Fatalf("无凭据必须留可见说明: %v", out)
	}

	// 部署侧绑定凭据后，管理员 verify 才转正（auth_secret_id 没有任何代码写入口，
	// 只能改库模拟部署动作）。
	m45AttachCreds(t, p, repoID)
	if out, err = p.svc.VerifyRepo(ctx, p.admin, repoID); err != nil || out["evidence_trusted"] != true {
		t.Fatalf("admin verify = %v err=%v", out, err)
	}
	repo, err := p.q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: p.ws, ID: repoID})
	if err != nil || !repo.EvidenceTrusted {
		t.Fatalf("转正回读 = %+v err=%v", repo, err)
	}
}

func ev45Evidence() *EvidenceInput {
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	return ev
}
