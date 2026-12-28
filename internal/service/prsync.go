package service

// MISON-43：PR 状态回流（CI 结论 / 是否合并 / 是否冲突 → run 与 issue）。
//
// 信任模型（SPEC-P1-03 §4 可信源规则的回流侧）：
//   - 回流的事实只有一个来源——服务端向托管平台的 VCS 读回。入站回调事件只是
//     "去看看"的提示（不可信输入只触发读回、不携带事实），agent/daemon 的自述
//     根本不在管道里：pr.created 帧没有状态字段（协议层挡住），读回结果由服务端
//     落 pr_ref.ci_state / merge_status / merged / review_state。
//   - 自报"已合并"被拒的另一半在合并门本身（mergePRTx 只认平台路径或人终审），
//     这里收到"托管侧已合并"时只登记 PR 事实 + 留痕，**不**把 run 推终态：
//     run 的 merged 终态要么人 approve（ReviewRun 对有 merged PR 的 run 走
//     mergePRTx 的幂等分支收口），要么实现 agent 过验收门——外部信号不越过状态机。
//   - head 漂移（PR 在托管侧又推了提交）复用登记核心同一条口径：UpdatePRRefHead
//     作废旧核验 + 分级重算 + pending 评审请求置 stale，绝不保留旧 head 的证明力。
//
// 触发面：入站 merge_request/pipeline 事件 → pr_sync_job 队列（同仓事件风暴合并）
// → RunPRSyncLoop 周期读回；REST POST /prs/{id}/sync 供实现方/人主动刷新。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

const (
	// 读回任务预算（与 gate_pr_delivery 同口径的有界重试）。
	prSyncMaxAttempts = 5
	prSyncHoldSecs    = 600
	prSyncStaleGrace  = 10 * time.Minute
	// 单仓库一轮读回的 PR 上限（防单仓 PR 风暴拖住整个泵）。
	prSyncRepoPRLimit = 25
)

// PRSyncResult 是一次读回的结论（REST 响应与队列结算共用）。
type PRSyncResult struct {
	PR      sqlc.PrRef
	Changed []string // 本轮落库的变化面：head|merged|closed|merge_status|ci_state
	Note    string   // 无变化/托管未装配等说明，可见不静默
}

// SyncPRStatus 是 POST /api/v1/prs/{id}/sync 的落点：读一条 PR、向托管平台核事实、
// 按差异落库并回流 issue。VCS 未装配显式报错（capability 缺失不是"状态没变"）。
func (s *Service) SyncPRStatus(ctx context.Context, sub authz.Subject, prID string) (PRSyncResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return PRSyncResult{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbUpdate, "pr", prID); err != nil {
		return PRSyncResult{}, err
	}
	// 可见性沿 GetPR 同一条链（pr→run→issue→project）收口，私有项目对非成员 404。
	if _, err := s.GetPR(ctx, sub, prID); err != nil {
		return PRSyncResult{}, err
	}
	return s.syncPR(ctx, wsID, sub, prID, "manual")
}

func (s *Service) syncPR(ctx context.Context, wsID string, sub authz.Subject, prID, trigger string) (PRSyncResult, error) {
	if s.vcs == nil {
		return PRSyncResult{}, newError(httpStatusInternal, "vcs_unassembled", "未装配 VCS 客户端，无法读回 PR 状态")
	}
	var out PRSyncResult
	err := s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		pr, err := q.GetPRRefForUpdate(ctx, sqlc.GetPRRefForUpdateParams{WorkspaceID: wsID, ID: prID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("pr", prID)
			}
			return newError(httpStatusInternal, "get_pr", err.Error())
		}
		res, serr := s.syncPRTx(ctx, tx, q, wsID, sub, pr, trigger)
		if serr != nil {
			return serr
		}
		out = res
		return nil
	})
	if err != nil {
		return PRSyncResult{}, err
	}
	return out, nil
}

