// gitee_webhook.go 覆盖 Gitee 适配的两端：出站能力（仓库校验 / 自动配 hook / 读 diff）
// 与入站验签原语（MISON-30）。
//
// 入站验签按 Gitee 公开文档的两种模式（help.gitee.com/webhook，签名方式优先）：
//   - 签名模式（encryption_type=1，本项目自动配 hook 采用）：
//     头 X-Gitee-Timestamp 为毫秒时间戳，头 X-Gitee-Token 为
//     base64(HMAC-SHA256(timestamp + "\n" + secret))，密钥即 hook 的签名密钥；
//     文档另给出 urlEncode 变体，比较前先百分号解码，两种编码都接受。
//   - 密码模式（旧）：无 X-Gitee-Timestamp，X-Gitee-Token 直接等值比对密钥。
//     注意其签名串不覆盖请求体，因此密码/签名可被 1 小时内的持有者换体重放——
//     本服务以更严的 ±300s 时间窗（入站三要件统一值）+ 事件 allowlist 收口风险，
//     不把 Gitee 的 1 小时容忍当作安全边界。
//
// 事件名归一：Gitee 原生 X-Gitee-Event / payload.hook_name（"Merge Request Hook" /
// "merge_request_hooks"）映射进现有三要件管道的 canonical 词表（push/merge_request/...），
// allowlist 与外部身份映射完全复用 processInbound，不另起一套。
package vcs

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// GiteeSignAlgo 是 repo_webhook.sign_algo 中标识 Gitee 原生验签的取值。
const GiteeSignAlgo = "gitee-sign"

// GiteeSignature 计算 Gitee WebHook 签名：base64(HMAC-SHA256(key=secret, ts+"\n"+secret))。
// ts 为毫秒时间戳字符串（原样参与签名串，不做数值化，避免与发送端格式漂移）。
func GiteeSignature(secret, timestamp string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(timestamp + "\n" + secret))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// GiteeTokenParts 从入站头解析 (signature, timestamp)：
//   - 存在 X-Gitee-Timestamp 头 → 签名模式，token 头即签名（兼容 urlEncode 形态）；
//   - 否则 token 形如 "signature=<sig>&timestamp=<ts>" → 按其拆分；
//   - 都不满足 → 密码模式（token 原样、timestamp 空）。
func GiteeTokenParts(tokenHeader, timestampHeader string) (signature, timestamp string) {
	if ts := strings.TrimSpace(timestampHeader); ts != "" {
		return strings.TrimSpace(tokenHeader), ts
	}
	v, err := url.ParseQuery(strings.TrimSpace(tokenHeader))
	if err == nil {
		if sig := v.Get("signature"); sig != "" {
			return sig, v.Get("timestamp")
		}
	}
	return strings.TrimSpace(tokenHeader), ""
}

// DecodeGiteeSignature 归一签名字符串：仅当出现百分号转义时做 urlDecode
// （官方文档给出 urlEncode 变体）；裸 base64 可能含 '+'/'/'，无 '%' 时绝不能
// 先过 QueryUnescape——那会把 '+' 曲解成空格，合法签名反而验不过。
func DecodeGiteeSignature(sig string) string {
	v := strings.TrimSpace(sig)
	if !strings.Contains(v, "%") {
		return v
	}
	if dec, err := url.QueryUnescape(v); err == nil {
		return dec
	}
	return v
}

// VerifyGiteeSignature 常数时间比较期望签名与实际签名（含 urlEncode 变体）。
// timestamp 为空时退化为密码模式：token 与 secret 等值比较。
func VerifyGiteeSignature(secret, signature, timestamp string) bool {
	if timestamp == "" {
		return hmac.Equal([]byte(strings.TrimSpace(signature)), []byte(secret))
	}
	want := GiteeSignature(secret, timestamp)
	got := DecodeGiteeSignature(signature)
	return hmac.Equal([]byte(got), []byte(want))
}

// giteeEventNames 把 Gitee 原生事件名归一到三要件管道的 canonical 词表。
// key 同时覆盖 X-Gitee-Event 取值与 payload.hook_name 取值。
var giteeEventNames = map[string]string{
	"push hook":           "push",
	"push_hooks":          "push",
	"tag push hook":       "tag_push",
	"tag_push_hooks":      "tag_push",
	"merge request hook":  "merge_request",
	"merge_request_hooks": "merge_request",
	"pull request hook":   "merge_request",
	"issue hook":          "issue",
	"issue_hooks":         "issue",
	"note hook":           "note",
	"note_hooks":          "note",
	"pipeline hook":       "pipeline",
	"pipeline_hooks":      "pipeline",
	"test hook":           "test",
	"test_hooks":          "test",
}

