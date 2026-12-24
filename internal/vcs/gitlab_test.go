package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 用 httptest 假 GitLab 跑通真实 HTTP 路径（请求方法/路径/头/体与状态码映射）。
// 本机没有可用 GitLab 实例，这里的契约验证以 GitLab REST v4 文档为准。

func newFakeGitLab(t *testing.T, h http.HandlerFunc) (*GitLab, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &GitLab{HTTP: srv.Client()}, srv
}

func TestPipelineForSHA(t *testing.T) {
	var gotPath, gotTok, gotQuery string
	client, srv := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotQuery = r.URL.RawQuery
		gotTok = r.Header.Get("PRIVATE-TOKEN")
		if r.Method != http.MethodGet {
			t.Errorf("method = %s", r.Method)
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"id": 77, "status": "success", "ref": "feature", "sha": "abc123",
			"web_url": "https://gitlab.example.com/g/p/-/pipelines/77", "source": "push",
		}})
	})
	ref := RepoRef{HostKind: "gitlab", BaseURL: srv.URL, ProjectID: "g/p", Token: "tok-1"}
	pl, err := client.PipelineForSHA(context.Background(), ref, "abc123")
	if err != nil {
		t.Fatalf("PipelineForSHA: %v", err)
	}
	if pl.ID != 77 || pl.Status != "success" || pl.SHA != "abc123" || pl.WebURL == "" {
		t.Fatalf("pipeline = %+v", pl)
	}
	if !strings.HasSuffix(gotPath, "/api/v4/projects/g%2Fp/pipelines") {
		t.Fatalf("path = %s", gotPath)
	}
	if gotTok != "tok-1" {
		t.Fatalf("token header = %q", gotTok)
	}
	if !strings.Contains(gotQuery, "sha=abc123") || !strings.Contains(gotQuery, "per_page=1") {
		t.Fatalf("query = %s", gotQuery)
	}
}

func TestPipelineForSHAErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"empty list", 200, `[]`, ErrPipelineNotFound},
		{"not found", 404, `{"message":"404 Project Not Found"}`, ErrPipelineNotFound},
		{"unauthorized", 401, `{"message":"401 Unauthorized"}`, ErrUnauthorized},
		{"forbidden", 403, `{"message":"403 Forbidden"}`, ErrUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, srv := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := client.PipelineForSHA(context.Background(),
				RepoRef{BaseURL: srv.URL, ProjectID: "42"}, "sha-1")
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	// 5xx 保留状态码摘要（不含凭据）
	client, srv := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(502)
		_, _ = io.WriteString(w, "bad gateway")
	})
	_, err := client.PipelineForSHA(context.Background(), RepoRef{BaseURL: srv.URL, ProjectID: "42", Token: "secret"}, "sha-1")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 502 {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaked token: %v", err)
	}
}

func TestMergeRequestForIID(t *testing.T) {
	client, srv := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/api/v4/projects/42/merge_requests/7" {
			t.Errorf("path = %s", r.URL.EscapedPath())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"iid": 7, "sha": "deadbeef", "state": "opened", "web_url": "https://h/-/mr/7",
			"source_branch": "feat", "target_branch": "main",
		})
	})
	mr, err := client.MergeRequestForIID(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "42"}, 7)
	if err != nil {
		t.Fatalf("MergeRequestForIID: %v", err)
	}
	if mr.IID != 7 || mr.SHA != "deadbeef" || mr.State != "opened" {
		t.Fatalf("mr = %+v", mr)
	}

	client2, srv2 := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	if _, err := client2.MergeRequestForIID(context.Background(), RepoRef{BaseURL: srv2.URL, ProjectID: "42"}, 7); !errors.Is(err, ErrMergeRequestNotFound) {
		t.Fatalf("404 err = %v", err)
	}
	client3, srv3 := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	if _, err := client3.MergeRequestForIID(context.Background(), RepoRef{BaseURL: srv3.URL, ProjectID: "42"}, 7); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("401 err = %v", err)
	}
}

func TestMergeMergeRequestSendsSHA(t *testing.T) {
	var method, path string
	var body map[string]any
	client, srv := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.EscapedPath()
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"state":"merged"}`)
	})
	err := client.MergeMergeRequest(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "g/p", Token: "tok"}, 9, "facefeed")
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if method != http.MethodPut || !strings.HasSuffix(path, "/api/v4/projects/g%2Fp/merge_requests/9/merge") {
		t.Fatalf("method=%s path=%s", method, path)
	}
	if body["sha"] != "facefeed" {
		t.Fatalf("body = %v (sha 必须随 merge 请求提交，确保合并的是被评审的 tip)", body)
	}
	// 非 2xx → StatusError
	client2, srv2 := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(406)
		_, _ = io.WriteString(w, `{"message":"SHA does not match HEAD"}`)
	})
	err = client2.MergeMergeRequest(context.Background(), RepoRef{BaseURL: srv2.URL, ProjectID: "1"}, 9, "x")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 406 {
		t.Fatalf("err = %v", err)
	}
}

func TestBaseURLFromCloneURL(t *testing.T) {
	ok := map[string]string{
		"https://gitlab.example.com/g/p.git": "https://gitlab.example.com",
		"http://127.0.0.1:8080/g/p":          "http://127.0.0.1:8080",
	}
	for in, want := range ok {
		got, err := BaseURLFromCloneURL(in)
		if err != nil || got != want {
			t.Errorf("BaseURLFromCloneURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "git@gitlab.com:g/p.git", "ssh://git@host/g/p", "ftp://host/x"} {
		if _, err := BaseURLFromCloneURL(bad); err == nil {
			t.Errorf("BaseURLFromCloneURL(%q) should fail", bad)
		}
	}
}
