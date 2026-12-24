package vcs

// MISON-30：Router 按 HostKind 分派的契约测试——同一个 vcs 入口，
// gitlab 调用打到 /api/v4、gitee 调用打到 /api/v5；未支持 kind 显式报错。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestRouterDispatchByHostKind(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.EscapedPath())
		mu.Unlock()
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/g%2Fp/merge_requests/5":
			_ = json.NewEncoder(w).Encode(map[string]any{"iid": 5, "sha": "gl-sha", "state": "opened"})
		case "/api/v5/repos/acme/app/pulls/6":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 6, "state": "open", "head": map[string]any{"sha": "ge-sha"},
			})
		default:
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(srv.Close)
	router := NewRouter(&GitLab{HTTP: srv.Client()}, &Gitee{HTTP: srv.Client()})

	mr, err := router.MergeRequestForIID(context.Background(),
		RepoRef{HostKind: "gitlab", BaseURL: srv.URL, ProjectID: "g/p"}, 5)
	if err != nil || mr.SHA != "gl-sha" {
		t.Fatalf("gitlab dispatch: %+v err=%v", mr, err)
	}
	mr2, err := router.MergeRequestForIID(context.Background(),
		RepoRef{HostKind: "gitee", BaseURL: srv.URL, ProjectID: "acme/app"}, 6)
	if err != nil || mr2.SHA != "ge-sha" || mr2.State != "opened" {
		t.Fatalf("gitee dispatch: %+v err=%v", mr2, err)
	}
	if len(paths) != 2 || paths[0] != "GET /api/v4/projects/g%2Fp/merge_requests/5" ||
		paths[1] != "GET /api/v5/repos/acme/app/pulls/6" {
		t.Fatalf("paths = %v", paths)
	}
}

func TestRouterUnsupportedKind(t *testing.T) {
	router := NewRouter(&GitLab{}, nil)
	ref := RepoRef{HostKind: "codeup", BaseURL: "https://codeup.example.com", ProjectID: "a/b"}
	if _, err := router.PipelineForSHA(context.Background(), ref, "sha"); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("PipelineForSHA err = %v", err)
	}
	if err := router.Ping(context.Background(), ref); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("Ping err = %v", err)
	}
	if err := router.EnsureWebhook(context.Background(), ref, "u", "s"); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("EnsureWebhook err = %v", err)
	}
	if _, err := router.OpenPullRequest(context.Background(), ref, OpenRequest{}); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("OpenPullRequest err = %v", err)
	}
	// gitee 适配器未装配（nil）同样显式拒绝，绝不静默落到 gitlab。
	if err := router.MergeMergeRequest(context.Background(),
		RepoRef{HostKind: "gitee", BaseURL: "https://gitee.com", ProjectID: "a/b"}, 1, "sha"); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("nil gitee err = %v", err)
	}
}

func TestRouterOptionalCapabilityFallback(t *testing.T) {
	// 已知 kind 但客户端不支持该能力：明确的能力错误（不是 ErrUnsupportedHost）。
	router := NewRouter(&GitLab{}, &Gitee{})
	// GitLab 当前没有实现 PullRequestOpener（服务端开 PR 属 Gitee 路径新能力）。
	if _, err := router.OpenPullRequest(context.Background(),
		RepoRef{HostKind: "gitlab", BaseURL: "https://gl.example.com", ProjectID: "g/p"},
		OpenRequest{Title: "t", Head: "h", Base: "b"}); err == nil || errors.Is(err, ErrUnsupportedHost) ||
		!strings.Contains(err.Error(), "不支持服务端开 PR") {
		t.Fatalf("capability err = %v", err)
	}
}