// NormalizeGiteeEvent 归一 Gitee 事件名；未知值折叠为小写去空格原文
// （交给 allowlist 判定与丢弃留痕，不在适配层硬编码拒绝）。
func NormalizeGiteeEvent(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	if v, ok := giteeEventNames[k]; ok {
		return v
	}
	return k
}

// GiteeWebhookPayload 是入站 payload 的 Gitee 最小投影（canonical 事件名 + 外部身份）。
type GiteeWebhookPayload struct {
	Event    string
	SenderID string
}

// ParseGiteeWebhookPayload 从请求体提取事件与触发人。事件名优先取请求头
// （X-Gitee-Event），头缺失时回退 payload.hook_name；身份取 sender.login，
// 兼容缺失时回退 user.login（Gitee 各钩子的示范 payload 均带这两者之一）。
func ParseGiteeWebhookPayload(header http.Header, body []byte) (GiteeWebhookPayload, error) {
	var doc struct {
		HookName string `json:"hook_name"`
		Sender   *struct {
			Login string `json:"login"`
		} `json:"sender"`
		User *struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return GiteeWebhookPayload{}, fmt.Errorf("vcs: decode gitee webhook payload: %w", err)
	}
	raw := header.Get("X-Gitee-Event")
	if strings.TrimSpace(raw) == "" {
		raw = doc.HookName
	}
	sender := ""
	if doc.Sender != nil {
		sender = strings.TrimSpace(doc.Sender.Login)
	}
	if sender == "" && doc.User != nil {
		sender = strings.TrimSpace(doc.User.Login)
	}
	return GiteeWebhookPayload{Event: NormalizeGiteeEvent(raw), SenderID: sender}, nil
}

// Ping 实现 vcs.Pinger：GET /api/v5/repos/{owner}/{repo}，2xx 即 token 可用。
func (g *Gitee) Ping(ctx context.Context, repo RepoRef) error {
	if err := g.checkArgs(repo); err != nil {
		return err
	}
	endpoint, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID, "")
	if err != nil {
		return err
	}
	resp, err := g.do(ctx, http.MethodGet, endpoint, repo.Token, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("vcs: 仓库不存在或不可见 (404): %s", truncate(raw, 200))
	default:
		return giteeStatusErr(resp, raw, ErrMergeRequestNotFound)
	}
}