// syncPRTx 是回流的唯一实现体。调用方持有 wsTx 事务并已锁住 pr 行。
// 读回失败（网络/凭据）返回错误由调用方退避重试；"托管找不到该 PR"不是错误，
// 落 note 可见（不猜状态）。
func (s *Service) syncPRTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string,
	sub authz.Subject, pr sqlc.PrRef, trigger string,
) (PRSyncResult, error) {
	if pr.Merged {
		return PRSyncResult{PR: pr, Note: "settled:merged"}, nil
	}
	repo, err := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: wsID, ID: pr.RepoID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PRSyncResult{}, errNotFound("repo", pr.RepoID)
		}
		return PRSyncResult{}, newError(httpStatusInternal, "get_repo", err.Error())
	}
	ref, err := s.vcsRefFor(ctx, q, repo)
	if err != nil {
		return PRSyncResult{}, err
	}
	mr, merr := s.vcs.MergeRequestForIID(ctx, ref, pr.Number)
	if merr != nil {
		if errors.Is(merr, vcs.ErrMergeRequestNotFound) {
			// 托管侧查不到（删除/权限收窄）：不改判、只刷新 synced_at 并留 note——
			// "查不到"不是"没合并"，静默改状态比报错更坏。
			if serr := q.SetPRRefSyncSnapshot(ctx, sqlc.SetPRRefSyncSnapshotParams{
				WorkspaceID: wsID, ID: pr.ID,
			}); serr != nil {
				return PRSyncResult{}, newError(httpStatusInternal, "sync_snapshot", serr.Error())
			}
			if _, aerr := s.appendAudit(ctx, tx, wsID, sub, auditPRSync, "pr", pr.ID, nzRunID(pr.RunID), trigger,
				map[string]any{"note": "pr_not_found_on_vcs"}); aerr != nil {
				return PRSyncResult{}, aerr
			}
			return PRSyncResult{PR: pr, Note: "pr_not_found_on_vcs"}, nil
		}
		return PRSyncResult{}, syncVCSFailure(merr, "读取 PR 失败")
	}

	var changed []string
	note := ""
	// run 行（可能没有归属）：留痕与状态判定都用得到；无归属 PR 只回流 PR 事实。
	var run sqlc.Run
	haveRun := false
	if pr.RunID != nil && *pr.RunID != "" {
		if r, rerr := q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: *pr.RunID}); rerr == nil {
			run, haveRun = r, true
		} else if !errors.Is(rerr, pgx.ErrNoRows) {
			return PRSyncResult{}, newError(httpStatusInternal, "get_run", rerr.Error())
		}
	}

	// 1) head 漂移：PR 在托管侧又推了提交 → 走登记核心的同一套作废口径
	//（旧核验失效、分级重算、pending 评审请求置 stale）。
	current := pr
	if sha := strings.ToLower(strings.TrimSpace(mr.SHA)); sha != "" && sha != strings.ToLower(pr.HeadSha) {
		url := pr.Url
		if w := strings.TrimSpace(mr.WebURL); w != "" {
			url = w
		}
		num := pr.Number
		refreshed, replayed, rerr := func() (sqlc.PrRef, bool, error) {
			if !haveRun {
				return sqlc.PrRef{}, false, nil
			}
			return s.registerPRCoreTx(ctx, tx, q, wsID, sub, run, PRInput{
				URL: url, HeadSHA: sha, Number: &num, RepoID: pr.RepoID, BaseSHA: nzStr(pr.BaseSha),
				Reason: "sync: PR head 在托管侧推进", Source: "sync",
			}, "sync")
		}()
		if rerr != nil {
			return PRSyncResult{}, rerr
		}
		if haveRun {
			_ = replayed // 漂移分支里 (head,url) 必变，核心一定走 update 路径
			current = refreshed
			changed = append(changed, "head")
		} else {
			// 无 run 归属的 PR：核心（按 run 定位）用不上，只更新头行事实并作废核验。
			updated, uerr := q.UpdatePRRefHead(ctx, sqlc.UpdatePRRefHeadParams{
				WorkspaceID: wsID, ID: pr.ID, Url: url, HeadSha: sha, BaseSha: pr.BaseSha,
			})
			if uerr != nil {
				return PRSyncResult{}, newError(httpStatusInternal, "update_pr_head", uerr.Error())
			}
			current = updated
			changed = append(changed, "head")
			note = "head_drift_unbound"
		}
	}

	// 2) 托管侧合并/关闭回流。
	hostState := strings.TrimSpace(mr.State)
	switch hostState {
	case "merged":
		mergedBy := s.mapHostUserToPlatform(ctx, q, wsID, repo.HostKind, mr.MergedBy)
		mergedAt := mr.MergedAt
		var mergedAtPtr *time.Time
		if !mergedAt.IsZero() {
			t := mergedAt.UTC()
			mergedAtPtr = &t
		}
		updated, merr2 := q.MarkPRRefMergedOnHost(ctx, sqlc.MarkPRRefMergedOnHostParams{
			WorkspaceID: wsID, ID: current.ID, MergedAt: mergedAtPtr, MergedBy: optStr(mergedBy),
		})
		if merr2 != nil {
			return PRSyncResult{}, newError(httpStatusInternal, "mark_pr_merged_host", merr2.Error())
		}
		current = updated
		changed = append(changed, "merged")
		if haveRun {
			who := "托管侧用户 " + strings.TrimSpace(mr.MergedBy)
			if mergedBy != "" {
				who = "平台用户 " + mergedBy
			}
			trace := fmt.Sprintf(
				"PR !%d 已在托管侧合并（%s%s）。run %s 保持待评审：终态仍由人 approve/打回或实现 agent 过验收门收口（外部信号不越过状态机）。",
				current.Number, who, mergedAtLabel(mr.MergedAt), shortRunID(run.ID))
			if cerr := s.gateCommentTx(ctx, tx, q, wsID, sub, run.IssueID, trace); cerr != nil {
				return PRSyncResult{}, cerr
			}
		}
	case "closed":
		if current.ReviewState != "closed" {
			updated, cerr := q.SetPRRefClosed(ctx, sqlc.SetPRRefClosedParams{
				WorkspaceID: wsID, ID: current.ID,
			})
			if cerr != nil {
				return PRSyncResult{}, newError(httpStatusInternal, "close_pr", cerr.Error())
			}
			current = updated
			changed = append(changed, "closed")
			if haveRun {
				trace := fmt.Sprintf(
					"PR !%d 已在托管侧关闭（未合并）。run %s 的处置仍是人的动作：打回返工或关闭 issue。",
					current.Number, shortRunID(run.ID))
				if cerr := s.gateCommentTx(ctx, tx, q, wsID, sub, run.IssueID, trace); cerr != nil {
					return PRSyncResult{}, cerr
				}
			}
		}
	}

	// 3) 冲突回流：merge_status 只在值变化时写，冲突出现/解除各留一条痕。
	// 白名单过滤在写库前收口（评审 P1 纵深）：适配层之外的破窗值只会让这一维
	// 不写（未知不当事实），绝不能撞 0019 的 CHECK 把本轮已落的 head/merged 一起回滚。
	if ms := prSyncMergeStatus(mr.MergeStatus); ms != "" && ms != derefStr(current.MergeStatus) {
		if serr := q.SetPRRefSyncSnapshot(ctx, sqlc.SetPRRefSyncSnapshotParams{
			WorkspaceID: wsID, ID: current.ID, MergeStatus: strPtr(ms),
		}); serr != nil {
			return PRSyncResult{}, newError(httpStatusInternal, "sync_merge_status", serr.Error())
		}
		current.MergeStatus = &ms
		changed = append(changed, "merge_status")
		if haveRun {
			switch ms {
			case "cannot_be_merged":
				trace := fmt.Sprintf("PR !%d 与目标分支冲突（托管侧 merge_status=cannot_be_merged），需要 rebase/合并主干后更新 head。", current.Number)
				if cerr := s.gateCommentTx(ctx, tx, q, wsID, sub, run.IssueID, trace); cerr != nil {
					return PRSyncResult{}, cerr
				}
			case "can_be_merged":
				if derefStr(pr.MergeStatus) == "cannot_be_merged" {
					trace := fmt.Sprintf("PR !%d 冲突已解除（可合并）。", current.Number)
					if cerr := s.gateCommentTx(ctx, tx, q, wsID, sub, run.IssueID, trace); cerr != nil {
						return PRSyncResult{}, cerr
					}
				}
			}
		}
	}

	// 4) CI 结论快照（当前 tip）。
	ciState := ""
	if !current.Merged {
		pl, perr := s.vcs.PipelineForSHA(ctx, ref, current.HeadSha)
		if perr == nil {
			ciState = normalizeCIPipelineState(pl.Status)
		} else if errors.Is(perr, vcs.ErrPipelineNotFound) {
			ciState = "missing"
		} else {
			// 流水线读回失败不吞并 PR 其余事实：note 可见、值不写（下一轮再读）。
			note = joinNote(note, "ci_readback_failed")
			s.logf("prsync: 流水线读回失败 pr=%s err=%v", current.ID, perr)
		}
		if ciState != "" && ciState != derefStr(current.CiState) {
			if serr := q.SetPRRefSyncSnapshot(ctx, sqlc.SetPRRefSyncSnapshotParams{
				WorkspaceID: wsID, ID: current.ID, CiState: strPtr(ciState),
			}); serr != nil {
				return PRSyncResult{}, newError(httpStatusInternal, "sync_ci_state", serr.Error())
			}
			c := ciState
			current.CiState = &c
			changed = append(changed, "ci_state")
			if haveRun && (ciState == "failed") {
				trace := fmt.Sprintf("PR !%d 当前 head 的流水线失败（ci_state=failed），证据门在 run.done 会以 ci_not_green 拒绝进评审。", current.Number)
				if cerr := s.gateCommentTx(ctx, tx, q, wsID, sub, run.IssueID, trace); cerr != nil {
					return PRSyncResult{}, cerr
				}
			}
		}
	}

	// 5) 结算时间戳 + 脊柱留痕（有变化才写事件，轮询不刷流水）。
	if serr := q.SetPRRefSyncSnapshot(ctx, sqlc.SetPRRefSyncSnapshotParams{
		WorkspaceID: wsID, ID: current.ID,
	}); serr != nil {
		return PRSyncResult{}, newError(httpStatusInternal, "sync_stamp", serr.Error())
	}
	if _, aerr := s.appendAudit(ctx, tx, wsID, sub, auditPRSync, "pr", current.ID,
		nzRunID(pr.RunID), trigger, map[string]any{
			"changes": changed, "host_state": hostState, "merge_status": mr.MergeStatus,
			"ci_state": ciState, "head_sha": current.HeadSha, "note": note,
		}); aerr != nil {
		return PRSyncResult{}, aerr
	}
	if len(changed) > 0 && haveRun {
		if eerr := s.appendServerEventTx(ctx, q, run.ID, "pr_sync", map[string]any{
			"changes": changed, "pr_id": current.ID, "pr_number": current.Number,
			"head_sha": current.HeadSha, "host_state": hostState, "trigger": trigger,
		}); eerr != nil {
			return PRSyncResult{}, eerr
		}
	}
	if note == "" && len(changed) == 0 {
		note = "no_change"
	}
	return PRSyncResult{PR: current, Changed: changed, Note: note}, nil
}

