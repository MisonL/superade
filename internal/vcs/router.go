// router.go 是 P1b 多托管分派器（MISON-30）：service 层继续只依赖一个 vcs.Client，
// 由 Router 按 RepoRef.HostKind 把每次调用分派给对应适配器。
// 能力接口（Pinger/WebhookProvisioner/DiffProvider/PullRequestOpener/MergeRequestCommenter）
// 同样分派：
// VerifyRepo/PRDiff 的类型断言因此对全部 host 生效，未支持 kind 显式报错不静默降级。
package vcs

import (
	"context"
	"fmt"
)

// Router 按 host_kind 分派到已装配的适配器；nil 成员视为未装配。
type Router struct {
	gitlab *GitLab
	gitee  *Gitee
}

// NewRouter 组装分派器。gitlab/gitee 允许传 nil（未部署该托管时对应 kind 显式拒绝）。
func NewRouter(gitlab *GitLab, gitee *Gitee) *Router {
	return &Router{gitlab: gitlab, gitee: gitee}
}

// ErrNoAdapterForKind 返回该 host_kind 的适配器（不存在即 ErrUnsupportedHost）。
func (r *Router) clientFor(hostKind string) (Client, error) {
	switch hostKind {
	case "gitlab":
		if r.gitlab == nil {
			return nil, fmt.Errorf("%w: gitlab 未装配", ErrUnsupportedHost)
		}
		return r.gitlab, nil
	case "gitee":
		if r.gitee == nil {
			return nil, fmt.Errorf("%w: gitee 未装配", ErrUnsupportedHost)
		}
		return r.gitee, nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedHost, hostKind)
	}
}

// PipelineForSHA 实现 Client。
func (r *Router) PipelineForSHA(ctx context.Context, repo RepoRef, sha string) (Pipeline, error) {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return Pipeline{}, err
	}
	return c.PipelineForSHA(ctx, repo, sha)
}

// MergeRequestForIID 实现 Client。
func (r *Router) MergeRequestForIID(ctx context.Context, repo RepoRef, iid int64) (MergeRequest, error) {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return MergeRequest{}, err
	}
	return c.MergeRequestForIID(ctx, repo, iid)
}

// MergeMergeRequest 实现 Client。
func (r *Router) MergeMergeRequest(ctx context.Context, repo RepoRef, iid int64, sha string) error {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return err
	}
	return c.MergeMergeRequest(ctx, repo, iid, sha)
}

// Ping 实现 Pinger。
func (r *Router) Ping(ctx context.Context, repo RepoRef) error {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return err
	}
	p, ok := c.(Pinger)
	if !ok {
		return fmt.Errorf("vcs: %s 不支持仓库凭据校验", repo.HostKind)
	}
	return p.Ping(ctx, repo)
}

// EnsureWebhook 实现 WebhookProvisioner。
func (r *Router) EnsureWebhook(ctx context.Context, repo RepoRef, hookURL, secret string) error {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return err
	}
	p, ok := c.(WebhookProvisioner)
	if !ok {
		return fmt.Errorf("vcs: %s 不支持自动配置 webhook", repo.HostKind)
	}
	return p.EnsureWebhook(ctx, repo, hookURL, secret)
}

// MergeRequestDiff 实现 DiffProvider。
func (r *Router) MergeRequestDiff(ctx context.Context, repo RepoRef, iid int64) ([]DiffFile, error) {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return nil, err
	}
	p, ok := c.(DiffProvider)
	if !ok {
		return nil, fmt.Errorf("vcs: %s 不支持 diff 读取", repo.HostKind)
	}
	return p.MergeRequestDiff(ctx, repo, iid)
}

// OpenPullRequest 实现 PullRequestOpener。
func (r *Router) OpenPullRequest(ctx context.Context, repo RepoRef, in OpenRequest) (MergeRequest, error) {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return MergeRequest{}, err
	}
	p, ok := c.(PullRequestOpener)
	if !ok {
		return MergeRequest{}, fmt.Errorf("vcs: %s 不支持服务端开 PR", repo.HostKind)
	}
	return p.OpenPullRequest(ctx, repo, in)
}

// CommentMergeRequest 实现 MergeRequestCommenter（MISON-39 验收门降级 PR 留痕）。
func (r *Router) CommentMergeRequest(ctx context.Context, repo RepoRef, iid int64, body string) error {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return err
	}
	p, ok := c.(MergeRequestCommenter)
	if !ok {
		return fmt.Errorf("vcs: %s 不支持 PR 评论", repo.HostKind)
	}
	return p.CommentMergeRequest(ctx, repo, iid, body)
}

// MergeRequestChangeFiles 实现 ChangeFilesProvider（MISON-39 验收门分级清单）。
func (r *Router) MergeRequestChangeFiles(ctx context.Context, repo RepoRef, iid int64) (ChangeFiles, error) {
	c, err := r.clientFor(repo.HostKind)
	if err != nil {
		return ChangeFiles{}, err
	}
	p, ok := c.(ChangeFilesProvider)
	if !ok {
		return ChangeFiles{}, fmt.Errorf("vcs: %s 不支持变更文件清单读取", repo.HostKind)
	}
	return p.MergeRequestChangeFiles(ctx, repo, iid)
}

var (
	_ Client                = (*Router)(nil)
	_ Pinger                = (*Router)(nil)
	_ WebhookProvisioner    = (*Router)(nil)
	_ DiffProvider          = (*Router)(nil)
	_ PullRequestOpener     = (*Router)(nil)
	_ MergeRequestCommenter = (*Router)(nil)
	_ ChangeFilesProvider   = (*Router)(nil)
)
