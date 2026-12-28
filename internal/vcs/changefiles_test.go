package vcs

// MISON-39 返修（Verifier P1-1）：分级清单的适配器契约——
//   - rename 必须同时交出旧路径与新路径（只读 new_path 会让 authz 文件改名绕开分级）；
//   - GitLab overflow / Gitee 分页触顶必须如实报 Complete=false（截断清单不能当完整证据）。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestGitLabMergeRequestChangeFiles(t *testing.T) {
	client, srv := newFakeGitLab(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != "/api/v4/projects/g%2Fp/merge_requests/7/changes" {
			t.Fatalf("method/path = %s %s", r.Method, r.URL.EscapedPath())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"changes": []map[string]any{
				{"new_path": "internal/handler/cleaned.go", "old_path": "internal/authz/gate.go", "renamed_file": true},
				{"new_path": "docs/x.md", "old_path": "docs/x.md"},
			},
			"overflow": false,
		})
	})
	cf, err := client.MergeRequestChangeFiles(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "g/p", Token: "tok"}, 7)
	if err != nil {
		t.Fatalf("change files: %v", err)
	}
	if !cf.Complete {
		t.Fatal("overflow=false 应报完整")
	}
	want := map[string]bool{"internal/handler/cleaned.go": false, "internal/authz/gate.go": false, "docs/x.md": false}
	for _, p := range cf.Paths {
		if _, ok := want[p]; !ok {
			t.Fatalf("意外路径 %s", p)
		}
		want[p] = true
	}
	for p, seen := range want {
		if !seen {
			t.Fatalf("清单缺 %s（rename 旧路径必须参与分级）", p)
		}
	}
	if len(cf.Paths) != 3 {
		t.Fatalf("重复路径应去重: %v", cf.Paths)
	}

	// overflow=true：清单截断，必须报 Complete=false（调用方 fail closed 落 unknown）。
	ovf, osrv := newFakeGitLab(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"changes":  []map[string]any{{"new_path": "web/app/page.tsx", "old_path": "web/app/page.tsx"}},
			"overflow": true,
		})
	})
	cf2, err := ovf.MergeRequestChangeFiles(context.Background(), RepoRef{BaseURL: osrv.URL, ProjectID: "g/p"}, 7)
	if err != nil {
		t.Fatalf("overflow request: %v", err)
	}
	if cf2.Complete {
		t.Fatal("overflow=true 必须报清单不完整")
	}

	if _, err := client.MergeRequestChangeFiles(context.Background(), RepoRef{BaseURL: srv.URL, ProjectID: "g/p"}, 0); err == nil {
		t.Fatal("iid<=0 必须报错")
	}
}

