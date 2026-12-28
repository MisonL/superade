package service

// MISON-11（M4-E）：run↔代码↔PR 生命周期、证据核验与合并门的集成验收。
// 覆盖 SPEC-P1-03 §3/§4 与 ADR-010：每 run 独立工作副本及其回收、
// 证据不可自证（以 VCS 上该 SHA 的 CI 结论为唯一可信源）、仅 user 可合并。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

const (
	prTestURL         = "https://gitlab.example.com/g/p/-/merge_requests/7"
	prTestHead        = "sha-head"
	prTestPipelineURL = "https://gitlab.example.com/g/p/-/pipelines/101"
)

// fakeVCS 是 vcs.Client 的测试替身：按 SHA/IID 返回可编程结论，
// 并记录被调用的合并请求与仓库定位（含解析出的 token），用来断言服务端确实回读了 VCS。
type fakeVCS struct {
	pipelines map[string]vcs.Pipeline
	pipeErrs  map[string]error
	mrs       map[int64]vcs.MergeRequest
	mrErrs    map[int64]error
	mergeErrs map[int64]error
	mergeReqs []string // "iid:sha"，按调用顺序
	refs      []vcs.RepoRef
}

func newFakeVCS() *fakeVCS {
	return &fakeVCS{
		pipelines: map[string]vcs.Pipeline{},
		pipeErrs:  map[string]error{},
		mrs:       map[int64]vcs.MergeRequest{},
		mrErrs:    map[int64]error{},
		mergeErrs: map[int64]error{},
	}
}

func (f *fakeVCS) PipelineForSHA(_ context.Context, ref vcs.RepoRef, sha string) (vcs.Pipeline, error) {
	f.refs = append(f.refs, ref)
	if err, ok := f.pipeErrs[sha]; ok {
		return vcs.Pipeline{}, err
	}
	if pl, ok := f.pipelines[sha]; ok {
		return pl, nil
	}
	return vcs.Pipeline{}, vcs.ErrPipelineNotFound
}

func (f *fakeVCS) MergeRequestForIID(_ context.Context, ref vcs.RepoRef, iid int64) (vcs.MergeRequest, error) {
	f.refs = append(f.refs, ref)
	if err, ok := f.mrErrs[iid]; ok {
		return vcs.MergeRequest{}, err
	}
	if mr, ok := f.mrs[iid]; ok {
		return mr, nil
	}
	return vcs.MergeRequest{}, vcs.ErrMergeRequestNotFound
}

func (f *fakeVCS) MergeMergeRequest(_ context.Context, ref vcs.RepoRef, iid int64, sha string) error {
	f.refs = append(f.refs, ref)
	if err, ok := f.mergeErrs[iid]; ok {
		return err
	}
	f.mergeReqs = append(f.mergeReqs, jsonID(iid)+":"+sha)
	if mr, ok := f.mrs[iid]; ok {
		mr.State = "merged"
		f.mrs[iid] = mr
	}
	return nil
}

func jsonID(iid int64) string {
	b, _ := json.Marshal(iid)
	return string(b)
}

// prHarness 是带 VCS 替身的服务夹具：默认走 DefaultVerifier + fakeVCS。
type prHarness struct {
	*harness
	fake *fakeVCS
	pid  string // 复用同一个项目（project.name 在空间内唯一）
}

// seedTrustedDefaultRepo 预置一条管理员预置的受信 repo 行（MISON-45）：默认夹具的
// PR 登记（URL 形如 .../g/p/-/merge_requests/N）走到 resolvePRRepo 时按
// (host_kind=gitlab, external_id=g/p) 复用这条行，而不是走 agent 自建——自建行
// evidence_trusted=false，证据回读会按 repo_untrusted 拒绝、分级落 unknown。
// 换言之：既有用例描述的正是「管理员预置过的 repo」这条正路，行为不变。
func (h *harness) seedTrustedDefaultRepo() {
	h.t.Helper()
	if _, err := h.q.CreateRepo(context.Background(), sqlc.CreateRepoParams{
		ID: "repo-trusted-gp", WorkspaceID: h.ws, HostKind: "gitlab", ExternalID: "g/p",
		CloneUrl: "https://gitlab.example.com/g/p", DefaultBranch: "main", EvidenceTrusted: true,
	}); err != nil {
		h.t.Fatalf("seed trusted repo: %v", err)
	}
}

func newPRHarness(t *testing.T) *prHarness {
	t.Helper()
	h := newHarness(t)
	h.seedTrustedDefaultRepo()
	fake := newFakeVCS()
	svc, err := New(h.pool, h.appender(), Options{
		VCS: fake, LeaseTTL: 45 * time.Second, Now: h.clock.Now,
	})
	if err != nil {
		t.Fatalf("service: %v", err)
	}
	h.svc = svc
	return &prHarness{harness: h, fake: fake}
}

// startRun 建需求并入队一个 run（ci_mode 由 issue 决定；空即默认 ci）。
func (p *prHarness) startRun(ciMode string) (sqlc.Issue, sqlc.Run) {
	p.t.Helper()
	if p.pid == "" {
		p.pid = p.project().ID
	}
	iss := p.issueWith(p.user, p.pid, ciMode)
	run, _ := p.enqueue(p.user, iss.ID, "agent-1")
	return iss, run
}

// registerPR 由 agent 登记 PR（默认就是绑定 head=prTestHead 的开放 MR）。
func (p *prHarness) registerPR(runID string, in PRInput) (sqlc.PrRef, bool) {
	p.t.Helper()
	if in.URL == "" {
		in.URL = prTestURL
	}
	if in.HeadSHA == "" {
		in.HeadSHA = prTestHead
	}
	pr, replayed, err := p.svc.RegisterPR(context.Background(), p.agent1, runID, in)
	if err != nil {
		p.t.Fatalf("register pr: %v", err)
	}
	return pr, replayed
}

// unitsForRun 读某 run 的全部工作副本（按创建时间倒序）。
func (p *prHarness) unitsForRun(runID string) []sqlc.WorkspaceUnit {
	p.t.Helper()
	rows, err := p.svc.ListWorkspaceUnits(context.Background(), p.user, ListWorkspaceUnitsInput{RunID: runID})
	if err != nil {
		p.t.Fatalf("list units: %v", err)
	}
	return rows
}

func (p *prHarness) mustRun(runID string) sqlc.Run {
	p.t.Helper()
	run, err := p.svc.GetRun(context.Background(), p.user, runID)
	if err != nil {
		p.t.Fatalf("get run: %v", err)
	}
	return run
}

func (p *prHarness) mustPR(prID string) sqlc.PrRef {
	p.t.Helper()
	pr, err := p.svc.GetPR(context.Background(), p.user, prID)
	if err != nil {
		p.t.Fatalf("get pr %s: %v", prID, err)
	}
	return pr
}