// mapHostUserToPlatform 把托管侧用户名映射回平台用户（external_identity）；
// 映射不到返回空串——merged_by 留 NULL，绝不把外部账号名当平台身份写进列里。
func (s *Service) mapHostUserToPlatform(ctx context.Context, q *sqlc.Queries, wsID, provider, hostUser string) string {
	hostUser = strings.TrimSpace(hostUser)
	if hostUser == "" {
		return ""
	}
	ext, err := q.GetExternalIdentity(ctx, sqlc.GetExternalIdentityParams{
		WorkspaceID: wsID, Provider: provider, ExternalUserID: hostUser,
	})
	if err != nil || ext.UserID == nil || *ext.UserID == "" {
		return ""
	}
	return *ext.UserID
}

// normalizeCIPipelineState 把托管侧流水线状态归一到回流词表
// （success|failed|running|missing；GitLab/Gitee 的中间态统一算 running）。
func normalizeCIPipelineState(status string) string {
	switch strings.TrimSpace(strings.ToLower(status)) {
	case "success":
		return "success"
	case "failed", "canceled", "cancelled":
		return "failed"
	case "":
		return "running"
	default:
		return "running"
	}
}

// syncVCSFailure 把 VCS 读回错误映射成稳定 service 错误（不 500 兜圈：
// 凭据被拒 / 不可达是重试可解的 409/424，其余按内部错误冒泡）。
func syncVCSFailure(err error, prefix string) error {
	switch {
	case errors.Is(err, vcs.ErrUnauthorized):
		return errConflict("vcs_unauthorized", "VCS 凭证被拒，回流读回未执行: "+prefix)
	default:
		return newError(httpStatusInternal, "pr_sync_vcs", prefix+": "+err.Error())
	}
}

