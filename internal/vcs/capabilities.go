package vcs

import "context"

// 可选能力接口：VerifyRepo 用类型断言取用，主 Client 接口不因 MISON-12 扩展而破坏
// 既有 fake（P1a 只有 GitLab 实现这两个能力）。

// Pinger 校验仓库凭据是否可用（token 有效性探测）。
type Pinger interface {
	Ping(ctx context.Context, repo RepoRef) error
}

// WebhookProvisioner 在代码托管侧幂等创建/更新入站回调 hook。
type WebhookProvisioner interface {
	// EnsureWebhook 以 hookURL + secret 建 hook；已存在同 URL hook 时更新密钥。
	EnsureWebhook(ctx context.Context, repo RepoRef, hookURL, secret string) error
}

// DiffFile 是 MR 单文件 diff 的最小投影（Web 端渲染用）。
// OldPath 承载重命名前的路径（ADR-019 返修 P1：只取新路径会把受保护文件改名挪出
// 关键目录来绕开分级判定）。
type DiffFile struct {
	Path        string `json:"path"`
	OldPath     string `json:"old_path,omitempty"`
	Diff        string `json:"diff"`
	NewFile     bool   `json:"new_file"`
	DeletedFile bool   `json:"deleted_file"`
	RenamedFile bool   `json:"renamed_file"`
}

// ChangeFiles 是分级判定用的变更路径清单：新+旧路径合并去重（Paths），
// Complete=false 表示清单不完整（分页未取尽或托管侧 diff 溢出）——调用方必须
// 按 unknown fail closed，不得拿半截清单判成 standard。
type ChangeFiles struct {
	Paths    []string
	Complete bool
}

// ChangeFilesProvider 读取 MR 的完整变更路径清单（MISON-39 验收门分级输入）。
// 与 DiffProvider 分开：diff 正文供 Web 渲染可以溢出，分级清单只关心路径全集。
type ChangeFilesProvider interface {
	MergeRequestChangeFiles(ctx context.Context, repo RepoRef, iid int64) (ChangeFiles, error)
}

// DiffProvider 读取 MR 的文件级 diff（P1a 仅 GitLab 实现）。
type DiffProvider interface {
	MergeRequestDiff(ctx context.Context, repo RepoRef, iid int64) ([]DiffFile, error)
}

// PullRequestOpener 在托管侧以既有分支开一个 PR/MR（MISON-30 起 Gitee 实现；
// GitLab 路径仍走 agent 推送 + POST /runs/{id}/pr 登记，不要求该能力，接口向后兼容）。
type PullRequestOpener interface {
	OpenPullRequest(ctx context.Context, repo RepoRef, in OpenRequest) (MergeRequest, error)
}

// MergeRequestCommenter 在托管侧 PR/MR 下写一条留痕评论（MISON-39 / ADR-019：
// 验收门降级合并必须在 PR 侧写明「未经独立评审 + 已跑证据」，不能只留在本库）。
type MergeRequestCommenter interface {
	CommentMergeRequest(ctx context.Context, repo RepoRef, iid int64, body string) error
}