func (p *prHarness) mustUnit(unitID string) sqlc.WorkspaceUnit {
	p.t.Helper()
	u, err := p.svc.GetWorkspaceUnit(context.Background(), p.user, unitID)
	if err != nil {
		p.t.Fatalf("get unit %s: %v", unitID, err)
	}
	return u
}

// seedPipeline 让 fake 上某 SHA 有给定状态的流水线。
func (p *prHarness) seedPipeline(sha, status string) {
	p.fake.pipelines[sha] = vcs.Pipeline{
		ID: 101, Status: status, SHA: sha, Ref: "superade/run/x",
		WebURL: prTestPipelineURL, Source: "push",
	}
}

// seedMR 让 fake 上某 IID 的 MR 处于给定 tip/状态。
func (p *prHarness) seedMR(iid int64, sha, state string) {
	p.fake.mrs[iid] = vcs.MergeRequest{
		IID: iid, SHA: sha, State: state, WebURL: prTestURL,
		SourceBranch: "superade/run/x", TargetBranch: "main",
	}
}

func countVerb(events []sqlc.Event, verb string) int {
	n := 0
	for _, e := range events {
		if e.Verb == verb {
			n++
		}
	}
	return n
}

func evidenceDoc(t *testing.T, run sqlc.Run) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(run.Evidence, &doc); err != nil {
		t.Fatalf("run.evidence 不是合法 JSON: %v", err)
	}
	return doc
}

func eventPayload(t *testing.T, e sqlc.Event) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(e.Payload, &m); err != nil {
		t.Fatalf("event payload 不是合法 JSON: %v", err)
	}
	return m
}

// TestUnitLifecycleAndRecycling 覆盖任务工作副本（workspace_unit）的生命周期：
// 认领建独立 worktree 副本（分支带 run 标识）；blocked 续跑沿用同一副本；
// 打回/取消/孤儿/合并按结果回收（abandoned/dirty/merged），下一次认领新建干净副本。
func TestUnitLifecycleAndRecycling(t *testing.T) {
	ctx := context.Background()
	p := newPRHarness(t)

	_, run := p.startRun("none")
	if us := p.unitsForRun(run.ID); len(us) != 0 {
		t.Fatalf("认领前不该有工作副本，got %d", len(us))
	}
	epoch := p.toWorking(run.ID)
	us := p.unitsForRun(run.ID)
	if len(us) != 1 {
		t.Fatalf("认领后应有 1 个工作副本，got %d", len(us))
	}
	u := us[0]
	if u.Kind != "worktree" || u.Status != "active" || u.RecycledAt != nil {
		t.Fatalf("unit = %+v", u)
	}
	if u.Branch == nil || *u.Branch != "superade/run/"+run.ID {
		t.Fatalf("branch = %v，应带 run 标识", u.Branch)
	}
	if u.Path == nil || *u.Path != "runs/"+run.ID[:12] {
		t.Fatalf("path = %v", u.Path)
	}
	if u.RunID == nil || *u.RunID != run.ID {
		t.Fatalf("unit.run_id = %v, want %s", u.RunID, run.ID)
	}
	if got := p.mustRun(run.ID); got.UnitID == nil || *got.UnitID != u.ID {
		t.Fatalf("run.unit_id = %v, want %s", got.UnitID, u.ID)
	}

	// 证据缺失 → blocked（等人答复，不算新 attempt）：副本保留，续跑复用同一副本
	if _, err := p.done(p.agent1, run.ID, epoch, nil); err == nil {
		t.Fatal("缺证据必须被拒")
	}
	if mid := p.mustUnit(u.ID); mid.Status != "active" || mid.RecycledAt != nil {
		t.Fatalf("blocked 不该回收副本: %+v", mid)
	}
	epoch = p.resumeWorking(run.ID)
	if again := p.unitsForRun(run.ID); len(again) != 1 || again[0].ID != u.ID {
		t.Fatalf("blocked 续跑应复用同一副本，got %+v", again)
	}

	// 打回 → 新 attempt：旧副本 abandoned，下次认领新建
	if _, err := p.done(p.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("done: %v", err)
	}
	back, err := p.svc.ReviewRun(ctx, p.user, run.ID, ReviewInput{Decision: "reject", Reason: "金额对不平"})
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if back.State != domain.RunQueued || back.Attempt != 1 {
		t.Fatalf("reject 后 state=%s attempt=%d", back.State, back.Attempt)
	}
	if ab := p.mustUnit(u.ID); ab.Status != "abandoned" || ab.RecycledAt == nil {
		t.Fatalf("打回应回收旧副本为 abandoned: %+v", ab)
	}
	epoch = p.toWorking(run.ID)
	us = p.unitsForRun(run.ID)
	if len(us) != 2 {
		t.Fatalf("新 attempt 应新建副本，units=%d", len(us))
	}
	var fresh sqlc.WorkspaceUnit
	for _, x := range us {
		if x.ID != u.ID {
			fresh = x
		}
	}
	if fresh.ID == "" || fresh.Status != "active" || fresh.RecycledAt != nil {
		t.Fatalf("新 attempt 的副本不对: %+v", us)
	}

	// 合并 → 副本 merged；已回收的旧副本不会被二次改写
	if _, err := p.done(p.agent1, run.ID, epoch, goodEvidence()); err != nil {
		t.Fatalf("second done: %v", err)
	}
	merged, err := p.svc.ReviewRun(ctx, p.user, run.ID, ReviewInput{Decision: "approve", Reason: "验收通过"})
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if merged.State != domain.RunMerged || merged.EndedAt == nil {
		t.Fatalf("approve 后 state=%s ended=%v", merged.State, merged.EndedAt)
	}
	if g := p.mustUnit(fresh.ID); g.Status != "merged" || g.RecycledAt == nil {
		t.Fatalf("合并后副本应标 merged: %+v", g)
	}
	if g := p.mustUnit(u.ID); g.Status != "abandoned" {
		t.Fatalf("已回收副本不该被二次改写: %+v", g)
	}

	// 租约过期 → orphaned：副本标 dirty（现场要人看，不能当干净副本复用）
	_, run2 := p.startRun("none")
	p.toWorking(run2.ID)
	u2 := p.unitsForRun(run2.ID)[0]
	p.clock.Advance(60 * time.Second) // 超过 45s 租约 TTL
	if _, err := p.svc.RecoverExpiredLeases(ctx, p.admin); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if r := p.mustRun(run2.ID); r.State != domain.RunOrphaned {
		t.Fatalf("过期回收后 state=%s, want orphaned", r.State)
	}
	if g := p.mustUnit(u2.ID); g.Status != "dirty" || g.RecycledAt == nil {
		t.Fatalf("孤儿 run 的副本应标 dirty: %+v", g)
	}

	// 占用态取消：cancelling 不提前回收（等 daemon ack），落 cancelled 才 abandoned
	_, run3 := p.startRun("none")
	epoch3 := p.toWorking(run3.ID)
	u3 := p.unitsForRun(run3.ID)[0]
	c, err := p.svc.CancelRun(ctx, p.user, run3.ID, "指派变更")
	if err != nil || c.State != domain.RunCancelling {
		t.Fatalf("cancel: state=%v err=%v", c.State, err)
	}
	if g := p.mustUnit(u3.ID); g.Status != "active" {
		t.Fatalf("cancelling 不该提前回收: %+v", g)
	}
	if _, err := p.svc.TransitionRun(ctx, p.agent1, run3.ID,
		TransitionInput{To: domain.RunCancelled, LeaseEpoch: epoch3}); err != nil {
		t.Fatalf("daemon ack cancel: %v", err)
	}
	if g := p.mustUnit(u3.ID); g.Status != "abandoned" || g.RecycledAt == nil {
		t.Fatalf("cancelled 后副本应 abandoned: %+v", g)
	}

	// 审计链：4 次建副本（run1 两次 + run2/run3），每次回收都留痕且目标态正确
	evs := p.events(p.ws)
	if n := countVerb(evs, "unit.create"); n != 4 {
		t.Fatalf("unit.create events = %d, want 4", n)
	}
	recycledTo := map[string]string{}
	for _, e := range evs {
		if e.Verb != "unit.recycle" {
			continue
		}
		pl := eventPayload(t, e)
		id, _ := pl["unit_id"].(string)
		to, _ := pl["to"].(string)
		recycledTo[id] = to
	}
	for id, want := range map[string]string{u.ID: "abandoned", fresh.ID: "merged", u2.ID: "dirty", u3.ID: "abandoned"} {
		if recycledTo[id] != want {
			t.Fatalf("unit %s 回收态 = %q, want %s（全部 %v）", id, recycledTo[id], want, recycledTo)
		}
	}
}