// prSyncMergeStatus 与 pr_ref_merge_status_check（0019）同词表：白名单外一律空串，
// 由调用处跳过写入——未知不当事实，破窗值也不撞 CHECK。
func prSyncMergeStatus(v string) string {
	switch s := strings.TrimSpace(v); s {
	case "can_be_merged", "cannot_be_merged", "unchecked":
		return s
	default:
		return ""
	}
}

// EnqueuePRSyncJob 供入站回调在"事件通过三要件"后排队一次读回（独立事务：
// 入站管道已按自身语义结算审计，队列写失败只记日志、不拖 200 回执——
// 下一次事件或手动 sync 都能补上）。
func (s *Service) EnqueuePRSyncJob(ctx context.Context, wsID, repoID string) error {
	return s.tx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		return q.EnqueuePRSyncJob(ctx, sqlc.EnqueuePRSyncJobParams{
			ID: ids.New(), WorkspaceID: wsID, RepoID: repoID,
		})
	})
}

// DrainPRSyncJobs 执行一轮读回任务认领与结算（返回本轮结算行数）。
// 每个 PR 的 sync 各开一个 wsTx：单仓批量不长期占链锁，失败只影响自己的行。
func (s *Service) DrainPRSyncJobs(ctx context.Context, limit int) (int, error) {
	if s.vcs == nil {
		return 0, nil // VCS 未装配：任务留在库里等装配（不清算、不烧预算，同 gate 投递）
	}
	q := s.q()
	if _, err := q.ReclaimStalePRSyncJobs(ctx, int32(prSyncStaleGrace/time.Second)); err != nil {
		return 0, newError(httpStatusInternal, "pr_sync_reclaim", err.Error())
	}
	wsIDs, err := q.ListDuePRSyncWorkspaces(ctx)
	if err != nil {
		return 0, newError(httpStatusInternal, "pr_sync_list_ws", err.Error())
	}
	if limit <= 0 {
		limit = 10
	}
	settled := 0
	sub := authz.Subject{ActorType: "system", ActorID: "pr-sync", WorkspaceID: ""}
	for _, wsID := range wsIDs {
		sub.WorkspaceID = wsID
		jobs, err := q.ClaimPRSyncBatch(ctx, sqlc.ClaimPRSyncBatchParams{
			WorkspaceID: wsID, BatchLimit: int32(limit),
		})
		if err != nil {
			s.logf("pr-sync: claim ws=%s err=%v", wsID, err)
			continue
		}
		for _, job := range jobs {
			if s.runPRSyncJob(ctx, wsID, sub, job) {
				settled++
			}
		}
	}
	return settled, nil
}

