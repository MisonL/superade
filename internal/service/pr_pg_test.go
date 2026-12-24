package service

// MISON-11（M4-E）：run↔代码↔PR 生命周期、证据核验与合并门的集成验收。
// 覆盖 SPEC-P1-03 §3/§4 与 ADR-010：每 run 独立工作副本及其回收、
// 证据不可自证（以 VCS 上该 SHA 的 CI 结论为唯一可信源）、仅 user 可合并。

import (
	"context"
	"encoding/json"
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
	prTestURL  = "https://gitlab.example.com/g/p/-/merge_requests/7"
	prTestHead = "sha-head"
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
	svc2 *Service
}

func newPRHarness(t *testing.T) *prHarness {
	t.Helper()
	h := newHarness(t)
	fake := newFakeVCS()
	svc, err := New(h.pool, h.appender(), Options{
		VCS: fake, LeaseTTL: 45 * time.Second, Now: h.clock.Now,
	})
	if err != nil {
		t.Fatalf("service: %v", err)
	}
	h.svc = svc
	return &prHarness{harness: h, fake: fake, svc2: svc}
}

// startRun 建需求并入队一个 run（ci_mode 由 issue 决定）。
func (p *prHarness) startRun(ciMode string) (sqlc.Issue, sqlc.Run) {
	p.t.Helper()
	iss := p.issueWith(p.user, p.project().ID, ciMode)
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

// unitForRun 读某 run 的全部工作副本（按创建时间）。
func (p *prHarness) unitsForRun(runID string) []sqlc.WorkspaceUnit {
	p.t.Helper()
	rows, err := p.svc.ListWorkspaceUnits(context.Background(), p.user, ListWorkspaceUnitsInput{RunID: runID})
	if err != nil {
		p.t.Fatalf("list units: %v", err)
	}
	return rows
}

// seedPipeline 让 fake 上某 SHA 有给定状态的流水线。
func (p *prHarness) seedPipeline(sha, status string) {
	p.fake.pipelines[sha] = vcs.Pipeline{
		ID: 101, Status: status, SHA: sha, Ref: "superade/run/x",
		WebURL: "https://gitlab.example.com/g/p/-/pipelines/101", Source: "push",
	}
}

// seedMR 让 fake 上某 IID 的 MR 当前状态/tip。
func (p *prHarness) seedMR(iid int64, sha, state string) {
	p.fake.mrs[iid] = vcs.MergeRequest{
		IID: iid, SHA: sha, State: state, WebURL: prTestURL,
		SourceBranch: "superade/run/x", TargetBranch: "main",
	}
}