// TestCIVerifiedReviewAndMerge 覆盖正路：登记 PR → 服务端回读 VCS（head==PR tip 且流水线 success）
// → 进评审（verified_by=ci，落库 ci_ref 来自流水线而非调用方自称）→ 人经合并门合并，
// 并验证合并幂等与终态后的收口。
func TestCIVerifiedReviewAndMerge(t *testing.T) {
	ctx := context.Background()
	p := newPRHarness(t)
	_, run := p.startRun("")
	if run.CiMode != "ci" {
		t.Fatalf("issue 默认 ci_mode = %s, want ci", run.CiMode)
	}
	epoch := p.toWorking(run.ID)

	// 没有登记 PR 就没有可信 tip：证据再"齐全"也不能进评审
	forged := goodEvidence()
	forged.HeadSHA = prTestHead
	forged.CIRef = "https://gitlab.example.com/forged"
	forged.ClaimedVerifiedBy = domain.VerifiedByCI
	if _, err := p.done(p.agent1, run.ID, epoch, forged); err == nil {
		t.Fatal("未登记 PR 的证据不得放行进评审")
	}
	epoch = p.resumeWorking(run.ID)

	p.seedMR(7, prTestHead, "opened")
	pr, replayed := p.registerPR(run.ID, PRInput{BaseSHA: "sha-base", Reason: "对账导出"})
	if replayed {
		t.Fatal("首次登记不该命中幂等重放")
	}
	if pr.Number != 7 || pr.Url != prTestURL || pr.HeadSha != prTestHead {
		t.Fatalf("pr 形状不对: %+v", pr)
	}
	if pr.ReviewState != "open" || pr.Merged || pr.HeadShaVerified {
		t.Fatalf("新建 PR 应是未合并未核验: %+v", pr)
	}
	if pr.RunID == nil || *pr.RunID != run.ID {
		t.Fatalf("pr.run_id = %v, want %s", pr.RunID, run.ID)
	}
	if derefStr(pr.BaseSha) != "sha-base" {
		t.Fatalf("pr.base_sha = %v", pr.BaseSha)
	}
	repo, err := p.q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: p.ws, ID: pr.RepoID})
	if err != nil {
		t.Fatalf("get repo: %v", err)
	}
	// MISON-45：夹具预置了管理员受信行（gitlab, g/p），登记应按 (host_kind,
	// external_id) 复用它，而不是再自建一条未受信行；且**沿用管理员配的 clone_url**
	// ——登记输入的 agent URL 不得改写已预置行的 host（证据回读与分级都读这一列）。
	// URL→仓库标识/clone_url 的自建推导口径由 mison45_trust_pg_test.go（自建负向）与
	// TestGiteeHostKindInference 继续钉。
	if repo.ID != "repo-trusted-gp" || repo.HostKind != "gitlab" || repo.ExternalID != "g/p" || !repo.EvidenceTrusted {
		t.Fatalf("未按 (host_kind, external_id) 复用管理员预置的受信仓库: %+v", repo)
	}
	if repo.CloneUrl != "https://gitlab.example.com/g/p" {
		t.Fatalf("登记改写了管理员预置的 clone_url: %s", repo.CloneUrl)
	}

	p.seedPipeline(prTestHead, "success")
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	ev.CIRef = "caller-self-claimed-ref" // 调用方自称的 ci_ref 不作数
	rev, err := p.done(p.agent1, run.ID, epoch, ev)
	if err != nil {
		t.Fatalf("done: %v", err)
	}
	if rev.State != domain.RunReview || derefStr(rev.EvidenceVerifiedBy) != domain.VerifiedByCI {
		t.Fatalf("state=%s verified_by=%s", rev.State, derefStr(rev.EvidenceVerifiedBy))
	}
	if derefStr(rev.EvidenceHeadSha) != prTestHead || derefStr(rev.HeadSha) != prTestHead {
		t.Fatalf("evidence_head_sha=%v head_sha=%v", rev.EvidenceHeadSha, rev.HeadSha)
	}
	doc := evidenceDoc(t, rev)
	if doc["ci_ref"] != prTestPipelineURL {
		t.Fatalf("落库 ci_ref = %v, want 流水线回读值", doc["ci_ref"])
	}
	if doc["verified_by"] != domain.VerifiedByCI || doc["verified_by_actor"] != "agent-1" {
		t.Fatalf("evidence doc = %v", doc)
	}
	if !p.mustPR(pr.ID).HeadShaVerified {
		t.Fatal("CI 核验通过后 PR 应标 head_sha_verified")
	}
	if len(p.fake.refs) == 0 {
		t.Fatal("核验没有回读 VCS")
	}
	for _, ref := range p.fake.refs {
		if ref.HostKind != "gitlab" || ref.BaseURL != "https://gitlab.example.com" || ref.ProjectID != "g/p" {
			t.Fatalf("VCS 定位不对: %+v", ref)
		}
	}
	if iss, err := p.q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: p.ws, ID: run.IssueID}); err != nil || iss.ReviewRequestedAt == nil {
		t.Fatalf("进评审应回写需求的 review_requested_at: %+v err=%v", iss, err)
	}

	// 人经合并门合并：PR/run 终态、副本回收、决策留痕、审计可查
	out, outRun, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{ExpectedHeadSHA: prTestHead, Reason: "LGTM"})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !out.Merged || out.ReviewState != "merged" || derefStr(out.MergedBy) != "user-1" ||
		out.MergedAt == nil || !out.HeadShaVerified {
		t.Fatalf("合并后的 PR = %+v", out)
	}
	if outRun.State != domain.RunMerged || outRun.EndedAt == nil {
		t.Fatalf("合并后的 run = %s ended=%v", outRun.State, outRun.EndedAt)
	}
	if len(p.fake.mergeReqs) != 1 || p.fake.mergeReqs[0] != "7:"+prTestHead {
		t.Fatalf("VCS 合并调用 = %v", p.fake.mergeReqs)
	}
	if units := p.unitsForRun(run.ID); len(units) != 1 || units[0].Status != "merged" || units[0].RecycledAt == nil {
		t.Fatalf("合并后副本未回收: %+v", units)
	}
	dims, err := p.svc.ListReviewDecisions(ctx, p.user, run.ID)
	if err != nil || len(dims) != 1 {
		t.Fatalf("review decisions = %+v err=%v", dims, err)
	}
	if dims[0].Decision != "approve" || dims[0].HeadSha != prTestHead || derefStr(dims[0].CiRef) != prTestPipelineURL {
		t.Fatalf("决策留痕不对: %+v", dims[0])
	}
	evs := p.events(p.ws)
	if countVerb(evs, "run.merge") != 1 {
		t.Fatalf("run.merge 事件 = %d, want 1", countVerb(evs, "run.merge"))
	}
	for _, e := range evs {
		if e.Verb != "run.merge" {
			continue
		}
		pl := eventPayload(t, e)
		if pl["pr_id"] != out.ID || pl["merged_by"] != "user-1" || pl["head_sha"] != prTestHead {
			t.Fatalf("run.merge payload = %v", pl)
		}
	}

	// 幂等：已合并的 PR 再点合并，不重调 VCS、不重写审计
	again, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{Reason: "再点一次"})
	if err != nil || !again.Merged || again.ID != out.ID {
		t.Fatalf("幂等合并: %+v err=%v", again, err)
	}
	if len(p.fake.mergeReqs) != 1 {
		t.Fatalf("幂等合并不该再调 VCS: %v", p.fake.mergeReqs)
	}
	if n := len(p.readEvents(p.ws)); n != len(evs) {
		t.Fatalf("幂等合并不该新增审计事件: %d -> %d", len(evs), n)
	}

	// 终态收口：不再接新 PR，也不能取消
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: "https://gitlab.example.com/g/p/-/merge_requests/8", HeadSHA: "sha-8"}); err == nil {
		t.Fatal("终态 run 不应再接 PR")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "run_terminal" {
		t.Fatalf("终态登记: %d/%s", se.Status, se.Code)
	}
	if _, err := p.svc.CancelRun(ctx, p.user, run.ID, "晚了"); err == nil {
		t.Fatal("已合并的 run 不应能取消")
	} else if se := mustSvcErr(t, err); se.Code != "already_merged" {
		t.Fatalf("取消已合并 run: %s", se.Code)
	}
}

