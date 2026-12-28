package vcs

// MISON-43 状态回流新增投影字段的适配层用例：GitLab 的 merge_status /
// merged_at / merge_user、Gitee 的 mergeable。口径：托管没给的字段是"未知"，
// 不得折算成"没冲突"或"已合并"。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGitLabMergeRequestStatusFields(t *testing.T) {
	client, srv := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"iid": 7, "sha": "deadbeef", "state": "merged",
			"merge_status": "  can_be_merged  ",
			"merged_at":    "2026-12-20T03:04:05Z",
			"user":         map[string]any{"username": " author1 "},
			"merge_user":   map[string]any{"username": "reviewer1"},
		})
	})
	mr, err := client.MergeRequestForIID(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "42"}, 7)
	if err != nil {
		t.Fatalf("MergeRequestForIID: %v", err)
	}
	if mr.MergeStatus != "can_be_merged" {
		t.Fatalf("merge_status 未裁剪投影: %q", mr.MergeStatus)
	}
	if mr.Author != "author1" || mr.MergedBy != "reviewer1" {
		t.Fatalf("author/merged_by = %q/%q", mr.Author, mr.MergedBy)
	}
	want := time.Date(2026, 12, 20, 3, 4, 5, 0, time.UTC)
	if !mr.MergedAt.Equal(want) {
		t.Fatalf("merged_at = %v, want %v", mr.MergedAt, want)
	}

	// merge_user 缺失（老版本 GitLab / 平台账号合并）→ 空串，不猜测。
	t.Run("无 merge_user", func(t *testing.T) {
		c2, s2 := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"iid":1,"state":"merged"}`)
		})
		mr2, err := c2.MergeRequestForIID(context.Background(), RepoRef{BaseURL: s2.URL, ProjectID: "1"}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if mr2.MergedBy != "" || mr2.MergeStatus != "" || !mr2.MergedAt.IsZero() {
			t.Fatalf("缺字段应留空: %+v", mr2)
		}
	})

	// GitLab 实际词表是 5 值（评审 P1）：两个重算瞬时态归 unchecked，词表外归空串。
	t.Run("五值词表归一", func(t *testing.T) {
		cases := map[string]string{
			"can_be_merged":            "can_be_merged",
			"cannot_be_merged":         "cannot_be_merged",
			"unchecked":                "unchecked",
			"checking":                 "unchecked",
			"cannot_be_merged_recheck": "unchecked",
			"some_future_value":        "",
			"  CHECKING  ":             "unchecked",
			"":                         "",
		}
		for raw, want := range cases {
			if got := normalizeMergeStatus(raw); got != want {
				t.Fatalf("normalizeMergeStatus(%q) = %q, want %q", raw, got, want)
			}
		}
		c4, s4 := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"iid":5,"state":"opened","merge_status":"cannot_be_merged_recheck"}`)
		})
		mr4, err := c4.MergeRequestForIID(context.Background(), RepoRef{BaseURL: s4.URL, ProjectID: "5"}, 5)
		if err != nil {
			t.Fatal(err)
		}
		if mr4.MergeStatus != "unchecked" {
			t.Fatalf("破窗值应折成 unchecked: %q", mr4.MergeStatus)
		}
	})

	// merged_at 非 RFC3339 → 零值留痕，不影响 merged 判定。
	t.Run("坏 merged_at", func(t *testing.T) {
		c3, s3 := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"iid":2,"state":"merged","merged_at":"not-a-time"}`)
		})
		mr3, err := c3.MergeRequestForIID(context.Background(), RepoRef{BaseURL: s3.URL, ProjectID: "2"}, 2)
		if err != nil {
			t.Fatal(err)
		}
		if !mr3.MergedAt.IsZero() {
			t.Fatalf("坏时间应零值: %v", mr3.MergedAt)
		}
	})
}

func TestGiteeMergeableProjection(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"true", `"mergeable":true,`, "can_be_merged"},
		{"false", `"mergeable":false,`, "cannot_be_merged"},
		{"未提供", "", ""}, // 托管没给 = 未知，不能判成可合并
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"number":9,`+tc.body+
					`"state":"open","user":{"login":" dev1 "},"head":{"sha":"aa11bb22"},"base":{"ref":"main"}}`)
			})
			mr, err := c.MergeRequestForIID(context.Background(),
				RepoRef{BaseURL: srv.URL, ProjectID: "acme/app"}, 9)
			if err != nil {
				t.Fatalf("MergeRequestForIID: %v", err)
			}
			if mr.MergeStatus != tc.want {
				t.Fatalf("merge_status = %q, want %q", mr.MergeStatus, tc.want)
			}
			if mr.State != "opened" {
				t.Fatalf("open 应归一为 opened: %q", mr.State)
			}
			if strings.TrimSpace(mr.Author) != "dev1" {
				t.Fatalf("author = %q", mr.Author)
			}
		})
	}

	// closed + merged_at → merged，且时间投影非零。
	c2, srv2 := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"number":4,"state":"closed","merged_at":"2026-12-21T09:30:00+08:00","head":{"sha":"cc"}}`)
	})
	mr2, err := c2.MergeRequestForIID(context.Background(), RepoRef{BaseURL: srv2.URL, ProjectID: "a/b"}, 4)
	if err != nil {
		t.Fatal(err)
	}
	if mr2.State != "merged" || mr2.MergedAt.IsZero() {
		t.Fatalf("closed+merged_at 投影不符: %+v", mr2)
	}
}
