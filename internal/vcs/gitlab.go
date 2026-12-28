// Package vcs 是代码托管平台的最小 API 客户端（P1a 仅 GitLab，SPEC-P1-04 锁定）。
// 只做两件事：按 SHA 查流水线结论（证据核验的唯一可信源）与合并 MR（合并门）。
// 凭证由调用方从 secret 解出后传入，本包不落盘、不记日志。
package vcs

import (
	"bytes"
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

// 哨兵错误：让 service 层把"没有流水线 / 凭证不对 / MR 不存在"映射成稳定 code。
var (
	ErrPipelineNotFound     = errors.New("vcs: no pipeline for sha")
	ErrUnauthorized         = errors.New("vcs: unauthorized")
	ErrMergeRequestNotFound = errors.New("vcs: merge request not found")
)

// StatusError 是 VCS 返回非预期状态码时的错误，携带状态码与响应摘要（不含凭据）。
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("vcs: status %d: %s", e.Status, e.Message)
}

// RepoRef 是调用一次 VCS API 所需的仓库定位信息。
type RepoRef struct {
	HostKind  string // gitlab
	BaseURL   string // 如 https://gitlab.example.com（由 clone_url 推导并校验）
	ProjectID string // repo.external_id（GitLab 的 id 或 "group/project"）
	Token     string // 解密后的访问令牌；空则不带认证头
}

// Pipeline 是 GitLab 流水线的最小投影。
type Pipeline struct {
	ID     int64
	Status string
	Ref    string
	SHA    string
	WebURL string
	Source string
}

// MergeRequest 是 GitLab MR 的最小投影。SHA 是该 MR 当前实际 tip，证据核验以它为准。
// MISON-43 起带上状态回流要用的托管侧事实：
//   - MergeStatus：GitLab REST 实际吐 5 值（评审 P1：多出 checking 与
//     cannot_be_merged_recheck，均为推送后重算的瞬时态），投影处归一到
//     can_be_merged | cannot_be_merged | unchecked 白名单——两个 recheck 态语义同
//     "可合并性未定"折成 unchecked，词表外的值折成空串（未知，不是事实）。
//     空串 = 该 host/版本没给这个字段或给了不认识的词，不能当作"没冲突"。
//   - MergedAt：托管侧合并时间（零值 = 未提供）；MergedBy/Author 是托管侧用户名，
//     供回流映射平台用户与留痕展示，映射不到不冒充。
type MergeRequest struct {
	IID          int64
	SHA          string
	State        string // opened | merged | closed
	WebURL       string
	SourceBranch string
	TargetBranch string
	MergeStatus  string
	MergedAt     time.Time
	MergedBy     string
	Author       string
}

// Client 是证据核验与合并门依赖的 VCS 能力抽象；测试用 httptest 假服务跑通真实 HTTP 路径。
type Client interface {
	// PipelineForSHA 返回该仓库该 commit 的最新流水线；没有时返回 ErrPipelineNotFound。
	PipelineForSHA(ctx context.Context, repo RepoRef, sha string) (Pipeline, error)
	// MergeRequestForIID 读 MR 当前状态与实际 tip SHA（head_sha==PR tip 的判定来源）。
	MergeRequestForIID(ctx context.Context, repo RepoRef, iid int64) (MergeRequest, error)
	// MergeMergeRequest 以指定 SHA 合并 MR（防合并前 tip 漂移被静默接受）。
	MergeMergeRequest(ctx context.Context, repo RepoRef, iid int64, sha string) error
}

// GitLab 是 GitLab REST API v4 的最小实现。
type GitLab struct {
	HTTP *http.Client
}