// TestEvidenceRejectionReasonCodes 覆盖"证据不可自证"的每一条拒绝路径：
// 都必须是 409 evidence_unverified + 稳定 reason_code，并把 run 落到 blocked 留痕，
// 而不是静默放行或静默失败。
func TestEvidenceRejectionReasonCodes(t *testing.T) {
	p := newPRHarness(t)

	// base 铺一个"本来可以通过"的现场：PR 已登记、MR tip 与流水线都对齐
	base := func(iid int64, run sqlc.Run, url, head string) *EvidenceInput {
		p.seedMR(iid, head, "opened")
		p.registerPR(run.ID, PRInput{URL: url, HeadSHA: head})
		p.seedPipeline(head, "success")
		ev := goodEvidence()
		ev.HeadSHA = head
		return ev
	}

	cases := []struct {
		name  string
		setup func(run sqlc.Run, iid int64, url, head string) *EvidenceInput
		want  string
	}{
		{
			name: "证据字段不全",
			setup: func(_ sqlc.Run, _ int64, _, head string) *EvidenceInput {
				ev := goodEvidence()
				ev.HeadSHA = head
				ev.LogHash = ""
				return ev
			},
			want: "incomplete_evidence",
		},
		{
			name: "没有登记 PR",
			setup: func(_ sqlc.Run, _ int64, _, head string) *EvidenceInput {
				ev := goodEvidence()
				ev.HeadSHA = head
				return ev
			},
			want: "pr_required",
		},
		{
			name: "daemon 自报结论",
			setup: func(_ sqlc.Run, _ int64, _, head string) *EvidenceInput {
				ev := goodEvidence()
				ev.HeadSHA = head
				ev.ClaimedVerifiedBy = domain.VerifiedByDaemon
				return ev
			},
			want: "daemon_self_attested",
		},
		{
			name: "agent 自称人工兜底",
			setup: func(_ sqlc.Run, _ int64, _, head string) *EvidenceInput {
				ev := goodEvidence()
				ev.HeadSHA = head
				ev.ClaimedVerifiedBy = domain.VerifiedByHuman
				return ev
			},
			want: "override_not_allowed",
		},
		{
			name: "证据 head 与登记 PR 不一致",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				ev := base(iid, run, url, head)
				ev.HeadSHA = head + "-evil"
				return ev
			},
			want: "head_sha_not_pr_tip",
		},
		{
			name: "VCS 上 PR tip 已漂移",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				ev := base(iid, run, url, head)
				drifted := p.fake.mrs[iid]
				drifted.SHA = head + "-drift"
				p.fake.mrs[iid] = drifted
				return ev
			},
			want: "head_sha_not_pr_tip",
		},
		{
			name: "VCS 上找不到 MR",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				ev := base(iid, run, url, head)
				delete(p.fake.mrs, iid)
				return ev
			},
			want: "pr_not_found_on_vcs",
		},
		{
			name: "该 SHA 没有流水线",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				ev := base(iid, run, url, head)
				delete(p.fake.pipelines, head)
				return ev
			},
			want: "ci_pipeline_missing",
		},
		{
			name: "流水线未通过",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				ev := base(iid, run, url, head)
				p.seedPipeline(head, "failed")
				return ev
			},
			want: "ci_not_green",
		},
		{
			name: "流水线结论不属于该 SHA",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				ev := base(iid, run, url, head)
				p.fake.pipelines[head] = vcs.Pipeline{
					ID: 102, Status: "success", SHA: head + "-other", WebURL: prTestPipelineURL,
				}
				return ev
			},
			want: "ci_sha_mismatch",
		},
		{
			name: "VCS 凭据被拒",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				ev := base(iid, run, url, head)
				p.fake.pipeErrs[head] = vcs.ErrUnauthorized
				return ev
			},
			want: "vcs_unauthorized",
		},
		{
			name: "VCS 不可用",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				ev := base(iid, run, url, head)
				p.fake.pipeErrs[head] = errors.New("dial tcp: connection reset")
				return ev
			},
			want: "vcs_unavailable",
		},
		{
			// 必须放最后：它把夹具服务换成没接 VCS 的装配，之后的用例不再可用
			name: "未接入 CI 可信源",
			setup: func(run sqlc.Run, iid int64, url, head string) *EvidenceInput {
				noVCS, err := New(p.pool, p.appender(), Options{LeaseTTL: 45 * time.Second, Now: p.clock.Now})
				if err != nil {
					t.Fatalf("no-vcs service: %v", err)
				}
				p.svc = noVCS
				return base(iid, run, url, head)
			},
			want: "ci_source_unavailable",
		},
	}

	for i, tc := range cases {
		iid := int64(500 + i)
		url := fmt.Sprintf("https://gitlab.example.com/g/p/-/merge_requests/%d", iid)
		head := fmt.Sprintf("sha-head-%d", iid)
		_, run := p.startRun("")
		epoch := p.toWorking(run.ID)
		ev := tc.setup(run, iid, url, head)

		_, err := p.done(p.agent1, run.ID, epoch, ev)
		se := mustSvcErr(t, err)
		if se.Status != 409 || se.Code != "evidence_unverified" {
			t.Fatalf("%s: got %d/%s, want 409/evidence_unverified", tc.name, se.Status, se.Code)
		}
		if se.Details["reason_code"] != tc.want {
			t.Fatalf("%s: reason_code = %v, want %s（message=%s）", tc.name, se.Details["reason_code"], tc.want, se.Message)
		}
		if se.Details["state"] != domain.RunBlocked || se.Details["from"] != domain.RunWorking {
			t.Fatalf("%s: details = %v", tc.name, se.Details)
		}
		got := p.mustRun(run.ID)
		if got.State != domain.RunBlocked || derefStr(got.LastErrorCode) != tc.want {
			t.Fatalf("%s: 被拒后 state=%s last_error=%s", tc.name, got.State, derefStr(got.LastErrorCode))
		}
		if got.EvidenceVerifiedBy != nil || got.EvidenceHeadSha != nil || evidenceDoc(t, got)["verified_by"] != nil {
			t.Fatalf("%s: 未通过核验却落了证据字段: %v", tc.name, evidenceDoc(t, got))
		}
		// 拒绝不是空转：答复后仍可按 SPEC §3 续跑
		if again := p.resumeWorking(run.ID); again == nil {
			t.Fatalf("%s: 拒绝后无法续跑", tc.name)
		}
	}
	evs := p.events(p.ws)
	if n := countVerb(evs, "run.block"); n < len(cases) {
		t.Fatalf("run.block 事件 = %d, want >= %d（每次拒绝都要留痕）", n, len(cases))
	}
}