// EnsureWebhook 实现 vcs.WebhookProvisioner：同 URL hook 已存在则 PATCH 轮换签名密钥，
// 否则按签名模式（encryption_type=1）创建。只订阅入站最小集（push / merge_request）。
func (g *Gitee) EnsureWebhook(ctx context.Context, repo RepoRef, hookURL, secret string) error {
	if err := g.checkArgs(repo); err != nil {
		return err
	}
	base, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID, "/hooks")
	if err != nil {
		return err
	}
	var hooks []struct {
		ID  int64  `json:"id"`
		URL string `json:"url"`
	}
	if err := g.getJSON(ctx, repo, base, &hooks); err != nil {
		return err
	}
	want := strings.TrimRight(hookURL, "/")
	form := url.Values{
		"url":                   {hookURL},
		"title":                 {"superade"},
		"encryption_type":       {"1"}, // 1=签名密钥（不把密钥明文随每次投递发出）
		"password":              {secret},
		"push_events":           {"true"},
		"tag_push_events":       {"false"},
		"issues_events":         {"false"},
		"note_events":           {"false"},
		"merge_requests_events": {"true"},
	}
	for _, hk := range hooks {
		if strings.TrimRight(hk.URL, "/") == want {
			resp, err := g.do(ctx, http.MethodPatch, fmt.Sprintf("%s/%d", base, hk.ID), repo.Token, form)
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
	resp, err := g.do(ctx, http.MethodPost, base, repo.Token, form)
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

func (g *Gitee) getJSON(ctx context.Context, repo RepoRef, endpoint string, out any) error {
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

// giteeFilesPerPage / giteeFilesMaxPages：Gitee files 接口分页读取上限。
// 触顶仍未读完时如实报 Complete=false（fail closed），不假装清单完整。
const (
	giteeFilesPerPage  = 100
	giteeFilesMaxPages = 20
)

type giteeFilesPage struct {
	TotalCount int64 `json:"total_count"`
	Files      []struct {
		Filename         string `json:"filename"`
		PreviousFilename string `json:"previous_filename"`
		Patch            string `json:"patch"`
		Status           string `json:"status"`
	} `json:"files"`
}

// MergeRequestDiff 实现 GET /api/v5/repos/{owner}/{repo}/pulls/{number}/files。
// Gitee 的文件项是 GitHub 风格：filename + patch + status(added|removed|modified|renamed)，
// rename 时 previous_filename 承载旧路径。
func (g *Gitee) MergeRequestDiff(ctx context.Context, repo RepoRef, iid int64) ([]DiffFile, error) {
	if err := g.checkArgs(repo); err != nil {
		return nil, err
	}
	if iid <= 0 {
		return nil, errors.New("vcs: diff 需要 base_url/project_id/iid")
	}
	base, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID, fmt.Sprintf("/pulls/%d/files", iid))
	if err != nil {
		return nil, err
	}
	var files []DiffFile
	for page := 1; page <= giteeFilesMaxPages; page++ {
		endpoint := fmt.Sprintf("%s?per_page=%d&page=%d", base, giteeFilesPerPage, page)
		var out giteeFilesPage
		if err := g.getJSON(ctx, repo, endpoint, &out); err != nil {
			return nil, err
		}
		for _, fl := range out.Files {
			files = append(files, DiffFile{
				Path:        fl.Filename,
				OldPath:     fl.PreviousFilename,
				Diff:        fl.Patch,
				NewFile:     strings.EqualFold(fl.Status, "added"),
				DeletedFile: strings.EqualFold(fl.Status, "removed"),
				RenamedFile: strings.EqualFold(fl.Status, "renamed"),
			})
		}
		if len(out.Files) < giteeFilesPerPage || int64(len(files)) >= out.TotalCount {
			return files, nil
		}
	}
	return nil, fmt.Errorf("vcs: gitee pull %d 文件数超过 %d 上限，diff 清单不完整", iid, giteeFilesPerPage*giteeFilesMaxPages)
}

// MergeRequestChangeFiles 分页拉全文件清单，rename 的旧路径一并返回；
// 读完以 total_count 与页形共同裁定：total_count 越过后还必须落到短页（或空页确认）
// 才判完整——total_count 谎报偏小（比单页实际条数还小）时不首页即判读完（MISON-50 P3-1）。
// 触分页上限仍未判完整时报 Complete=false，交由调用方 fail closed
// （total_count 缺失时才退化用短页启发式）。
func (g *Gitee) MergeRequestChangeFiles(ctx context.Context, repo RepoRef, iid int64) (ChangeFiles, error) {
	if err := g.checkArgs(repo); err != nil {
		return ChangeFiles{}, err
	}
	if iid <= 0 {
		return ChangeFiles{}, errors.New("vcs: change files 需要 base_url/project_id/iid")
	}
	base, err := giteeRepoEndpoint(repo.BaseURL, repo.ProjectID, fmt.Sprintf("/pulls/%d/files", iid))
	if err != nil {
		return ChangeFiles{}, err
	}
	seen := map[string]bool{}
	var paths []string
	read := 0
	complete := false
	for page := 1; page <= giteeFilesMaxPages; page++ {
		endpoint := fmt.Sprintf("%s?per_page=%d&page=%d", base, giteeFilesPerPage, page)
		var out giteeFilesPage
		if err := g.getJSON(ctx, repo, endpoint, &out); err != nil {
			return ChangeFiles{}, err
		}
		for _, fl := range out.Files {
			for _, p := range []string{fl.Filename, fl.PreviousFilename} {
				if p != "" && !seen[p] {
					seen[p] = true
					paths = append(paths, p)
				}
			}
		}
		read += len(out.Files)
		// Verifier 二轮 P2-A：`total_count` 存在时它是权威口径，短页不等于读完——
		// total_count=350 而第一页只回 20 条时，原先的 OR 判定会宣布「完整」，
		// 一份只含 web/ 的半截清单就能把动 authz 的大 PR 判成 standard。
		// 只有 total_count 缺失/为 0（老版本或异常响应）才退化用「短页即读完」启发式。
		if out.TotalCount > 0 {
			if len(out.Files) == 0 {
				// 空页：total_count 已越过时它只是边界满页之后的确认页，判完整；
				// 未越过则是托管侧提前终止，按不完整返回，交调用方 fail closed。
				complete = int64(read) >= out.TotalCount
				break
			}
			// MISON-50 P3-1：`total_count` 比托管侧单页实际条数还小是自相矛盾的响应，
			// 越过边界那一页若仍是满页，「read >= total_count」不足以证明读完——必须一直
			// 读到短页（或空页确认）才判完整。一路满页触顶则照旧 Complete=false。
			if int64(read) >= out.TotalCount && len(out.Files) < giteeFilesPerPage {
				complete = true
				break
			}
			continue
		}
		if len(out.Files) < giteeFilesPerPage {
			complete = true
			break
		}
	}
	return ChangeFiles{Paths: paths, Complete: complete}, nil
}

var (
	_ Pinger              = (*Gitee)(nil)
	_ WebhookProvisioner  = (*Gitee)(nil)
	_ DiffProvider        = (*Gitee)(nil)
	_ ChangeFilesProvider = (*Gitee)(nil)
)