// NewGitLab 返回带超时的客户端：一次 VCS 调用不允许无限期占着事务。
func NewGitLab() *GitLab {
	return &GitLab{HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// BaseURLFromCloneURL 从 clone_url 推导 API 根地址（scheme://host）。只接受 http/https。
func BaseURLFromCloneURL(cloneURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(cloneURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("vcs: clone_url 不是合法的 http(s) 地址")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", fmt.Errorf("vcs: 不支持的 clone_url scheme: %s", u.Scheme)
	}
	return u.Scheme + "://" + u.Host, nil
}

func (g *GitLab) httpClient() *http.Client {
	if g != nil && g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func projectEndpoint(base, projectID, suffix string) string {
	return strings.TrimRight(base, "/") + "/api/v4/projects/" + url.PathEscape(projectID) + suffix
}

func (g *GitLab) do(ctx context.Context, method, endpoint string, token string, body any) (*http.Response, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rdr)
	if err != nil {
		return nil, err
	}
	// M5-E：出站透传 request_id，托管侧调用可与本服务日志串联排障。
	observability.ApplyRequestID(ctx, req.Header)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	return g.httpClient().Do(req)
}

type gitlabPipeline struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	Ref    string `json:"ref"`
	SHA    string `json:"sha"`
	WebURL string `json:"web_url"`
	Source string `json:"source"`
}

// PipelineForSHA 实现 GET /projects/:id/pipelines?sha=...&per_page=1。
func (g *GitLab) PipelineForSHA(ctx context.Context, repo RepoRef, sha string) (Pipeline, error) {
	if repo.BaseURL == "" || repo.ProjectID == "" {
		return Pipeline{}, errors.New("vcs: repo 缺少 base_url 或 project_id")
	}
	if strings.TrimSpace(sha) == "" {
		return Pipeline{}, errors.New("vcs: empty sha")
	}
	endpoint := projectEndpoint(repo.BaseURL, repo.ProjectID,
		"/pipelines?sha="+url.QueryEscape(sha)+"&per_page=1&order_by=id&sort=desc")
	resp, err := g.do(ctx, http.MethodGet, endpoint, repo.Token, nil)
	if err != nil {
		return Pipeline{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return Pipeline{}, ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return Pipeline{}, ErrPipelineNotFound
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return Pipeline{}, &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
	}
	var rows []gitlabPipeline
	if err := json.Unmarshal(raw, &rows); err != nil {
		return Pipeline{}, fmt.Errorf("vcs: decode pipelines: %w", err)
	}
	if len(rows) == 0 {
		return Pipeline{}, ErrPipelineNotFound
	}
	p := rows[0]
	return Pipeline{ID: p.ID, Status: p.Status, Ref: p.Ref, SHA: p.SHA, WebURL: p.WebURL, Source: p.Source}, nil
}

// normalizeMergeStatus 把 GitLab merge_status 的实际词表收口到 pr_ref 白名单
// （0019 的 CHECK）：直传破窗值会让服务端读回事务整轮回滚（评审 P1）。
func normalizeMergeStatus(v string) string {
	switch s := strings.ToLower(strings.TrimSpace(v)); s {
	case "can_be_merged", "cannot_be_merged", "unchecked":
		return s
	case "checking", "cannot_be_merged_recheck":
		// 重算中的瞬时态：语义是"可合并性未定"，与 unchecked 同类，不是冲突事实。
		return "unchecked"
	default:
		return "" // 未知词 = 未知，交给 service 层跳过写入
	}
}

type gitlabMergeRequest struct {
	IID          int64  `json:"iid"`
	SHA          string `json:"sha"`
	State        string `json:"state"`
	WebURL       string `json:"web_url"`
	SourceBranch string `json:"source_branch"`
	TargetBranch string `json:"target_branch"`
	MergeStatus  string `json:"merge_status"`
	MergedAt     string `json:"merged_at"`
	User         struct {
		Username string `json:"username"`
	} `json:"user"`
	MergeUser *struct {
		Username string `json:"username"`
	} `json:"merge_user"`
}

// MergeRequestForIID 实现 GET /projects/:id/merge_requests/:iid。
func (g *GitLab) MergeRequestForIID(ctx context.Context, repo RepoRef, iid int64) (MergeRequest, error) {
	if repo.BaseURL == "" || repo.ProjectID == "" {
		return MergeRequest{}, errors.New("vcs: repo 缺少 base_url 或 project_id")
	}
	if iid <= 0 {
		return MergeRequest{}, errors.New("vcs: merge request iid 必须为正")
	}
	endpoint := projectEndpoint(repo.BaseURL, repo.ProjectID,
		fmt.Sprintf("/merge_requests/%d", iid))
	resp, err := g.do(ctx, http.MethodGet, endpoint, repo.Token, nil)
	if err != nil {
		return MergeRequest{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return MergeRequest{}, ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return MergeRequest{}, ErrMergeRequestNotFound
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return MergeRequest{}, &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
	}
	var mr gitlabMergeRequest
	if err := json.Unmarshal(raw, &mr); err != nil {
		return MergeRequest{}, fmt.Errorf("vcs: decode merge request: %w", err)
	}
	if mr.IID == 0 {
		mr.IID = iid
	}
	out := MergeRequest{
		IID: mr.IID, SHA: mr.SHA, State: mr.State, WebURL: mr.WebURL,
		SourceBranch: mr.SourceBranch, TargetBranch: mr.TargetBranch,
		MergeStatus: normalizeMergeStatus(mr.MergeStatus),
		Author:      strings.TrimSpace(mr.User.Username),
	}
	if mr.MergeUser != nil {
		out.MergedBy = strings.TrimSpace(mr.MergeUser.Username)
	}
	if ts, terr := time.Parse(time.RFC3339, strings.TrimSpace(mr.MergedAt)); terr == nil {
		out.MergedAt = ts
	}
	return out, nil
}

// MergeMergeRequest 实现 PUT /projects/:id/merge_requests/:iid/merge，带 sha 参数确保合并的就是被评审的 tip。
func (g *GitLab) MergeMergeRequest(ctx context.Context, repo RepoRef, iid int64, sha string) error {
	if repo.BaseURL == "" || repo.ProjectID == "" {
		return errors.New("vcs: repo 缺少 base_url 或 project_id")
	}
	if iid <= 0 || strings.TrimSpace(sha) == "" {
		return errors.New("vcs: merge 需要 mr iid 与 sha")
	}
	endpoint := projectEndpoint(repo.BaseURL, repo.ProjectID,
		fmt.Sprintf("/merge_requests/%d/merge", iid))
	resp, err := g.do(ctx, http.MethodPut, endpoint, repo.Token, map[string]any{
		"sha":                         sha,
		"should_remove_source_branch": false,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return ErrMergeRequestNotFound
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	default:
		return &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
	}
}

func truncate(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n]
	}
	return s
}

// CommentMergeRequest 实现 POST /projects/:id/merge_requests/:iid/notes（MISON-39 降级留痕）。
func (g *GitLab) CommentMergeRequest(ctx context.Context, repo RepoRef, iid int64, body string) error {
	if repo.BaseURL == "" || repo.ProjectID == "" {
		return errors.New("vcs: repo 缺少 base_url 或 project_id")
	}
	if iid <= 0 || strings.TrimSpace(body) == "" {
		return errors.New("vcs: comment 需要 mr iid 与 body")
	}
	endpoint := projectEndpoint(repo.BaseURL, repo.ProjectID,
		fmt.Sprintf("/merge_requests/%d/notes", iid))
	resp, err := g.do(ctx, http.MethodPost, endpoint, repo.Token, map[string]any{"body": body})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return ErrMergeRequestNotFound
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	default:
		return &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
	}
}

var _ MergeRequestCommenter = (*GitLab)(nil)