// TestMergeGateGuards 覆盖合并门的每一条拒绝路径：状态、身份、head 一致性、VCS 侧异常，
// 以及拒绝后现场不被破坏（run 仍在 review、PR 仍未合并）。
func TestMergeGateGuards(t *testing.T) {
	ctx := context.Background()
	p := newPRHarness(t)
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)
	p.seedMR(7, prTestHead, "opened")
	pr, _ := p.registerPR(run.ID, PRInput{Reason: "对账导出"})

	// 还没进评审就想合并
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("非评审态不得合并")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "not_in_review" || se.Details["state"] != domain.RunWorking {
		t.Fatalf("非评审态合并: %+v", se)
	}

	// ADR-019 后 agent 有矩阵口，但状态先于身份：working 态谁都不能合。
	// system/readonly 等身份拦截由 RBAC 与服务层双层负责（下面逐个测）。
	if _, _, err := p.svc.MergePR(ctx, p.agent1, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("working 态 agent 不得合并 PR")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "not_in_review" {
		t.Fatalf("agent 合并（working 态）: %d/%s", se.Status, se.Code)
	}
	sys := authz.Subject{ActorType: string(domain.ActorSys), ActorID: "svc", WorkspaceID: p.ws}
	if _, _, err := p.svc.MergePR(ctx, sys, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("system 不得合并 PR")
	} else if se := mustSvcErr(t, err); se.Status != 403 {
		t.Fatalf("system 合并: %d", se.Status)
	}
	readonly := authz.Subject{ActorType: string(domain.ActorUser), ActorID: "user-ro", WorkspaceID: p.ws, ExplicitRole: "readonly"}
	if _, _, err := p.svc.MergePR(ctx, readonly, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("readonly 成员不得合并 PR")
	} else if se := mustSvcErr(t, err); se.Status != 403 {
		t.Fatalf("readonly 合并: %d", se.Status)
	}

	// 经 CI 核验进评审
	p.seedPipeline(prTestHead, "success")
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	if _, err := p.done(p.agent1, run.ID, epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}

	// 装配失误把授权门放宽时，合并门第二层仍在：非实现 agent 一律 403。
	// （实现 agent 自身此时是 unknown 分级 → 409 gate_verdict_missing，见 mison39 用例。）
	loose, err := New(p.pool, p.appender(), Options{VCS: p.fake, LeaseTTL: 45 * time.Second, Now: p.clock.Now})
	if err != nil {
		t.Fatalf("loose service: %v", err)
	}
	loose.gate = allowAllGate{}
	if _, _, err := loose.MergePR(ctx, p.agent2, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("放宽授权门后他人 agent 仍能合并")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "not_implementer" {
		t.Fatalf("放宽授权门后: %d/%s", se.Status, se.Code)
	}

	// 人看到的 head 与实际不一致 → 拒（防"看的是旧 diff"）
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{ExpectedHeadSHA: "sha-seen"}); err == nil {
		t.Fatal("expected_head_sha 不符仍合并")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "head_sha_mismatch" ||
		se.Details["expected"] != "sha-seen" || se.Details["current"] != prTestHead {
		t.Fatalf("expected head 校验: %+v", se)
	}

	// 评审后 PR 又被推进：登记新 head 会作废旧核验，合并必须被拒
	updated, replayed, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: "sha-post-review", Reason: "追加提交"})
	if err != nil {
		t.Fatalf("更新 PR head: %v", err)
	}
	if replayed || updated.ID != pr.ID || updated.HeadSha != "sha-post-review" || updated.HeadShaVerified {
		t.Fatalf("head 变更未生效: %+v", updated)
	}
	upd := lastEvent(t, p.events(p.ws), "pr.create")
	if pl := eventPayload(t, upd); pl["event"] != "updated" || pl["previous_head_sha"] != prTestHead {
		t.Fatalf("pr.create 更新事件 = %v", pl)
	}
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{ExpectedHeadSHA: "sha-post-review"}); err == nil {
		t.Fatal("证据 head 与新 PR head 不一致仍合并")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "head_sha_mismatch" ||
		se.Details["evidence_head_sha"] != prTestHead || se.Details["pr_head_sha"] != "sha-post-review" {
		t.Fatalf("评审后 head 变更校验: %+v", se)
	}
	// 撤回到评审时的 head，恢复可合并状态
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: prTestHead, Reason: "撤销追加提交"}); err != nil {
		t.Fatalf("回退 PR head: %v", err)
	}

	// VCS 上 tip 又漂了（别人往分支推了提交）→ 拒，并要求重新评审
	drifted := p.fake.mrs[7]
	drifted.SHA = "sha-late-push"
	p.fake.mrs[7] = drifted
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("VCS tip 漂移仍能合并")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "head_sha_mismatch" ||
		se.Details["vcs_head_sha"] != "sha-late-push" {
		t.Fatalf("VCS tip 校验: %+v", se)
	}
	p.seedMR(7, prTestHead, "opened")

	// VCS 上 MR 不见了 → vcs_merge_failed + 稳定 reason_code，不静默成功
	p.fake.mrErrs[7] = vcs.ErrMergeRequestNotFound
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("MR 丢失仍能合并")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "vcs_merge_failed" ||
		se.Details["reason_code"] != "pr_not_found_on_vcs" {
		t.Fatalf("MR 丢失: %+v", se)
	}
	delete(p.fake.mrErrs, 7)

	// 合并 API 报错：run 仍停在 review、PR 仍未合并（拒绝要能重试）
	p.fake.mergeErrs[7] = errors.New("流水线未通过")
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{}); err == nil {
		t.Fatal("VCS 合并失败被吞掉了")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "vcs_merge_failed" ||
		se.Details["reason_code"] != "vcs_unavailable" {
		t.Fatalf("合并失败: %+v", se)
	}
	if r := p.mustRun(run.ID); r.State != domain.RunReview {
		t.Fatalf("合并失败后 run 被改成了 %s", r.State)
	}
	if p.mustPR(pr.ID).Merged {
		t.Fatal("合并失败后 PR 被标了 merged")
	}
	delete(p.fake.mergeErrs, 7)

	// 修好后仍可合并（失败不是终态）
	out, outRun, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{Reason: "补修后合并"})
	if err != nil {
		t.Fatalf("retry merge: %v", err)
	}
	if !out.Merged || outRun.State != domain.RunMerged {
		t.Fatalf("retry merge 结果 = %+v / %s", out, outRun.State)
	}
	if len(p.fake.mergeReqs) != 1 || p.fake.mergeReqs[0] != "7:"+prTestHead {
		t.Fatalf("VCS 合并调用 = %v", p.fake.mergeReqs)
	}
	if n := countVerb(p.events(p.ws), "run.merge"); n != 1 {
		t.Fatalf("run.merge 事件 = %d, want 1", n)
	}
	// 未知 PR → 404
	if _, _, err := p.svc.MergePR(ctx, p.user, "pr-not-exist", MergePRInput{}); err == nil {
		t.Fatal("未知 PR 应 404")
	} else if se := mustSvcErr(t, err); se.Status != 404 || se.Code != "not_found" {
		t.Fatalf("未知 PR: %d/%s", se.Status, se.Code)
	}
}

