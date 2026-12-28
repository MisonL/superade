// gitee.go 是 Gitee 公开 Open API v5 的最小适配（MISON-30，SPEC-P1-01 §4 P1b Must）。
// 与 GitLab 适配器同构：仓库校验、开 PR、读 PR 状态 + tip SHA、读 CI 结论、合并 PR。
//
// 契约依据（Gitee 官方公开文档，非任何第三方实现）：
//   - 鉴权：个人访问令牌走 `Authorization: Bearer <token>` 头（官方文档同时允许
//     ?access_token= 查询参数；本项目刻意不把凭据放进 URL，避免错误文本/上游日志泄token）。
//   - 单个 PR：GET /api/v5/repos/{owner}/{repo}/pulls/{number}，state ∈ open|closed|merged，
//     实际 tip 取 head.sha。
//   - 开 PR：POST /api/v5/repos/{owner}/{repo}/pulls（form：title/head/base/body）。
//   - 合并：PUT /api/v5/repos/{owner}/{repo}/pulls/{number}/merge（form：merge_method）。
//     公开 v5 的合并接口没有 sha 防漂移参数：调用方（service 合并门）必须已在合并前
//     回读并核对 PR tip == 被评审 head，这是本适配的边界。
//   - CI 结论：Gitee Go 以提交检查（check run）呈现：
//     GET /api/v5/repos/{owner}/{repo}/commits/{sha}/check-runs?filter=latest。
//     公开 v5 没有独立的 pipeline 资源，check-runs 即"该 SHA 的 CI 结论"唯一机器可读源。
//
// 凭证纪律与 GitLab 适配一致：不落盘、不进日志，错误文本做 token 脱敏。
package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/superade/superade/internal/observability"
)

// ErrUnsupportedHost 表示该 host_kind 尚未装配适配器（codeup/coding/gitea 等属 P2+ 留位）。
var ErrUnsupportedHost = errors.New("vcs: 该 host_kind 没有可用适配器")

// Gitee 是 Gitee 公开站（gitee.com）Open API v5 的最小实现。
type Gitee struct {
	HTTP *http.Client
}

// NewGitee 返回带超时的客户端：一次 VCS 调用不允许无限期占着事务。
func NewGitee() *Gitee {
	return &Gitee{HTTP: &http.Client{Timeout: 15 * time.Second}}
}

func (g *Gitee) httpClient() *http.Client {
	if g != nil && g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// giteeRepoSlug 把 repo.external_id 拆成 Gitee API 需要的 owner/repo 两段。
// Gitee 仓库路径恒为「空间/仓库」两级；不符合的形状显式报错，不猜。
func giteeRepoSlug(projectID string) (owner, repo string, err error) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(projectID), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("vcs: gitee 仓库标识应为 owner/repo，got %q", projectID)
	}
	return parts[0], parts[1], nil
}

// giteeRepoEndpoint 组装 /api/v5/repos/{owner}/{repo}{suffix}。
func giteeRepoEndpoint(base, projectID, suffix string) (string, error) {
	owner, repo, err := giteeRepoSlug(projectID)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(base, "/") + "/api/v5/repos/" +
		url.PathEscape(owner) + "/" + url.PathEscape(repo) + suffix, nil
}

func (g *Gitee) checkArgs(repo RepoRef) error {
	if repo.BaseURL == "" || repo.ProjectID == "" {
		return errors.New("vcs: repo 缺少 base_url 或 project_id")
	}
	return nil
}

// do 发起一次调用；form 非 nil 时以 x-www-form-urlencoded 送参（Gitee v5 的写接口是表单风格）。
// 返回的 error 一律经过 token 脱敏：传输层错误文本会内嵌完整 URL，绝不允许带出凭据。
func (g *Gitee) do(ctx context.Context, method, endpoint, token string, form url.Values) (*http.Response, error) {
	var rdr io.Reader
	if form != nil {
		rdr = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return nil, g.sanitize(err, token)
	}
	observability.ApplyRequestID(ctx, req.Header)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, derr := g.httpClient().Do(req)
	if derr != nil {
		return nil, g.sanitize(derr, token)
	}
	return resp, nil
}

// sanitize 把错误文本里出现的 token 明文替换为占位符（防御性：当前 token 不进 URL，
// 但任何一层（重定向、代理）把凭据回显进错误时都不致外漏）。
func (g *Gitee) sanitize(err error, token string) error {
	msg := err.Error()
	if t := strings.TrimSpace(token); t != "" && strings.Contains(msg, t) {
		msg = strings.ReplaceAll(msg, t, "[redacted]")
	}
	return errors.New(msg)
}

// mapStatus 把 Gitee 的状态码归一到与 GitLab 适配相同的哨兵错误语义。
func giteeStatusErr(resp *http.Response, raw []byte, notFound error) error {
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return notFound
	default:
		return &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
	}
}

