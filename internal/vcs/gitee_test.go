package vcs

// MISON-30：Gitee v5 适配器契约测试。全部走 httptest 假端点（不依赖真实 Gitee 凭据），
// 请求形状（方法/路径/表单/Authorization 头）按 gitee.com/api/v5 公开 swagger 钉死；
// 状态码映射与错误脱敏（凭据不得出现在错误文本/URL）一并锁住。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func newFakeGitee(t *testing.T, h http.HandlerFunc) (*Gitee, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Gitee{HTTP: srv.Client()}, srv
}

func TestGiteeOpenPullRequest(t *testing.T) {
	var method, path, auth, ctype string
	var form url.Values
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		method, path, auth, ctype = r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		_ = r.ParseForm()
		form = r.PostForm
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": 12, "state": "open", "html_url": "https://gitee.com/acme/app/pulls/12",
			"head": map[string]any{"sha": "sha-head", "ref": "superade/run/x"},
			"base": map[string]any{"ref": "main"},
		})
	})
	mr, err := client.OpenPullRequest(context.Background(),
		RepoRef{HostKind: "gitee", BaseURL: srv.URL, ProjectID: "acme/app", Token: "tok-1"},
		OpenRequest{Title: "feat: 对账导出", Head: "superade/run/x", Base: "main", Body: "证据见 run"})
	if err != nil {
		t.Fatalf("OpenPullRequest: %v", err)
	}
	if method != http.MethodPost || path != "/api/v5/repos/acme/app/pulls" {
		t.Fatalf("method=%s path=%s", method, path)
	}
	if auth != "Bearer tok-1" {
		t.Fatalf("auth header = %q（Gitee 走 Bearer 头，不允许 token 进 URL）", auth)
	}
	if ctype != "application/x-www-form-urlencoded" {
		t.Fatalf("content-type = %q", ctype)
	}
	if form.Get("title") != "feat: 对账导出" || form.Get("head") != "superade/run/x" ||
		form.Get("base") != "main" || form.Get("body") != "证据见 run" {
		t.Fatalf("form = %v", form)
	}
	if strings.Contains(path, "tok-1") {
		t.Fatal("token 泄漏进 URL 路径")
	}
	if mr.IID != 12 || mr.SHA != "sha-head" || mr.State != "opened" || mr.TargetBranch != "main" {
		t.Fatalf("projection = %+v", mr)
	}
}

func TestGiteeOpenPullRequestValidation(t *testing.T) {
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("参数非法时不应发起请求")
	})
	if _, err := client.OpenPullRequest(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app"}, OpenRequest{Title: "x"}); err == nil {
		t.Fatal("缺 head/base 应报错")
	}
	if _, err := client.OpenPullRequest(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "no-slug"}, OpenRequest{Title: "t", Head: "h", Base: "b"}); err == nil {
		t.Fatal("owner/repo 形状非法应报错")
	}
}

func TestGiteeMergeRequestForIID(t *testing.T) {
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/api/v5/repos/acme/app/pulls/7" {
			t.Errorf("path = %s", r.URL.EscapedPath())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": 7, "state": "merged", "html_url": "https://gitee.com/acme/app/pulls/7",
			"head": map[string]any{"sha": "deadbeef", "ref": "feat"},
			"base": map[string]any{"ref": "main"},
		})
	})
	mr, err := client.MergeRequestForIID(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app"}, 7)
	if err != nil {
		t.Fatalf("MergeRequestForIID: %v", err)
	}
	if mr.IID != 7 || mr.SHA != "deadbeef" || mr.State != "merged" {
		t.Fatalf("mr = %+v", mr)
	}

	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"not found", 404, ErrMergeRequestNotFound},
		{"unauthorized", 401, ErrUnauthorized},
		{"forbidden", 403, ErrUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, s := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status) })
			_, err := c.MergeRequestForIID(context.Background(), RepoRef{BaseURL: s.URL, ProjectID: "a/b"}, 1)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	// closed + merged_at 兜底为 merged（GitHub 系语义的 Gitee 变体）。
	c2, s2 := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": 3, "state": "closed", "merged_at": "2026-12-24T10:00:00+08:00",
			"head": map[string]any{"sha": "abc"},
		})
	})
	if mr2, err := c2.MergeRequestForIID(context.Background(), RepoRef{BaseURL: s2.URL, ProjectID: "a/b"}, 3); err != nil || mr2.State != "merged" {
		t.Fatalf("closed+merged_at 应归为 merged: %+v err=%v", mr2, err)
	}
}

func giteeCheckRuns(runs ...map[string]any) map[string]any {
	return map[string]any{"total_count": len(runs), "check_runs": runs}
}