// TestReviewApproveGoesThroughMergeGate 覆盖 review approve 与合并门是同一道门：
// 有未合并 PR 时，批准即走 head/VCS 校验与合并，任一校验不过就不落终态。
func TestReviewApproveGoesThroughMergeGate(t *testing.T) {
	ctx := context.Background()
	p := newPRHarness(t)
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)
	p.seedMR(7, prTestHead, "opened")
	pr, _ := p.registerPR(run.ID, PRInput{Reason: "对账导出"})
	p.seedPipeline(prTestHead, "success")
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	if _, err := p.done(p.agent1, run.ID, epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}

	// agent 批准：授权门先拦；放宽授权门后合并门仍拦
	if _, err := p.svc.ReviewRun(ctx, p.agent1, run.ID, ReviewInput{Decision: "approve"}); err == nil {
		t.Fatal("agent 不得批准")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "permission_denied" {
		t.Fatalf("agent 批准: %d/%s", se.Status, se.Code)
	}
	loose, err := New(p.pool, p.appender(), Options{VCS: p.fake, LeaseTTL: 45 * time.Second, Now: p.clock.Now})
	if err != nil {
		t.Fatalf("loose service: %v", err)
	}
	loose.gate = allowAllGate{}
	if _, err := loose.ReviewRun(ctx, p.agent1, run.ID, ReviewInput{Decision: "approve"}); err == nil {
		t.Fatal("放宽授权门后 agent 仍能批准")
	} else if se := mustSvcErr(t, err); se.Status != 403 || se.Code != "actor_not_allowed" {
		t.Fatalf("放宽授权门后批准: %d/%s", se.Status, se.Code)
	}

	// 批准走合并门：VCS 上 tip 在评审后被推进 → 拒绝且不落终态
	drifted := p.fake.mrs[7]
	drifted.SHA = "sha-late-push"
	p.fake.mrs[7] = drifted
	if _, err := p.svc.ReviewRun(ctx, p.user, run.ID, ReviewInput{Decision: "approve", Reason: "LGTM"}); err == nil {
		t.Fatal("VCS tip 漂移仍批准成功")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "head_sha_mismatch" {
		t.Fatalf("批准时的 head 校验: %+v", se)
	}
	if r := p.mustRun(run.ID); r.State != domain.RunReview || r.EndedAt != nil {
		t.Fatalf("批准失败后 run = %s ended=%v", r.State, r.EndedAt)
	}
	if p.mustPR(pr.ID).Merged {
		t.Fatal("批准失败后 PR 被标 merged")
	}
	if len(p.fake.mergeReqs) != 0 {
		t.Fatalf("校验未过不应调 VCS 合并: %v", p.fake.mergeReqs)
	}

	// tip 回到评审 head（追加提交被撤销）后，批准成功并同事务合并 PR
	p.seedMR(7, prTestHead, "opened")
	merged, err := p.svc.ReviewRun(ctx, p.user, run.ID,
		ReviewInput{Decision: "approve", Reason: "LGTM", ExpectedHeadSHA: prTestHead})
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if merged.State != domain.RunMerged || merged.EndedAt == nil {
		t.Fatalf("approve 后 run = %s", merged.State)
	}
	after := p.mustPR(pr.ID)
	if !after.Merged || after.ReviewState != "merged" || derefStr(after.MergedBy) != "user-1" || !after.HeadShaVerified {
		t.Fatalf("approve 后 PR = %+v", after)
	}
	if len(p.fake.mergeReqs) != 1 || p.fake.mergeReqs[0] != "7:"+prTestHead {
		t.Fatalf("VCS 合并调用 = %v", p.fake.mergeReqs)
	}
	dims, err := p.svc.ListReviewDecisions(ctx, p.user, run.ID)
	if err != nil || len(dims) != 1 || dims[0].Decision != "approve" || dims[0].Reason != "LGTM" {
		t.Fatalf("批准留痕 = %+v err=%v", dims, err)
	}
	if units := p.unitsForRun(run.ID); len(units) != 1 || units[0].Status != "merged" {
		t.Fatalf("批准后副本未回收: %+v", units)
	}
	if n := countVerb(p.events(p.ws), "run.merge"); n != 1 {
		t.Fatalf("run.merge 事件 = %d, want 1", n)
	}
}

// TestPRRegisterSemantics 覆盖 PR 回流的入参校验、幂等与冲突语义。
func TestPRRegisterSemantics(t *testing.T) {
	ctx := context.Background()
	p := newPRHarness(t)
	_, run := p.startRun("none")
	p.toWorking(run.ID)
	unitID := p.mustRun(run.ID).UnitID
	if unitID == nil {
		t.Fatal("认领后应有工作副本")
	}

	// 必填字段
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID, PRInput{URL: "  ", HeadSHA: prTestHead}); err == nil {
		t.Fatal("缺 url 应 400")
	} else if se := mustSvcErr(t, err); se.Status != 400 || se.Code != "pr_fields_required" {
		t.Fatalf("缺 url: %d/%s", se.Status, se.Code)
	}
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID, PRInput{URL: prTestURL}); err == nil {
		t.Fatal("缺 head_sha 应 400")
	}

	// 未知 repo / 非法 host_kind
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: prTestHead, RepoID: "repo-unknown"}); err == nil {
		t.Fatal("未知 repo 应 404")
	} else if se := mustSvcErr(t, err); se.Status != 404 || se.Code != "not_found" {
		t.Fatalf("未知 repo: %d/%s", se.Status, se.Code)
	}
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: "https://gitlab.example.com/g/other/-/merge_requests/3", HeadSHA: "sha-3", RepoKind: "svn"}); err == nil {
		t.Fatal("非法 host_kind 应 400")
	} else if se := mustSvcErr(t, err); se.Status != 400 || se.Code != "invalid_repo_kind" {
		t.Fatalf("非法 host_kind: %d/%s", se.Status, se.Code)
	}

	// 登记 + 幂等重放（重放不写审计）
	first, replayed := p.registerPR(run.ID, PRInput{URL: prTestURL, HeadSHA: prTestHead, Reason: "对账导出"})
	if replayed {
		t.Fatal("首次登记不该是重放")
	}
	before := len(p.readEvents(p.ws))
	again, replayed := p.registerPR(run.ID, PRInput{URL: prTestURL, HeadSHA: prTestHead})
	if !replayed || again.ID != first.ID {
		t.Fatalf("重放未命中既有行: %+v replayed=%v", again, replayed)
	}
	if n := len(p.readEvents(p.ws)); n != before {
		t.Fatalf("幂等重放不该写审计: %d -> %d", before, n)
	}
	if created := lastEvent(t, p.events(p.ws), "pr.create"); eventPayload(t, created)["event"] != "created" {
		t.Fatalf("pr.create 事件形状不对: %v", eventPayload(t, created))
	}
	// PR 与工作副本的关联留痕（unit_reference）
	var refURL string
	var refKey *string
	if err := p.pool.QueryRow(ctx,
		`SELECT external_url, issue_key FROM unit_reference WHERE unit_id = $1`, *unitID).Scan(&refURL, &refKey); err != nil {
		t.Fatalf("unit_reference 未记录 PR 与副本的关联: %v", err)
	}
	if refURL != prTestURL {
		t.Fatalf("unit_reference.external_url = %s", refURL)
	}

	// 同一 (repo, number) 被别的 run 占用 → 冲突（先于重放判定）。
	// MISON-47（评审返修 F1）后登记要过归属门：run2 属 agent-1，subject 用其归属
	// agent——原用例借 agent-2 登记他人 run，依赖的正是被收口的越权面。
	_, run2 := p.startRun("none")
	p.toWorking(run2.ID)
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run2.ID, PRInput{URL: prTestURL, HeadSHA: prTestHead}); err == nil {
		t.Fatal("PR 被别的 run 占用时应冲突")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "pr_taken" ||
		se.Details["pr_id"] != first.ID || se.Details["run_id"] != run.ID {
		t.Fatalf("PR 占用: %+v", se)
	}

	// number：显式优先；URL 无尾号时按 repo 递增
	n42 := int64(42)
	explicit, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: "sha-42", Number: &n42})
	if err != nil || explicit.Number != 42 || explicit.HeadSha != "sha-42" {
		t.Fatalf("显式 number: %+v err=%v", explicit, err)
	}
	noNum, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: "https://gitlab.example.com/g/p/-/merge_requests", HeadSHA: "sha-43"})
	if err != nil || noNum.Number != 43 {
		t.Fatalf("自动分配 number: %+v err=%v", noNum, err)
	}

	// 列表 / 读取
	prs, err := p.svc.ListPRsByRun(ctx, p.user, run.ID)
	if err != nil || len(prs) != 3 {
		t.Fatalf("list prs = %+v err=%v", prs, err)
	}
	if got := p.mustPR(first.ID); got.ID != first.ID {
		t.Fatalf("get pr = %+v", got)
	}
	if _, err := p.svc.GetPR(ctx, p.user, "pr-unknown"); err == nil {
		t.Fatal("未知 PR 应 404")
	}
	if _, err := p.svc.ListPRsByRun(ctx, p.user, "run-unknown"); err == nil {
		t.Fatal("未知 run 列 PR 应 404")
	}
	if _, err := p.svc.GetWorkspaceUnit(ctx, p.user, "unit-unknown"); err == nil {
		t.Fatal("未知副本应 404")
	}

	// 已合并的 PR 不能再改 head（直接置位模拟并发合并完成）
	if _, err := p.pool.Exec(ctx,
		`UPDATE pr_ref SET merged = true, review_state = 'merged' WHERE workspace_id = $1 AND id = $2`,
		p.ws, explicit.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run.ID,
		PRInput{URL: prTestURL, HeadSHA: "sha-99", Number: &n42}); err == nil {
		t.Fatal("已合并的 PR 不应能改 head")
	} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "pr_already_merged" {
		t.Fatalf("已合并 PR 改 head: %+v", se)
	}

	// 终态 run 不再接 PR（queued 直接取消即终态）
	_, run3 := p.startRun("none")
	if _, err := p.svc.CancelRun(ctx, p.user, run3.ID, "不做了"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, _, err := p.svc.RegisterPR(ctx, p.agent1, run3.ID,
		PRInput{URL: "https://gitlab.example.com/g/p/-/merge_requests/77", HeadSHA: "sha-77"}); err == nil {
		t.Fatal("终态 run 不应接 PR")
	} else if se := mustSvcErr(t, err); se.Code != "run_terminal" || se.Details["state"] != domain.RunCancelled {
		t.Fatalf("终态登记: %+v", se)
	}

	p.events(p.ws)
}