type giteePull struct {
	Number   int64  `json:"number"`
	State    string `json:"state"`
	HTMLURL  string `json:"html_url"`
	MergedAt string `json:"merged_at"`
	// Mergeable 是 Gitee v5 pull 详情的"是否可合并"布尔；指针区分"没给字段"与
	// "给了 false"——前者不能判成冲突（MISON-43 口径：空 = 未知，不是事实）。
	Mergeable *bool `json:"mergeable"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// toMergeRequest 把 Gitee PR 投影成与 GitLab MR 同形的最小结构。
// state 归一：open→opened（与 MergeRequest.State 的既有取值域对齐）；
// closed 但 merged_at 非空时按 merged 处理（与 GitHub 系语义一致的兜底）。
func (p giteePull) toMergeRequest(fallbackIID int64) MergeRequest {
	state := strings.TrimSpace(p.State)
	switch state {
	case "open":
		state = "opened"
	case "closed":
		if strings.TrimSpace(p.MergedAt) != "" {
			state = "merged"
		}
	}
	iid := p.Number
	if iid == 0 {
		iid = fallbackIID
	}
	mergeStatus := ""
	switch {
	case p.Mergeable == nil: // 托管没给：未知，不当"没冲突"也不当"冲突"
	case *p.Mergeable:
		mergeStatus = "can_be_merged"
	default:
		mergeStatus = "cannot_be_merged"
	}
	out := MergeRequest{
		IID: iid, SHA: p.Head.SHA, State: state, WebURL: p.HTMLURL,
		SourceBranch: p.Head.Ref, TargetBranch: p.Base.Ref,
		MergeStatus: mergeStatus,
		Author:      strings.TrimSpace(p.User.Login),
	}
	// Gitee v5 详情给了 merged_at 时一并投影（RFC3339 系），解析失败按零值——
	// 合并事实本身由 state/merged_at 组合判定，时间在回流里只是留痕精度。
	if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(p.MergedAt)); err == nil {
		out.MergedAt = ts
	}
	return out
}

// MergeRequestForIID 实现 GET /api/v5/repos/{owner}/{repo}/pulls/{number}。
// 入参 iid 是 Gitee 的 PR 序号（number，仓库内递增）。
func (g *Gitee) MergeRequestForIID(ctx context.Context, repo RepoRef, iid int64) (MergeRequest, error) {
	if err := g.checkArgs(repo); err != nil {
		return MergeRequest{}, err
	}
	if iid <= 0 {
		return MergeRequest{}, errors.New("vcs: pull request number 必须为正")
	}
	endpoint, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID, fmt.Sprintf("/pulls/%d", iid))
	if err != nil {
		return MergeRequest{}, err
	}
	resp, err := g.do(ctx, http.MethodGet, endpoint, repo.Token, nil)
	if err != nil {
		return MergeRequest{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return MergeRequest{}, giteeStatusErr(resp, raw, ErrMergeRequestNotFound)
	}
	var pr giteePull
	if err := json.Unmarshal(raw, &pr); err != nil {
		return MergeRequest{}, fmt.Errorf("vcs: decode pull request: %w", err)
	}
	return pr.toMergeRequest(iid), nil
}

// OpenRequest 是开 PR 的最小入参（head/base 都是分支名；Gitee 跨仓格式为 path:branch，
// 由调用方按 Gitee 原样传入）。
type OpenRequest struct {
	Title string
	Head  string
	Base  string
	Body  string
}

// OpenPullRequest 实现 PullRequestOpener：POST /api/v5/repos/{owner}/{repo}/pulls。
// 返回投影后的 PR（含真实 number 与 head.sha），供登记/回读链路直接使用。
func (g *Gitee) OpenPullRequest(ctx context.Context, repo RepoRef, in OpenRequest) (MergeRequest, error) {
	if err := g.checkArgs(repo); err != nil {
		return MergeRequest{}, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Head) == "" || strings.TrimSpace(in.Base) == "" {
		return MergeRequest{}, errors.New("vcs: 开 PR 需要 title/head/base")
	}
	endpoint, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID, "/pulls")
	if err != nil {
		return MergeRequest{}, err
	}
	form := url.Values{
		"title": {in.Title},
		"head":  {in.Head},
		"base":  {in.Base},
	}
	if strings.TrimSpace(in.Body) != "" {
		form.Set("body", in.Body)
	}
	resp, err := g.do(ctx, http.MethodPost, endpoint, repo.Token, form)
	if err != nil {
		return MergeRequest{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return MergeRequest{}, giteeStatusErr(resp, raw, ErrMergeRequestNotFound)
	}
	var pr giteePull
	if err := json.Unmarshal(raw, &pr); err != nil {
		return MergeRequest{}, fmt.Errorf("vcs: decode created pull request: %w", err)
	}
	return pr.toMergeRequest(0), nil
}

// MergeMergeRequest 实现 PUT /api/v5/repos/{owner}/{repo}/pulls/{number}/merge。
// Gitee 公开 v5 不接受合并时携带 sha 做防漂移断言（GitLab 可以）：调用方必须先经
// MergeRequestForIID 核对 tip 再合并（service.mergePRTx 已保证），本方法如实透传。
func (g *Gitee) MergeMergeRequest(ctx context.Context, repo RepoRef, iid int64, sha string) error {
	if err := g.checkArgs(repo); err != nil {
		return err
	}
	if iid <= 0 {
		return errors.New("vcs: merge 需要 pull request number")
	}
	endpoint, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID, fmt.Sprintf("/pulls/%d/merge", iid))
	if err != nil {
		return err
	}
	form := url.Values{"merge_method": {"merge"}, "prune_source_branch": {"false"}}
	resp, err := g.do(ctx, http.MethodPut, endpoint, repo.Token, form)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	default:
		return giteeStatusErr(resp, raw, ErrMergeRequestNotFound)
	}
}

// sha 仅作为与 GitLab 接口对齐的提示参数；Gitee check-runs 按 ref 查询，这里恒以 sha 定位。
type giteeCheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	DetailsURL string `json:"details_url"`
}

type giteeCheckRunList struct {
	TotalCount int64           `json:"total_count"`
	CheckRuns  []giteeCheckRun `json:"check_runs"`
}

// PipelineForSHA 实现 GET /api/v5/repos/{owner}/{repo}/commits/{sha}/check-runs?filter=latest。
// 聚合口径（写死，供证据核验消费）：
//   - 无检查项 → ErrPipelineNotFound（"该 head_sha 没有 CI 记录"）；
//   - 存在未完成项 → Status=running（不放行，等待或打回由上层决定）；
//   - 全部完成且 conclusion 全为 success → Status=success（唯一放行态）；
//   - 任一非 success → 取首个失败 conclusion 原样呈现（failure/cancelled/...，fail-closed）。
//
// WebURL 取首个 check run 的页面地址，作为可信 ci_ref；缺失时由上层回退到
// "<host_kind>:pipeline:<id>" 形态的稳定引用。
func (g *Gitee) PipelineForSHA(ctx context.Context, repo RepoRef, sha string) (Pipeline, error) {
	if err := g.checkArgs(repo); err != nil {
		return Pipeline{}, err
	}
	if strings.TrimSpace(sha) == "" {
		return Pipeline{}, errors.New("vcs: empty sha")
	}
	endpoint, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID,
		"/commits/"+url.PathEscape(sha)+"/check-runs?filter=latest&per_page=100")
	if err != nil {
		return Pipeline{}, err
	}
	resp, err := g.do(ctx, http.MethodGet, endpoint, repo.Token, nil)
	if err != nil {
		return Pipeline{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Pipeline{}, giteeStatusErr(resp, raw, ErrPipelineNotFound)
	}
	var out giteeCheckRunList
	if err := json.Unmarshal(raw, &out); err != nil {
		return Pipeline{}, fmt.Errorf("vcs: decode check runs: %w", err)
	}
	runs := out.CheckRuns
	if len(runs) == 0 {
		return Pipeline{}, ErrPipelineNotFound
	}
	status := aggregateGiteeCheckRuns(runs)
	first := runs[0]
	web := first.HTMLURL
	if web == "" {
		web = first.DetailsURL
	}
	return Pipeline{
		ID: first.ID, Status: status, SHA: first.HeadSHA,
		WebURL: web, Source: "gitee_go",
	}, nil
}

// CommentMergeRequest 实现 POST /api/v5/repos/{owner}/{repo}/pulls/{number}/comments
// （MISON-39 降级留痕：验收门降级合并要在 PR 侧写明「未经独立评审 + 已跑证据」）。
func (g *Gitee) CommentMergeRequest(ctx context.Context, repo RepoRef, iid int64, body string) error {
	if err := g.checkArgs(repo); err != nil {
		return err
	}
	if iid <= 0 || strings.TrimSpace(body) == "" {
		return errors.New("vcs: comment 需要 pull request number 与 body")
	}
	endpoint, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID, fmt.Sprintf("/pulls/%d/comments", iid))
	if err != nil {
		return err
	}
	resp, err := g.do(ctx, http.MethodPost, endpoint, repo.Token, url.Values{"body": {body}})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return giteeStatusErr(resp, raw, ErrMergeRequestNotFound)
	}
	return nil
}

var (
	_ Client                = (*Gitee)(nil)
	_ PullRequestOpener     = (*Gitee)(nil)
	_ MergeRequestCommenter = (*Gitee)(nil)
)

// aggregateGiteeCheckRuns 把同一 SHA 的多个 check run 收敛成单一带语结论：
// 任一未完成 → running；全部完成且 conclusion 全为 success → success；
// 任一非 success → 该失败态原样呈现（空 conclusion 按 failure，fail-closed）。
func aggregateGiteeCheckRuns(runs []giteeCheckRun) string {
	for _, cr := range runs {
		if !strings.EqualFold(cr.Status, "completed") {
			return "running"
		}
		if !strings.EqualFold(cr.Conclusion, "success") {
			if c := strings.TrimSpace(cr.Conclusion); c != "" {
				return c
			}
			return "failure"
		}
	}
	return "success"
}