// runPRSyncJob 结算一个读回任务：仓库内开放 PR 逐个读回。返回是否已出结果
// （done/failed 为 true；退避重试为 false）。
func (s *Service) runPRSyncJob(ctx context.Context, wsID string, sub authz.Subject, job sqlc.PrSyncJob) bool {
	q := s.q()
	prs, err := q.ListOpenPRRefsByRepo(ctx, sqlc.ListOpenPRRefsByRepoParams{
		WorkspaceID: wsID, RepoID: job.RepoID, Limit: prSyncRepoPRLimit,
	})
	if err != nil {
		return s.settlePRSyncFail(ctx, q, job, truncateErr(err))
	}
	var firstErr error
	for _, pr := range prs {
		if _, serr := s.syncPR(ctx, wsID, sub, pr.ID, "webhook"); serr != nil {
			var se *Error
			if errors.As(serr, &se) && se.Status < httpStatusInternal {
				firstErr = serr // 业务拒绝（vcs_unauthorized 等）也退避：可能是暂态
				continue
			}
			firstErr = serr
		}
	}
	if firstErr != nil {
		return s.settlePRSyncDefer(ctx, q, job, truncateErr(firstErr))
	}
	tag, err := q.MarkPRSyncJobDone(ctx, job.ID)
	if err != nil {
		s.logf("pr-sync: 结算 done 失败 id=%s err=%v", job.ID, err)
		return false
	}
	if tag.RowsAffected() == 0 {
		s.logf("pr-sync: 行已被回收重投，本次按至少一次口径结算 id=%s repo=%s", job.ID, job.RepoID)
	}
	return true
}