// TestPRSecretRepoTokenFlowsToVCS 覆盖仓库凭据链路：repo.auth_secret_id → secret 信封解密 →
// VCS 调用带上 token；同时确认凭据不会进事件脊柱。
func TestPRSecretRepoTokenFlowsToVCS(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	fake := newFakeVCS()
	env, err := crypto.NewEnvelope([]byte(strings.Repeat("D", 32)), 1)
	if err != nil {
		t.Fatalf("envelope: %v", err)
	}
	if _, err := h.q.CreateEncryptionKey(ctx, sqlc.CreateEncryptionKeyParams{
		ID: "key-1", Provider: "env", KeyVersion: 1, Alg: "AES-256-GCM", Active: true,
	}); err != nil {
		t.Fatalf("encryption key: %v", err)
	}
	// 带空白：token 从密钥管理里取出来要能容错
	ct, err := env.Encrypt("key-1", []byte(" tok-secret\n"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if _, err := h.q.CreateSecret(ctx, sqlc.CreateSecretParams{
		ID: "sec-1", WorkspaceID: h.ws, Name: "gitlab-token", Ciphertext: ct, KeyID: "key-1", Scope: "repo",
	}); err != nil {
		t.Fatalf("secret: %v", err)
	}
	secID := "sec-1"
	if _, err := h.q.CreateRepo(ctx, sqlc.CreateRepoParams{
		ID: "repo-1", WorkspaceID: h.ws, HostKind: "gitlab", ExternalID: "g/p",
		CloneUrl: "https://gitlab.example.com/g/p.git", DefaultBranch: "main", AuthSecretID: &secID,
		EvidenceTrusted: true,
	}); err != nil {
		t.Fatalf("repo: %v", err)
	}
	svc, err := New(h.pool, h.appender(), Options{
		VCS: fake, VCSTokens: &SecretRepoTokenSource{Env: env},
		LeaseTTL: 45 * time.Second, Now: h.clock.Now,
	})
	if err != nil {
		t.Fatalf("service: %v", err)
	}
	h.svc = svc
	p := &prHarness{harness: h, fake: fake}

	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)
	p.seedMR(7, prTestHead, "opened")
	pr, _ := p.registerPR(run.ID, PRInput{RepoID: "repo-1", Reason: "对账导出"})
	if pr.RepoID != "repo-1" {
		t.Fatalf("显式 repo_id 未生效: %+v", pr)
	}
	p.seedPipeline(prTestHead, "success")
	ev := goodEvidence()
	ev.HeadSHA = prTestHead
	if _, err := p.done(p.agent1, run.ID, epoch, ev); err != nil {
		t.Fatalf("done: %v", err)
	}
	if len(fake.refs) == 0 {
		t.Fatal("核验未回读 VCS")
	}
	for _, ref := range fake.refs {
		if ref.Token != "tok-secret" {
			t.Fatalf("VCS 调用未带上解密后的凭据: %+v", ref)
		}
		if ref.BaseURL != "https://gitlab.example.com" || ref.ProjectID != "g/p" || ref.HostKind != "gitlab" {
			t.Fatalf("凭据链路里仓库定位不对: %+v", ref)
		}
	}
	if _, _, err := p.svc.MergePR(ctx, p.user, pr.ID, MergePRInput{Reason: "LGTM"}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	// 凭据明文不得出现在事件脊柱里（密钥不落审计）
	for _, e := range p.events(p.ws) {
		if strings.Contains(string(e.Payload), "tok-secret") || strings.Contains(derefStr(e.Reason), "tok-secret") {
			t.Fatalf("审计事件泄漏了 VCS 凭据: %s", e.Verb)
		}
	}
}

// TestEvidenceHumanOverrideOnlyAdmin 覆盖 human_override 兜底：仅 workspace admin/owner 可用，
// 且放行后仍写进事件脊柱（可追责），合并仍要经人。
func TestEvidenceHumanOverrideOnlyAdmin(t *testing.T) {
	ctx := context.Background()
	p := newPRHarness(t)
	_, run := p.startRun("")
	epoch := p.toWorking(run.ID)

	// agent 自称人工兜底 → 拒
	ev := goodEvidence()
	ev.ClaimedVerifiedBy = domain.VerifiedByHuman
	if _, err := p.done(p.agent1, run.ID, epoch, ev); err == nil {
		t.Fatal("agent 不得用 human_override 放行")
	} else if se := mustSvcErr(t, err); se.Details["reason_code"] != "override_not_allowed" {
		t.Fatalf("agent human_override: %+v", se)
	}
	epoch = p.resumeWorking(run.ID)

	// admin 兜底放行：verified_by = human_override，且审计链能看出是谁放的
	ev2 := goodEvidence()
	ev2.ClaimedVerifiedBy = domain.VerifiedByHuman
	rev, err := p.done(p.admin, run.ID, epoch, ev2)
	if err != nil {
		t.Fatalf("admin human_override: %v", err)
	}
	if rev.State != domain.RunReview || derefStr(rev.EvidenceVerifiedBy) != domain.VerifiedByHuman {
		t.Fatalf("state=%s verified_by=%s", rev.State, derefStr(rev.EvidenceVerifiedBy))
	}
	if doc := evidenceDoc(t, rev); doc["verified_by_actor"] != "user-admin" {
		t.Fatalf("兜底放行未记录责任人: %v", doc)
	}
	// 兜底放行不等于自证合并：agent 仍不能批准，批准由人做
	if _, err := p.svc.ReviewRun(ctx, p.agent1, run.ID, ReviewInput{Decision: "approve"}); err == nil {
		t.Fatal("降级放行后 agent 仍不得批准")
	}
	if merged, err := p.svc.ReviewRun(ctx, p.user, run.ID, ReviewInput{Decision: "approve", Reason: "人工兜底验收"}); err != nil || merged.State != domain.RunMerged {
		t.Fatalf("人批准兜底结果: %+v err=%v", merged, err)
	}
	if n := countVerb(p.events(p.ws), "run.block"); n != 1 {
		t.Fatalf("run.block 事件 = %d, want 1", n)
	}
	p.events(p.ws)
}

// lastEvent 取最后一个该 verb 的事件（链是按 seq 顺序读回的）。
func lastEvent(t *testing.T, events []sqlc.Event, verb string) sqlc.Event {
	t.Helper()
	var found *sqlc.Event
	for i, e := range events {
		if e.Verb == verb {
			found = &events[i]
		}
	}
	if found == nil {
		t.Fatalf("事件脊柱里没有 %s（全部：%v）", verb, verbs(events))
	}
	return *found
}