func TestGiteeMergeRequestChangeFiles(t *testing.T) {
	// 120 个文件、per_page=100：第 2 页取完才算完整；rename 带 previous_filename。
	total := int64(120)
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v5/repos/acme/app/pulls/7/files" {
			t.Fatalf("path = %s", r.URL.Path)
		}
		page := r.URL.Query().Get("page")
		per := r.URL.Query().Get("per_page")
		if per != "100" {
			t.Fatalf("per_page = %s", per)
		}
		mk := func(from, n int) []map[string]any {
			out := make([]map[string]any, 0, n)
			for i := from; i < from+n; i++ {
				f := map[string]any{"filename": fmt.Sprintf("src/f%03d.go", i), "status": "modified"}
				if i == 3 { // rename 项：旧路径 authz 面
					f["status"] = "renamed"
					f["previous_filename"] = "internal/authz/gate.go"
				}
				out = append(out, f)
			}
			return out
		}
		var files []map[string]any
		switch page {
		case "2":
			files = mk(100, 20)
		default:
			files = mk(0, 100)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": total, "files": files})
	})
	cf, err := client.MergeRequestChangeFiles(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "acme/app", Token: "tk"}, 7)
	if err != nil {
		t.Fatalf("gitee change files: %v", err)
	}
	if !cf.Complete {
		t.Fatalf("120/total_count=120 应读完: %d", len(cf.Paths))
	}
	if len(cf.Paths) != 121 { // 120 新路径 + 1 rename 旧路径
		t.Fatalf("paths = %d", len(cf.Paths))
	}
	seen := false
	for _, p := range cf.Paths {
		if p == "internal/authz/gate.go" {
			seen = true
		}
	}
	if !seen {
		t.Fatal("gitee rename 旧路径未参与清单")
	}

	// 分页触顶仍未读完（total_count 大于可读上限）：Complete=false，不假装完整。
	huge, hsrv := newFakeGitee(t, func(w http.ResponseWriter, _ *http.Request) {
		files := make([]map[string]any, 0, 100)
		for i := 0; i < 100; i++ {
			files = append(files, map[string]any{"filename": fmt.Sprintf("src/g%03d.go", i), "status": "modified"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": int64(99999), "files": files})
	})
	cf2, err := huge.MergeRequestChangeFiles(context.Background(), RepoRef{BaseURL: hsrv.URL, ProjectID: "a/b"}, 7)
	if err != nil {
		t.Fatalf("huge: %v", err)
	}
	if cf2.Complete {
		t.Fatal("分页触顶必须报清单不完整")
	}

	// 二轮 P2-A：短页但 total_count 更大 —— 原判定是 OR，`len(files) < per_page` 单独
	// 就能宣布读完。total_count=350 而每页只回 1 条时，一份只含 web/ 的半截清单会被
	// 当成完整清单，动 authz 的大 PR 就此判成 standard。total_count 必须说了算。
	short, ssrv := newFakeGitee(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": int64(350), "files": []map[string]any{
			{"filename": "web/app/dashboard/page.tsx", "status": "modified"},
		}})
	})
	cf3, err := short.MergeRequestChangeFiles(context.Background(), RepoRef{BaseURL: ssrv.URL, ProjectID: "a/b"}, 7)
	if err != nil {
		t.Fatalf("short pages: %v", err)
	}
	if cf3.Complete {
		t.Fatalf("total_count=350 只读到 %d 条却报完整清单", len(cf3.Paths))
	}

	// total_count 缺失（老版本/异常响应）才退化用「短页即读完」启发式，行为不变。
	nolimit, nsrv := newFakeGitee(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{
			{"filename": "internal/authz/gate.go", "status": "modified"},
		}})
	})
	cf4, err := nolimit.MergeRequestChangeFiles(context.Background(), RepoRef{BaseURL: nsrv.URL, ProjectID: "a/b"}, 7)
	if err != nil {
		t.Fatalf("no total_count: %v", err)
	}
	if !cf4.Complete || len(cf4.Paths) != 1 {
		t.Fatalf("total_count 缺失时短页应视为读完: %+v", cf4)
	}

	// MergeRequestDiff 也要交出 rename 旧路径（供其它消费者）。
	var oldSeen bool
	diff, dsrv := newFakeGitee(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": int64(1), "files": []map[string]any{
			{"filename": "new.go", "previous_filename": "internal/tenancy/scope.go", "status": "renamed"},
		}})
	})
	files, err := diff.MergeRequestDiff(context.Background(), RepoRef{BaseURL: dsrv.URL, ProjectID: "a/b"}, 7)
	if err != nil || len(files) != 1 {
		t.Fatalf("diff: %v %+v", err, files)
	}
	oldSeen = files[0].OldPath == "internal/tenancy/scope.go" && files[0].RenamedFile
	if !oldSeen {
		t.Fatalf("diff 未带旧路径: %+v", files[0])
	}
}