// settlePRSyncDefer 失败退避：指数退避 30s*2^(n-1) 封顶 2h，触顶落 failed。
func (s *Service) settlePRSyncDefer(ctx context.Context, q *sqlc.Queries, job sqlc.PrSyncJob, reason string) bool {
	backoff := int64(30) << min(int(job.Attempts-1), 12)
	if backoff > 7200 {
		backoff = 7200
	}
	if _, err := q.DeferPRSyncJob(ctx, sqlc.DeferPRSyncJobParams{
		ID: job.ID, MaxAttempts: prSyncMaxAttempts,
		BackoffSecs: int32(backoff), LastError: strPtr(reason),
	}); err != nil {
		s.logf("pr-sync: defer 失败 id=%s err=%v", job.ID, err)
	}
	return false
}

// settlePRSyncFail 不可恢复的解析类失败（repo 行都没了）：直接 failed 终态留痕。
func (s *Service) settlePRSyncFail(ctx context.Context, q *sqlc.Queries, job sqlc.PrSyncJob, reason string) bool {
	if _, err := q.DeferPRSyncJob(ctx, sqlc.DeferPRSyncJobParams{
		ID: job.ID, MaxAttempts: 0, BackoffSecs: prSyncHoldSecs, LastError: strPtr(reason),
	}); err != nil {
		s.logf("pr-sync: 失败结算写入失败 id=%s reason=%s err=%v", job.ID, reason, err)
	}
	return true
}

// RunPRSyncLoop 随进程 ctx 收尾的周期读回（cmd/server 装载，同 gate 投递循环）。
func (s *Service) RunPRSyncLoop(ctx context.Context, poll time.Duration) {
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.DrainPRSyncJobs(ctx, 10); err != nil {
				s.logf("pr-sync: pump: %v", err)
			}
		}
	}
}

func nzRunID(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func shortRunID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func mergedAtLabel(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return "，时间 " + ts.UTC().Format(time.RFC3339) + " "
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + ";" + b
}