func TestGiteePipelineForSHA(t *testing.T) {
	var gotPath, gotQuery string
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.EscapedPath(), r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(giteeCheckRuns(
			map[string]any{"id": 501, "name": "gitee-go/build", "head_sha": "abc123",
				"status": "completed", "conclusion": "success",
				"html_url": "https://gitee.com/acme/app/go/pipeline/executions/501"},
			map[string]any{"id": 502, "name": "gitee-go/test", "head_sha": "abc123",
				"status": "completed", "conclusion": "success"},
		))
	})
	pl, err := client.PipelineForSHA(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app"}, "abc123")
	if err != nil {
		t.Fatalf("PipelineForSHA: %v", err)
	}
	if gotPath != "/api/v5/repos/acme/app/commits/abc123/check-runs" {
		t.Fatalf("path = %s", gotPath)
	}
	if !strings.Contains(gotQuery, "filter=latest") {
		t.Fatalf("query = %s（应只取每个检查项的最近一次执行）", gotQuery)
	}
	if pl.Status != "success" || pl.ID != 501 || pl.SHA != "abc123" || pl.Source != "gitee_go" ||
		!strings.Contains(pl.WebURL, "executions/501") {
		t.Fatalf("pipeline = %+v", pl)
	}
}

func TestGiteePipelineAggregation(t *testing.T) {
	cases := []struct {
		name    string
		body    map[string]any
		want    string
		wantErr error
	}{
		{"empty list", giteeCheckRuns(), "", ErrPipelineNotFound},
		{"one running", giteeCheckRuns(
			map[string]any{"id": 1, "status": "in_progress", "conclusion": ""}), "running", nil},
		{"one failure", giteeCheckRuns(
			map[string]any{"id": 1, "status": "completed", "conclusion": "failure"}), "failure", nil},
		{"blank conclusion fail-closed", giteeCheckRuns(
			map[string]any{"id": 1, "status": "completed", "conclusion": ""}), "failure", nil},
		{"mixed success+failure", giteeCheckRuns(
			map[string]any{"id": 1, "status": "completed", "conclusion": "success"},
			map[string]any{"id": 2, "status": "completed", "conclusion": "cancelled"}), "cancelled", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(tc.body)
			})
			pl, err := client.PipelineForSHA(context.Background(),
				RepoRef{BaseURL: srv.URL, ProjectID: "a/b"}, "sha-1")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || pl.Status != tc.want {
				t.Fatalf("pipeline = %+v err = %v, want status %s", pl, err, tc.want)
			}
		})
	}
}

func TestGiteePipelineErrors(t *testing.T) {
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(502)
		_, _ = io.WriteString(w, "bad gateway")
	})
	_, err := client.PipelineForSHA(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "a/b", Token: "s3cret-token"}, "sha-1")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 502 {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "s3cret-token") {
		t.Fatalf("错误文本泄漏 token: %v", err)
	}
	c2, s2 := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	if _, err := c2.PipelineForSHA(context.Background(), RepoRef{BaseURL: s2.URL, ProjectID: "a/b"}, "s"); !errors.Is(err, ErrPipelineNotFound) {
		t.Fatalf("404 err = %v", err)
	}
	c3, s3 := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	if _, err := c3.PipelineForSHA(context.Background(), RepoRef{BaseURL: s3.URL, ProjectID: "a/b"}, "s"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401 err = %v", err)
	}
}

func TestGiteeMergeMergeRequest(t *testing.T) {
	var method, path, auth string
	var form url.Values
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		method, path, auth = r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization")
		_ = r.ParseForm()
		form = r.PostForm
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"merged":true}`)
	})
	err := client.MergeMergeRequest(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app", Token: "tok-9"}, 9, "facefeed")
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if method != http.MethodPut || path != "/api/v5/repos/acme/app/pulls/9/merge" {
		t.Fatalf("method=%s path=%s", method, path)
	}
	if auth != "Bearer tok-9" {
		t.Fatalf("auth = %q", auth)
	}
	if form.Get("merge_method") != "merge" {
		t.Fatalf("form = %v", form)
	}
	// Gitee 公开 v5 合并接口没有 sha 参数：防漂移靠调用方合并前回读 tip，这里钉死"不发明参数"。
	if _, ok := form["sha"]; ok {
		t.Fatal("Gitee merge 表单不应携带其 API 不支持的 sha 参数")
	}
	c2, s2 := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(405)
		_, _ = io.WriteString(w, `{"message":"合并存在冲突"}`)
	})
	err = c2.MergeMergeRequest(context.Background(), RepoRef{BaseURL: s2.URL, ProjectID: "a/b"}, 9, "x")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 405 {
		t.Fatalf("err = %v", err)
	}
}

func TestGiteeBaseArgs(t *testing.T) {
	g := NewGitee()
	if _, err := g.MergeRequestForIID(context.Background(), RepoRef{BaseURL: "https://gitee.com"}, 1); err == nil {
		t.Fatal("缺 project_id 应报错")
	}
	if err := g.MergeMergeRequest(context.Background(),
		RepoRef{BaseURL: "https://gitee.com", ProjectID: "acme/app"}, 0, "x"); err == nil {
		t.Fatal("number<=0 应报错")
	}
}
