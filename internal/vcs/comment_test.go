package vcs

// MISON-39（ADR-019）：降级留痕要求把"未经独立评审 + 已跑证据"写到托管侧 PR 上，
// CommentMergeRequest 是那条评论的出站面。契约测试按既有 fake server 手法：
// 方法/路径/鉴权头/载荷形状 + 失败路径不静默。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"testing"
)

func TestGitLabCommentMergeRequest(t *testing.T) {
	var gotMethod, gotPath, gotTok string
	var gotBody map[string]any
	client, srv := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotTok = r.Method, r.URL.EscapedPath(), r.Header.Get("PRIVATE-TOKEN")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id": 1}`))
	})
	err := client.CommentMergeRequest(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "g/p", Token: "tok-1"}, 7, "未经独立评审（降级合并）")
	if err != nil {
		t.Fatalf("CommentMergeRequest: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v4/projects/g%2Fp/merge_requests/7/notes" {
		t.Fatalf("method/path = %s %s", gotMethod, gotPath)
	}
	if gotTok != "tok-1" || gotBody["body"] != "未经独立评审（降级合并）" {
		t.Fatalf("auth/body = %v %v", gotTok, gotBody)
	}

	// 404 必须显式报错（PR 评论失败要能被调用方如实记录，不许静默成功）。
	failing, fsrv := newFakeGitLab(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	err = failing.CommentMergeRequest(context.Background(), RepoRef{BaseURL: fsrv.URL, ProjectID: "g/p"}, 8, "x")
	if !errors.Is(err, ErrMergeRequestNotFound) {
		t.Fatalf("404 = %v, want ErrMergeRequestNotFound", err)
	}

	// 参数形状校验在出站之前。
	if err := client.CommentMergeRequest(context.Background(), RepoRef{BaseURL: srv.URL, ProjectID: "g/p"}, 0, "x"); err == nil {
		t.Fatal("iid<=0 必须报错")
	}
	if err := client.CommentMergeRequest(context.Background(), RepoRef{BaseURL: srv.URL, ProjectID: "g/p"}, 7, "  "); err == nil {
		t.Fatal("空 body 必须报错")
	}
}

func TestGiteeCommentMergeRequest(t *testing.T) {
	var gotMethod, gotPath, gotAuth, gotCT string
	var gotForm url.Values
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.EscapedPath()
		gotAuth, gotCT = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		_ = r.ParseForm()
		gotForm = r.PostForm
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1})
	})
	err := client.CommentMergeRequest(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app", Token: "tk"}, 7, "降级合并留痕")
	if err != nil {
		t.Fatalf("CommentMergeRequest: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v5/repos/acme/app/pulls/7/comments" {
		t.Fatalf("method/path = %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer tk" || gotForm.Get("body") != "降级合并留痕" {
		t.Fatalf("auth/form = %s %v", gotAuth, gotForm)
	}
	if gotCT != "application/x-www-form-urlencoded" {
		t.Fatalf("content-type = %s", gotCT)
	}
}

func TestRouterCommentDispatch(t *testing.T) {
	// gitee kind 派给 gitee 适配器；未装配对应 kind 显式报错。
	var hit bool
	gitee, srv := newFakeGitee(t, func(w http.ResponseWriter, _ *http.Request) {
		hit = true
		_, _ = w.Write([]byte(`{}`))
	})
	r := NewRouter(nil, gitee)
	if err := r.CommentMergeRequest(context.Background(),
		RepoRef{HostKind: "gitee", BaseURL: srv.URL, ProjectID: "a/b"}, 3, "x"); err != nil {
		t.Fatalf("router gitee: %v", err)
	}
	if !hit {
		t.Fatal("未派发到 gitee")
	}
	if err := r.CommentMergeRequest(context.Background(),
		RepoRef{HostKind: "gitlab", BaseURL: srv.URL, ProjectID: "a/b"}, 3, "x"); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("gitlab 未装配应显式拒绝: %v", err)
	}
	if err := r.CommentMergeRequest(context.Background(),
		RepoRef{HostKind: "github", BaseURL: srv.URL, ProjectID: "a/b"}, 3, "x"); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("未知 kind 应拒绝: %v", err)
	}
}
