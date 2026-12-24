package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Ping 实现 vcs.Pinger：GET /projects/:id，2xx 即 token 可用。
func (g *GitLab) Ping(ctx context.Context, repo RepoRef) error {
	if repo.BaseURL == "" || repo.ProjectID == "" {
		return fmt.Errorf("vcs: repo 缺少 base_url 或 project_id")
	}
	resp, err := g.do(ctx, http.MethodGet, projectEndpoint(repo.BaseURL, repo.ProjectID, ""), repo.Token, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ErrUnauthorized
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("vcs: 仓库不存在或不可见 (404): %s", truncate(raw, 200))
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
	}
	return nil
}

// EnsureWebhook 实现 vcs.WebhookProvisioner：同 URL hook 已存在则 PUT 更新 token，
// 否则 POST 创建。只订阅入站最小集（push / merge_request / pipeline）。
func (g *GitLab) EnsureWebhook(ctx context.Context, repo RepoRef, hookURL, secret string) error {
	if repo.BaseURL == "" || repo.ProjectID == "" {
		return fmt.Errorf("vcs: repo 缺少 base_url 或 project_id")
	}
	base := projectEndpoint(repo.BaseURL, repo.ProjectID, "/hooks")
	var hooks []struct {
		ID  int64  `json:"id"`
		URL string `json:"url"`
	}
	if err := g.getJSON(ctx, repo, base, &hooks); err != nil {
		return err
	}
	payload := map[string]any{"url": hookURL, "token": secret,
		"push_events": true, "merge_requests_events": true, "pipeline_events": true}
	want := strings.TrimRight(hookURL, "/")
	for _, hk := range hooks {
		if strings.TrimRight(hk.URL, "/") == want {
			resp, err := g.do(ctx, http.MethodPut, fmt.Sprintf("%s/%d", base, hk.ID), repo.Token, map[string]any{
				"token": secret, "push_events": true,
				"merge_requests_events": true, "pipeline_events": true,
			})
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
			}
			return nil
		}
	}
	resp, err := g.do(ctx, http.MethodPost, base, repo.Token, payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
	}
	return nil
}

func (g *GitLab) getJSON(ctx context.Context, repo RepoRef, endpoint string, out any) error {
	resp, err := g.do(ctx, http.MethodGet, endpoint, repo.Token, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &StatusError{Status: resp.StatusCode, Message: truncate(raw, 300)}
	}
	return json.Unmarshal(raw, out)
}

var (
	_ Pinger             = (*GitLab)(nil)
	_ WebhookProvisioner = (*GitLab)(nil)
)

// MergeRequestDiff 实现 GET /projects/:id/merge_requests/:iid/changes。
func (g *GitLab) MergeRequestDiff(ctx context.Context, repo RepoRef, iid int64) ([]DiffFile, error) {
	if repo.BaseURL == "" || repo.ProjectID == "" || iid <= 0 {
		return nil, errors.New("vcs: diff 需要 base_url/project_id/iid")
	}
	var out struct {
		Changes []struct {
			NewPath     string `json:"new_path"`
			OldPath     string `json:"old_path"`
			Diff        string `json:"diff"`
			NewFile     bool   `json:"new_file"`
			DeletedFile bool   `json:"deleted_file"`
			RenamedFile bool   `json:"renamed_file"`
		} `json:"changes"`
	}
	endpoint := projectEndpoint(repo.BaseURL, repo.ProjectID, fmt.Sprintf("/merge_requests/%d/changes", iid))
	if err := g.getJSON(ctx, repo, endpoint, &out); err != nil {
		return nil, err
	}
	files := make([]DiffFile, 0, len(out.Changes))
	for _, c := range out.Changes {
		path := c.NewPath
		if path == "" {
			path = c.OldPath
		}
		files = append(files, DiffFile{Path: path, Diff: c.Diff,
			NewFile: c.NewFile, DeletedFile: c.DeletedFile, RenamedFile: c.RenamedFile})
	}
	return files, nil
}

var _ DiffProvider = (*GitLab)(nil)