func TestGiteeTotalUnderreportKeepsPaging(t *testing.T) {
	// MISON-50 P3-1：total_count 谎报偏小（比托管侧单页实际条数还小）的自相矛盾响应。
	// 越过 total_count 的那一页若仍是满页，不能据此判读完——必须继续分页直到短页
	// （或空页确认）。原判定 `read >= total_count` 在首页即宣布 Complete=true，
	// 第 2 页的 internal/authz/gate.go 永远进不了分级清单（评审用假服务复现过）。
	client, srv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		mk := func(from, n int) []map[string]any {
			out := make([]map[string]any, 0, n)
			for i := from; i < from+n; i++ {
				out = append(out, map[string]any{"filename": fmt.Sprintf("src/f%03d.go", i), "status": "modified"})
			}
			return out
		}
		var files []map[string]any
		switch r.URL.Query().Get("page") {
		case "2":
			files = append(mk(100, 99), map[string]any{"filename": "internal/authz/gate.go", "status": "modified"})
		case "3":
			files = mk(200, 50)
		default:
			files = mk(0, 100)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": int64(5), "files": files})
	})
	cf, err := client.MergeRequestChangeFiles(context.Background(),
		RepoRef{BaseURL: srv.URL, ProjectID: "a/b", Token: "tk"}, 7)
	if err != nil {
		t.Fatalf("underreported total: %v", err)
	}
	if !cf.Complete {
		t.Fatalf("越过 total_count 后读到短页应收口为完整: %+v", cf)
	}
	if len(cf.Paths) != 250 {
		t.Fatalf("paths = %d, want 250（三页全算）", len(cf.Paths))
	}
	var seen bool
	for _, p := range cf.Paths {
		if p == "internal/authz/gate.go" {
			seen = true
		}
	}
	if !seen {
		t.Fatal("第 2 页的关键文件漏出分级清单（末页加固未生效）")
	}

	// total_count 恰为满页数倍：越界满页之后要再读一页确认，空页才判完整。
	// 与谎报形状不可分辨，多这一个请求是加固的代价。
	probes := 0
	honest, hsrv := newFakeGitee(t, func(w http.ResponseWriter, r *http.Request) {
		probes++
		if r.URL.Query().Get("page") != "1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": int64(100), "files": []map[string]any{}})
			return
		}
		files := make([]map[string]any, 0, 100)
		for i := 0; i < 100; i++ {
			files = append(files, map[string]any{"filename": fmt.Sprintf("src/h%03d.go", i), "status": "modified"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": int64(100), "files": files})
	})
	cf2, err := honest.MergeRequestChangeFiles(context.Background(), RepoRef{BaseURL: hsrv.URL, ProjectID: "a/b"}, 7)
	if err != nil {
		t.Fatalf("exact-multiple total: %v", err)
	}
	if !cf2.Complete || len(cf2.Paths) != 100 || probes != 2 {
		t.Fatalf("越界满页后应由空确认页判完整（probes=%d paths=%d complete=%v）", probes, len(cf2.Paths), cf2.Complete)
	}

	// 谎报偏小且一路满页触分页上限：仍报不完整，不谎报完整（fail closed 不变）。
	alwaysFull, asrv := newFakeGitee(t, func(w http.ResponseWriter, _ *http.Request) {
		files := make([]map[string]any, 0, 100)
		for i := 0; i < 100; i++ {
			files = append(files, map[string]any{"filename": fmt.Sprintf("src/k%03d.go", i), "status": "modified"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": int64(5), "files": files})
	})
	cf3, err := alwaysFull.MergeRequestChangeFiles(context.Background(), RepoRef{BaseURL: asrv.URL, ProjectID: "a/b"}, 7)
	if err != nil {
		t.Fatalf("underreported + full pages: %v", err)
	}
	if cf3.Complete {
		t.Fatal("越过谎报的 total_count 不等于读完：满页触顶必须报不完整")
	}
}

func TestRouterChangeFilesDispatch(t *testing.T) {
	var hit bool
	gitee, srv := newFakeGitee(t, func(w http.ResponseWriter, _ *http.Request) {
		hit = true
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": int64(1), "files": []map[string]any{
			{"filename": "internal/authz/gate.go", "status": "modified"},
		}})
	})
	r := NewRouter(nil, gitee)
	cf, err := r.MergeRequestChangeFiles(context.Background(),
		RepoRef{HostKind: "gitee", BaseURL: srv.URL, ProjectID: "a/b"}, 3)
	if err != nil || !hit || len(cf.Paths) != 1 {
		t.Fatalf("router gitee: %v hit=%v cf=%+v", err, hit, cf)
	}
	if _, err := r.MergeRequestChangeFiles(context.Background(),
		RepoRef{HostKind: "github", BaseURL: srv.URL, ProjectID: "a/b"}, 3); err == nil {
		t.Fatal("未知 host kind 必须显式拒绝")
	}
}
