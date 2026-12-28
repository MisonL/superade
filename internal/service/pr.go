package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/vcs"
)

// MISON-11（M4-E）：run↔代码↔PR 生命周期 + 证据核验 + Review 门。
// 约定（ADR-010、SPEC-P1-03 §3/§4）：
//   - 每次认领为一个 run 建独立 workspace_unit（worktree 形态、分支带 run 标识），
//     离开占用态/终态时按结果回收（blocked 保留、merged 记 merged、打回记 abandoned、
//     orphaned 记 dirty），下一次认领新建。
//   - agent 只能登记 PR（POST /runs/{id}/pr，idempotent 按 repo+number）；
//     MISON-43 起 daemon 也可经 WS pr.created 上报同一颗登记核心（source='daemon'）。
//     证据核验以"已登记 PR 的 tip == 证据 head_sha 且该 SHA 的 CI 为 success"为准。
//   - 合并门分两级（ADR-019 取代旧"user-only"全量口径）：人终审直合照旧；实现 agent
//     自合要求 CI 可信证据 + 关键路径验收门（Verifier 结论或 60 分钟降级留痕）。
//     打回仍只把 run 退回 queued 并 attempt+1（人的动作），同时回收工作副本。
//   - ci_mode=none 降级：隔离测试通过即可进评审（verified_by=daemon），合并仍须人。
const (
	unitKindWorktree = "worktree"
	unitStatusActive = "active"

	// 审计 verb（事件脊柱）。
	auditUnitCreate  = "unit.create"
	auditUnitRecycle = "unit.recycle"
	auditPRCreate    = "pr.create"
	auditPRMerge     = "run.merge"
	// MISON-43：PR 状态回流（服务端 VCS 读回）的脊柱 verb。
	auditPRSync = "pr.sync"
)

// PRInput 是登记 PR 的入参（POST /runs/{id}/pr，以及 MISON-43 的 daemon WS
// pr.created 帧——两条入口共用同一颗核心 registerPRCoreTx，幂等与分级口径不漂移）。
type PRInput struct {
	URL      string
	HeadSHA  string
	BaseSHA  string
	Number   *int64
	RepoID   string
	Title    string
	Reason   string
	RepoKind string // 可选覆盖 host_kind；缺省取仓库记录
	// Source 记录生命周期行的写入面：rest = agent 自登记；daemon = daemon WS 上报。
	// 空按 rest。它只是来历，不参与任何判定。
	Source string
}

// RegisterPR 把一个 run 的 PR 回流登记到服务端：它是证据核验的"tip"来源，
// 也是合并门的对象。幂等键：同 run 同 repo 同 number 重复登记直接返回既有行，
// 不重复写审计；head_sha 变化（PR 更新推送）时更新行并作废旧核验（head_sha_verified=false）。
func (s *Service) RegisterPR(ctx context.Context, sub authz.Subject, runID string, in PRInput) (sqlc.PrRef, bool, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.PrRef{}, false, err
	}
	if err := s.authorize(ctx, sub, "update", "run", runID); err != nil {
		return sqlc.PrRef{}, false, err
	}
	var (
		out      sqlc.PrRef
		replayed bool
	)
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: runID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", runID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if domain.Terminal(run.State) {
			return errConflict("run_terminal", "已终态的 run 不再登记 PR").withDetails("state", run.State)
		}
		// MISON-14：登记 PR 属对 run 的写，先过可见性链（执行 agent 本人豁免）。
		if err := guardRun(ctx, q, wsID, sub, run); err != nil {
			return err
		}
		// MISON-47（评审返修 F1）：PR 登记是 run 外部记录的写入口——第三方 agent 不得
		// 为他人 run 凭空造记录。归属判定收口在 registerPRCoreTx（REST 与 daemon
		// pr.created 两条入口共用同一道门，判定与 claim/renew/迁移/取消同源；
		// user/system 不受限，webhook/CI 回流走 system actor）。
		out, replayed, err = s.registerPRCoreTx(ctx, tx, q, wsID, sub, run, in, prSourceOrDefault(in.Source))
		return err
	})
	return out, replayed, err
}

// prSourceOrDefault 把入参来源归一到词表（未知值按 rest，不给新词开后门）。
func prSourceOrDefault(src string) string {
	if src == "daemon" {
		return "daemon"
	}
	return "rest"
}

// registerPRCoreTx 是 PR 登记的唯一实现体，REST 与 daemon WS 两条入口共用。
// 调用方必须已锁住 run 行（GetRunForUpdate）、完成归属/可见性/终态核验。
// 返回 replayed=true 表示幂等重放命中既有行（head/url 未变），不重复写审计。
func (s *Service) registerPRCoreTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string,
	sub authz.Subject, run sqlc.Run, in PRInput, source string,
) (sqlc.PrRef, bool, error) {
	if strings.TrimSpace(in.URL) == "" || strings.TrimSpace(in.HeadSHA) == "" {
		return sqlc.PrRef{}, false, errInvalid("pr_fields_required", "pr 登记需要 url 与 head_sha")
	}
	// MISON-47（评审返修 F1）：归属门随登记核心走，两条建档通道（REST/daemon）同判。
	if err := requireAgentOwnsRun(sub, run); err != nil {
		return sqlc.PrRef{}, false, err
	}
	repo, repoID, err := s.resolvePRRepo(ctx, q, wsID, run, in)
	if err != nil {
		return sqlc.PrRef{}, false, err
	}
	// MISON-14 交汇校验：项目声明了 project_repo 绑定时，run 涉及的仓库
	// 必须命中绑定且执行 agent 有 reach 授权，否则不放行。
	if err := s.enforceRunRepoAccess(ctx, q, wsID, run, repo.ID); err != nil {
		return sqlc.PrRef{}, false, err
	}
	number, err := s.resolvePRNumber(ctx, q, wsID, repo.ID, in, run.ID)
	if err != nil {
		return sqlc.PrRef{}, false, err
	}
	existing, err := q.GetPRRefByRepoNumber(ctx, sqlc.GetPRRefByRepoNumberParams{
		WorkspaceID: wsID, RepoID: repo.ID, Number: number,
	})
	if err == nil {
		// 同 (repo, number) 已被别的 run 登记 → 冲突，先于幂等重放判定，避免误回放别人的 PR。
		if existing.RunID != nil && *existing.RunID != run.ID {
			return sqlc.PrRef{}, false, errConflict("pr_taken", "该 PR 已登记在其它 run 名下").
				withDetails("pr_id", existing.ID, "run_id", *existing.RunID)
		}
		// 同 run 的重复登记 → 幂等重放；head_sha 变化则视为 PR 更新（失效旧核验）。
		if existing.HeadSha == in.HeadSHA && existing.Url == in.URL {
			// 独立评审 F-2：unknown 是 fail closed 的临时态，不该被幂等重放永久固化。
			// 登记时托管侧瞬时故障（超时/导出失败/清单截断）会落 unknown，同 head
			// 重试却直接回放旧行——该 PR 就被永久钉在 critical，Verifier 收到一批
			// 本不需要的评审请求。重放时若仍是 unknown 就重算一次快照；重算拿不到清单
			// 依旧落 unknown，方向仍是 fail closed。
			if gateClassOrDefault(existing.GateClass) == domain.GateClassUnknown {
				gateClass, gateCats, _, gateErr := s.classifyPRGateAtRegister(ctx, q, wsID, repo, existing)
				if gateErr != nil {
					return sqlc.PrRef{}, false, gateErr
				}
				applyGateSnapshot(&existing, gateClass, gateCats, s.now())
			}
			return existing, true, nil
		}
		if existing.Merged {
			return sqlc.PrRef{}, false, errConflict("pr_already_merged", "已合并的 PR 不能再改 head").
				withDetails("pr_id", existing.ID)
		}
		updated, err := q.UpdatePRRefHead(ctx, sqlc.UpdatePRRefHeadParams{
			WorkspaceID: wsID, ID: existing.ID, Url: in.URL,
			HeadSha: in.HeadSHA, BaseSha: optStr(in.BaseSHA),
		})
		if err != nil {
			return sqlc.PrRef{}, false, newError(httpStatusInternal, "update_pr", err.Error())
		}
		// MISON-39（ADR-019）：head 变了分级要重算——快照随登记/更新一并落库。
		gateClass, gateCats, gateNote, gateErr := s.classifyPRGateAtRegister(ctx, q, wsID, repo, updated)
		if gateErr != nil {
			return sqlc.PrRef{}, false, gateErr // 分级快照写失败即反滚整次 head 更新，不留旧分级（fail closed）
		}
		// MISON-39 返修（Verifier P1-2）：head 推进即作废该 PR 全部 pending 评审请求——
		// 结论/降级窗口只属于登记时的 head，新 head 必须重开请求重新计时。
		staled, serr := q.StalePendingGateRequestsByPR(ctx, sqlc.StalePendingGateRequestsByPRParams{
			WorkspaceID: wsID, PrID: updated.ID,
		})
		if serr != nil {
			return sqlc.PrRef{}, false, newError(httpStatusInternal, "stale_gate_requests", serr.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, auditPRCreate, "pr", updated.ID, run.ID, in.Reason,
			map[string]any{
				"event": "updated", "pr_id": updated.ID, "repo_id": updated.RepoID,
				"number": updated.Number, "head_sha": updated.HeadSha,
				"previous_head_sha": existing.HeadSha,
				"gate_class":        gateClass, "gate_categories": gateCats, "gate_note": gateNote,
				"staled_gate_requests": len(staled), "source": source,
			}); err != nil {
			return sqlc.PrRef{}, false, err
		}
		// MISON-22：PR 又推了新提交 -> 产出的 head_sha 跟着走（返工时要继承最新产出）。
		if err := s.recordArtifactTx(ctx, tx, q, wsID, sub, run.IssueID, "pr", in.Reason, ContextArtifact{
			Kind: "pr", URL: updated.Url, Number: updated.Number,
			HeadSHA: updated.HeadSha, State: "updated", RunID: run.ID,
		}); err != nil {
			return sqlc.PrRef{}, false, err
		}
		// MISON-39 二轮 P3-C：响应体里的分级要与库里落的一致。created/updated 这两行
		// 是 SetPRGateClass 之前读/写的，不回写就出现「首次登记响应没有 gate_class、
		// head 更新响应是旧分级」——实现方看不到自己被判定成哪一级。
		applyGateSnapshot(&updated, gateClass, gateCats, s.now())
		return updated, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return sqlc.PrRef{}, false, newError(httpStatusInternal, "get_pr", err.Error())
	}
	runIDPtr := run.ID
	srcPtr := source
	created, err := q.CreatePRRef(ctx, sqlc.CreatePRRefParams{
		ID: ids.New(), WorkspaceID: wsID, RepoID: repo.ID, RunID: &runIDPtr,
		Number: number, Url: in.URL, HeadSha: in.HeadSHA, BaseSha: optStr(in.BaseSHA),
		Source: &srcPtr,
	})
	if err != nil {
		if isUniqueViolation(err) {
			return sqlc.PrRef{}, false, errConflict("pr_taken", "该 PR 已登记")
		}
		return sqlc.PrRef{}, false, newError(httpStatusInternal, "create_pr", err.Error())
	}
	if run.UnitID != nil {
		if err := q.AddUnitReference(ctx, sqlc.AddUnitReferenceParams{
			UnitID: *run.UnitID, ExternalUrl: created.Url, IssueKey: optStr(strings.TrimSpace(in.Reason)),
		}); err != nil && !isUniqueViolation(err) && !isCheckViolation(err) {
			return sqlc.PrRef{}, false, newError(httpStatusInternal, "unit_reference", err.Error())
		}
	}
	// MISON-39（ADR-019）：登记即分级——向 VCS 取 PR 变更清单按 CriticalPathCatalog
	// 落 gate 快照；拿不到清单按 unknown fail closed，不静默放行。
	gateClass, gateCats, gateNote, gateErr := s.classifyPRGateAtRegister(ctx, q, wsID, repo, created)
	if gateErr != nil {
		return sqlc.PrRef{}, false, gateErr // 同上：登记与分级快照必须同成同败
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditPRCreate, "pr", created.ID, run.ID, in.Reason,
		map[string]any{
			"event": "created", "pr_id": created.ID, "repo_id": created.RepoID, "repo_id_in": repoID,
			"number": created.Number, "head_sha": created.HeadSha, "url": created.Url,
			"gate_class": gateClass, "gate_categories": gateCats, "gate_note": gateNote,
			"source": source,
		}); err != nil {
		return sqlc.PrRef{}, false, err
	}
	// MISON-22：产出登记进上下文，下一个 run 继承的是"PR 在哪、head 是哪个"。
	if err := s.recordArtifactTx(ctx, tx, q, wsID, sub, run.IssueID, "pr", in.Reason, ContextArtifact{
		Kind: "pr", URL: created.Url, Number: created.Number,
		HeadSHA: created.HeadSha, State: "open", RunID: run.ID,
	}); err != nil {
		return sqlc.PrRef{}, false, err
	}
	applyGateSnapshot(&created, gateClass, gateCats, s.now())
	return created, false, nil
}

// applyGateSnapshot 把 classifyPRGateAtRegister 刚落库的分级快照同步回内存行，
// 让 RegisterPR 的响应与库里读到的一致（二轮 P3-C）。时间戳取调用方的时钟：
// 快照写在同一个事务、同一个 s.now() 源里，真实时钟下最多差几微秒。
func applyGateSnapshot(pr *sqlc.PrRef, class string, categories []string, at time.Time) {
	c := class
	ts := at
	pr.GateClass = &c
	pr.GateCategories = gateJSON(categories)
	pr.GateClassifiedAt = &ts
}

// resolvePRRepo 定位 PR 的仓库：显式 repo_id 优先；否则按 run 所属项目绑定的第一个仓库；
// 都没有时按 clone_url 的 host_kind 自动建一条（带 external_id 推导）——P1a 最小闭环允许
// 尚未接入 vcs 配置的仓库先登记 PR，CI 回读时再按凭证报 vcs 未授权。
func (s *Service) resolvePRRepo(ctx context.Context, q *sqlc.Queries, wsID string, run sqlc.Run, in PRInput) (sqlc.Repo, string, error) {
	if id := strings.TrimSpace(in.RepoID); id != "" {
		r, err := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return sqlc.Repo{}, "", errNotFound("repo", id)
			}
			return sqlc.Repo{}, "", newError(httpStatusInternal, "get_repo", err.Error())
		}
		return r, r.ID, nil
	}
	iss, err := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: run.IssueID})
	if err != nil {
		return sqlc.Repo{}, "", newError(httpStatusInternal, "get_issue", err.Error())
	}
	if iss.ProjectID != nil {
		if r, err := q.GetFirstProjectRepo(ctx, sqlc.GetFirstProjectRepoParams{
			WorkspaceID: wsID, ProjectID: *iss.ProjectID,
		}); err == nil {
			return r, r.ID, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Repo{}, "", newError(httpStatusInternal, "project_repo", err.Error())
		}
	}
	kind := strings.TrimSpace(in.RepoKind)
	if kind == "" {
		kind = inferHostKindFromURL(in.URL)
	}
	if !validHostKind(kind) {
		return sqlc.Repo{}, "", errInvalid("invalid_repo_kind", "host_kind 不在词表")
	}
	cloneURL := strings.TrimSpace(in.URL)
	externalID := repoExternalIDFromURL(cloneURL)
	if externalID == "" {
		externalID = "pr:" + run.ID
	}
	// 已按 (host_kind, external_id) 登记过的仓库直接复用，不重复建。
	if existing, err := q.GetRepoByExternal(ctx, sqlc.GetRepoByExternalParams{
		WorkspaceID: wsID, HostKind: kind, ExternalID: externalID,
	}); err == nil {
		return existing, existing.ID, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return sqlc.Repo{}, "", newError(httpStatusInternal, "get_repo", err.Error())
	}
	// MISON-45：agent 在 PR 登记时自建的 repo 行不是受信证据源——host 由 agent
	// 自带 URL 决定、无凭据、未经管理员核验，只能落 evidence_trusted=false：
	// 证据回读拒给 verified_by=ci、分级一律 unknown（fail closed）、agent 自合并拒绝。
	// 管理员经 POST /repos/{id}/verify（token 校验通过 + 已绑定托管凭据）后转正
	// （inbound.go VerifyRepo）。
	created, err := q.CreateRepo(ctx, sqlc.CreateRepoParams{
		ID: ids.New(), WorkspaceID: wsID, HostKind: kind, ExternalID: externalID,
		CloneUrl: cloneURL, DefaultBranch: "main", EvidenceTrusted: false,
	})
	if err != nil {
		if isUniqueViolation(err) {
			return sqlc.Repo{}, "", errConflict("repo_taken", "同一 workspace 下仓库标识冲突")
		}
		return sqlc.Repo{}, "", newError(httpStatusInternal, "create_repo", err.Error())
	}
	return created, created.ID, nil
}

func validHostKind(k string) bool {
	switch k {
	case "gitlab", "gitee", "codeup", "coding", "generic_http":
		return true
	}
	return false
}

// repoExternalIDFromURL 从 PR/MR URL 推导仓库标识（GitLab: groups/ns/project + /-/merge_requests/N；
// Gitee: owner/repo + /pulls/N）。返回对应托管可接受的仓库路径形态（GitLab REST 的 :id 可为
// URL 编码的 namespace/project；Gitee v5 用 path_with_namespace=owner/repo）。
func repoExternalIDFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	p := strings.Trim(u.Path, "/")
	if i := strings.Index(p, "/-/"); i > 0 {
		p = p[:i]
	}
	if i := strings.LastIndex(p, "/pulls/"); i > 0 {
		p = p[:i]
	}
	return p
}

// inferHostKindFromURL 未显式给 host_kind 时按 PR URL 的 host 推断仓库类型：
// gitee.com（含 www）归 gitee，其余维持 P1a 默认 gitlab。显式 repo_id/host_kind 永远优先。
func inferHostKindFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err == nil {
		host := strings.ToLower(strings.TrimPrefix(u.Hostname(), "www."))
		if host == "gitee.com" {
			return "gitee"
		}
	}
	return "gitlab"
}

// evidenceCIRef 取证据落库时记录的可信 CI 引用；旧数据没有时退回 verified_by。
func evidenceCIRef(run sqlc.Run) string {
	var doc struct {
		CIRef string `json:"ci_ref"`
	}
	if len(run.Evidence) > 0 {
		_ = json.Unmarshal(run.Evidence, &doc)
	}
	if s := strings.TrimSpace(doc.CIRef); s != "" {
		return s
	}
	return derefStr(run.EvidenceVerifiedBy)
}

// resolvePRNumber 决定 PR 编号：显式 number 优先；否则按 repo 内已有 PR 最大号 +1（与 VCS 语义
// 不一致时以显式 number 为准；URL 末段能解析出数字时也用它兜底）。
func (s *Service) resolvePRNumber(ctx context.Context, q *sqlc.Queries, wsID, repoID string, in PRInput, runID string) (int64, error) {
	if in.Number != nil && *in.Number > 0 {
		return *in.Number, nil
	}
	if n := trailingNumber(in.URL); n > 0 {
		return n, nil
	}
	// 没有显式编号：取当前仓库内最大值 +1；值与 VCS 真号可能不同，
	// 因此只用于最小闭环，显式编号是推荐用法。
	var max int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(number), 0) FROM pr_ref WHERE workspace_id = $1 AND repo_id = $2`,
		wsID, repoID).Scan(&max); err != nil {
		return 0, newError(httpStatusInternal, "pr_number", err.Error())
	}
	return max + 1, nil
}

func trailingNumber(raw string) int64 {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	if i == len(s) || len(s)-i > 18 {
		return 0
	}
	var n int64
	for _, c := range s[i:] {
		n = n*10 + int64(c-'0')
	}
	return n
}

// MergePRInput 是 POST /prs/{id}/merge 的入参。
type MergePRInput struct {
	// ExpectedHeadSHA 可选：人评审时看到的 head；不一致即 409，防"看的是旧 diff"。
	ExpectedHeadSHA string
	Reason          string
}

// MergePR 是 PR 合并门（ADR-019 分级：user 终审直合 / 实现 agent 经验收门自合，
// 经 Gate + 状态机双层校验）：
//  1. PR 未合并；所属 run 必须在 review 状态（否则 not_in_review）；
//  2. 证据必须已核验（verified_by 非空），且 PR head 与证据 head 一致（否则 head_sha_mismatch）；
//  3. ExpectedHeadSHA 给了就必须等于 PR head；
//  4. agent 自合再走验收门（acceptance.go）：非实现者 403，非 CI 证据 403，
//     repo 未受信 409（MISON-45：证据与分级的读侧信任根），
//     关键路径无结论 409（gate_verdict_missing/pending/blocked/stale）；
//  5. 若装配了 VCS 客户端：先核 MR 实际 tip 仍等于 head（防评审后 PR 又被推进），再调合并 API；
//  6. 同事务：PR 标 merged、run 推 merged（attempt/消耗、ended_at）、review_decision 留痕
//     （仅 user）、unit 回收、审计（含 gate_mode）。
//
// 幂等：已合并的 PR 直接返回当前状态（不再写审计/调 VCS）。
func (s *Service) MergePR(ctx context.Context, sub authz.Subject, prID string, in MergePRInput) (sqlc.PrRef, sqlc.Run, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.PrRef{}, sqlc.Run{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbMerge, "pr", prID); err != nil {
		return sqlc.PrRef{}, sqlc.Run{}, err
	}
	var (
		outPR  sqlc.PrRef
		outRun sqlc.Run
	)
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		pr, err := q.GetPRRefForUpdate(ctx, sqlc.GetPRRefForUpdateParams{WorkspaceID: wsID, ID: prID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("pr", prID)
			}
			return newError(httpStatusInternal, "get_pr", err.Error())
		}
		if pr.Merged {
			outPR = pr
			if pr.RunID != nil {
				if r, gerr := q.GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: *pr.RunID}); gerr == nil {
					outRun = r
				}
			}
			return nil
		}
		if pr.RunID == nil {
			return errConflict("pr_unbound", "PR 没有归属 run，无法走合并门").withDetails("pr_id", pr.ID)
		}
		run, err := s.lockRunTx(ctx, q, wsID, *pr.RunID)
		if err != nil {
			return err
		}
		// MISON-14：合并是终态写，私有项目下对非成员不可见（404）。
		if err := guardRun(ctx, q, wsID, sub, run); err != nil {
			return err
		}
		pr2, run2, err := s.mergePRTx(ctx, tx, q, wsID, sub, pr, run, in.ExpectedHeadSHA, in.Reason)
		if err != nil {
			return err
		}
		outPR, outRun = pr2, run2
		return nil
	})
	if err == nil {
		// MISON-39 返修（Verifier P2-4）：合并事务已提交（远端 merge 确认可达）才
		// 尽力送走降级 PR 留痕；失败留在队列由周期循环重试，不反噬合并结果。
		if _, derr := s.DrainGatePRDeliveries(ctx, 5); derr != nil {
			s.logf("gate: 合并后 PR 留痕投递失败（队列重试）err=%v", derr)
		}
	}
	return outPR, outRun, err
}

func (s *Service) lockRunTx(ctx context.Context, q *sqlc.Queries, wsID, runID string) (sqlc.Run, error) {
	run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: runID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.Run{}, errNotFound("run", runID)
		}
		return sqlc.Run{}, newError(httpStatusInternal, "get_run", err.Error())
	}
	return run, nil
}

// mergePRTx 是合并门的唯一实现（POST /prs/{id}/merge 与 review approve 都走这里）。
// 调用方必须已锁住 pr 与 run 行。ADR-019 分级后的两条入口：
//   - user：人类终审，照旧直合（gate_mode=human，人是最高判定，不要求 Verifier 结论）；
//   - agent：仅限该 run 的实现 agent 自合并，且证据须来自 CI 可信源
//     （ci_mode=none 的 daemon 降级核验与 human_override 仍由人闭环——SPEC-P1-04 锁定
//     决策不因分级放开），再经关键路径验收门（evaluateGateForAgentMerge）。
func (s *Service) mergePRTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	pr sqlc.PrRef, run sqlc.Run, expectedHeadSHA, reason string) (sqlc.PrRef, sqlc.Run, error) {
	isUser := sub.ActorType == string(domain.ActorUser)
	if !isUser && sub.ActorType != string(domain.ActorAgent) {
		return sqlc.PrRef{}, sqlc.Run{}, errForbidden("actor_not_allowed", "合并只能由 user 终审或实现 agent 触发")
	}
	if run.State != domain.RunReview {
		return sqlc.PrRef{}, sqlc.Run{}, errConflict("not_in_review", "只有待评审的 run 可以合并 PR").
			withDetails("state", run.State, "pr_id", pr.ID, "run_id", run.ID)
	}
	evHead := derefStr(run.EvidenceHeadSha)
	if evHead == "" || derefStr(run.EvidenceVerifiedBy) == "" {
		return sqlc.PrRef{}, sqlc.Run{}, errConflict("evidence_unverified", "run 尚未通过证据核验，不能合并").
			withDetails("run_id", run.ID)
	}
	if evHead != pr.HeadSha {
		return sqlc.PrRef{}, sqlc.Run{}, errConflict("head_sha_mismatch", "评审的 head 与 PR 当前 head 不一致").
			withDetails("evidence_head_sha", evHead, "pr_head_sha", pr.HeadSha)
	}
	if expectedHeadSHA != "" && expectedHeadSHA != pr.HeadSha {
		return sqlc.PrRef{}, sqlc.Run{}, errConflict("head_sha_mismatch", "expected_head_sha 与 PR head 不一致").
			withDetails("expected", expectedHeadSHA, "current", pr.HeadSha)
	}
	gateMode := gateModeHuman
	if !isUser {
		if sub.ActorID != run.AgentID {
			return sqlc.PrRef{}, sqlc.Run{}, errForbidden("not_implementer", "只有该 run 的实现 agent 可以自合并").
				withDetails("run_id", run.ID)
		}
		if derefStr(run.EvidenceVerifiedBy) != domain.VerifiedByCI {
			return sqlc.PrRef{}, sqlc.Run{}, errForbidden("requires_human_review",
				"证据非 CI 可信源（无流水线降级或人工旁路），合并必须由人终审").
				withDetails("verified_by", derefStr(run.EvidenceVerifiedBy), "run_id", run.ID)
		}
		// MISON-45：证据与分级这两个可信输入都读 repo 行的 host——自合并前复核受信
		// 标记，未受信（agent 自建、未经管理员 verify 转正）的 repo 不得成为 agent
		// 自合并的依据；查不到 repo 同样按未受信 fail closed。人终审不受此限。
		gateRepo, gerr := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: wsID, ID: pr.RepoID})
		if gerr != nil && !errors.Is(gerr, pgx.ErrNoRows) {
			return sqlc.PrRef{}, sqlc.Run{}, newError(httpStatusInternal, "get_repo", gerr.Error())
		}
		if gerr != nil || !gateRepo.EvidenceTrusted {
			return sqlc.PrRef{}, sqlc.Run{}, errConflict("repo_untrusted",
				"PR 指向的仓库未受信（agent 自建 repo 行未经管理员 verify 转正），不能作为 CI 证据源与分级依据").
				withDetails("repo_id", pr.RepoID, "run_id", run.ID)
		}
		mode, gerr := s.evaluateGateForAgentMerge(ctx, tx, q, wsID, sub, pr, run, reason)
		if gerr != nil {
			return sqlc.PrRef{}, sqlc.Run{}, gerr
		}
		gateMode = mode
	}
	// 4) VCS 侧：MR tip 仍等于评审 head 才允许合并（防评审后被推进）。
	if s.vcs != nil {
		repo, rerr := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: wsID, ID: pr.RepoID})
		if rerr != nil {
			return sqlc.PrRef{}, sqlc.Run{}, newError(httpStatusInternal, "get_repo", rerr.Error())
		}
		ref, refErr := s.vcsRefFor(ctx, q, repo)
		if refErr != nil {
			return sqlc.PrRef{}, sqlc.Run{}, refErr
		}
		mr, merr := s.vcs.MergeRequestForIID(ctx, ref, pr.Number)
		if merr != nil {
			v := vcsFailureVerdict(merr, "读取 MR 失败")
			return sqlc.PrRef{}, sqlc.Run{}, errConflict("vcs_merge_failed", v.Detail).withDetails("reason_code", v.ReasonCode)
		}
		if mr.SHA != pr.HeadSha {
			return sqlc.PrRef{}, sqlc.Run{}, errConflict("head_sha_mismatch", "VCS 上 PR tip 已变化，需重新评审").
				withDetails("pr_head_sha", pr.HeadSha, "vcs_head_sha", mr.SHA)
		}
		if mr.State != "merged" {
			if err := s.vcs.MergeMergeRequest(ctx, ref, pr.Number, pr.HeadSha); err != nil {
				v := vcsFailureVerdict(err, "合并 MR 失败")
				return sqlc.PrRef{}, sqlc.Run{}, errConflict("vcs_merge_failed", v.Detail).withDetails("reason_code", v.ReasonCode)
			}
		}
	}
	// 5) 同事务：先走状态机 review→merged（ended_at 落库），再更新 PR/决策/unit/审计。
	// GateSatisfied 置真：验收/合并判定已在上面完成，domain.Guard 不再重复查库；
	// 其它入口（HTTP transitions/daemon）拿不到这个真值。
	res, err := s.applyRunTransition(ctx, tx, q, wsID, sub, run, TransitionInput{
		To: domain.RunMerged, Reason: reason, GateSatisfied: true,
	})
	if err != nil {
		return sqlc.PrRef{}, sqlc.Run{}, err
	}
	if res.rejected != nil {
		return sqlc.PrRef{}, sqlc.Run{}, res.rejected
	}
	mergedRun := res.run
	mergedBy := sub.ActorID
	updatedPR, err := q.MarkPRRefMerged(ctx, sqlc.MarkPRRefMergedParams{
		WorkspaceID: wsID, ID: pr.ID, ReviewState: "merged", MergedBy: &mergedBy,
	})
	if err != nil {
		return sqlc.PrRef{}, sqlc.Run{}, newError(httpStatusInternal, "mark_pr_merged", err.Error())
	}
	if isUser {
		// review_decision 行保留给"人批准"这一权威语义（回放里是评审批准节点）；
		// agent 自合的依据是验收门审计（gate.* / run.merge.gate_mode），不冒充人评审。
		if _, err := q.CreateReviewDecision(ctx, sqlc.CreateReviewDecisionParams{
			ID: ids.New(), WorkspaceID: wsID, RunID: run.ID, ReviewerID: sub.ActorID,
			Decision: "approve", Reason: reason, HeadSha: pr.HeadSha, CiRef: optStr(evidenceCIRef(run)),
			// MISON-49：服务时钟 + 被批准的当前轮次（merged 边不动 attempt）。
			DecidedAt: s.now().UTC().Truncate(time.Microsecond),
			Attempt:   run.Attempt,
		}); err != nil {
			return sqlc.PrRef{}, sqlc.Run{}, newError(httpStatusInternal, "review_decision", err.Error())
		}
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditPRMerge, "pr", updatedPR.ID, run.ID, reason,
		map[string]any{
			"pr_id": updatedPR.ID, "run_id": run.ID, "head_sha": updatedPR.HeadSha,
			"merged_by": mergedBy, "ci_ref": evidenceCIRef(run), "gate_mode": gateMode,
		}); err != nil {
		return sqlc.PrRef{}, sqlc.Run{}, err
	}
	// MISON-22：合入是"人已确认并落地"的结论，同事务写进上下文（产出标 merged +
	// 一条已确认决策），后续 run 不再重复提同一件事。
	if err := s.recordMergeTx(ctx, tx, q, wsID, sub, run.IssueID, reason, ContextArtifact{
		Kind: "pr", URL: updatedPR.Url, Number: updatedPR.Number,
		HeadSHA: updatedPR.HeadSha, State: "merged", RunID: run.ID,
	}, "已合入 PR #"+strconv.FormatInt(updatedPR.Number, 10)+"（head_sha "+updatedPR.HeadSha+"）"); err != nil {
		return sqlc.PrRef{}, sqlc.Run{}, err
	}
	return updatedPR, mergedRun, nil
}

// GetPR 读一条 PR（带租户）。
func (s *Service) GetPR(ctx context.Context, sub authz.Subject, prID string) (sqlc.PrRef, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.PrRef{}, err
	}
	if err := s.authorize(ctx, sub, "read", "pr", prID); err != nil {
		return sqlc.PrRef{}, err
	}
	pr, err := s.q().GetPRRef(ctx, sqlc.GetPRRefParams{WorkspaceID: wsID, ID: prID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.PrRef{}, errNotFound("pr", prID)
		}
		return sqlc.PrRef{}, newError(httpStatusInternal, "get_pr", err.Error())
	}
	// MISON-14：PR 归属 run 时沿 run→issue→project 收紧。
	if pr.RunID != nil {
		if run, rerr := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: *pr.RunID}); rerr == nil {
			if gerr := guardRun(ctx, s.q(), wsID, sub, run); gerr != nil {
				return sqlc.PrRef{}, gerr
			}
		}
	}
	return pr, nil
}

// ListPRsByRun 列某 run 名下全部 PR（最新在前）。
func (s *Service) ListPRsByRun(ctx context.Context, sub authz.Subject, runID string) ([]sqlc.PrRef, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if _, err := s.GetRun(ctx, sub, runID); err != nil {
		return nil, err
	}
	rows, err := s.q().ListPRRefsByRun(ctx, sqlc.ListPRRefsByRunParams{WorkspaceID: wsID, RunID: &runID})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_prs", err.Error())
	}
	return rows, nil
}

// ListWorkspaceUnitsInput 列任务空间的过滤条件。
type ListWorkspaceUnitsInput struct {
	RunID  string
	Limit  int32
	Offset int32
}

// ListWorkspaceUnits 列任务空间（带租户）。
func (s *Service) ListWorkspaceUnits(ctx context.Context, sub authz.Subject, in ListWorkspaceUnitsInput) ([]sqlc.WorkspaceUnit, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "workspace_unit", ""); err != nil {
		return nil, err
	}
	rows, err := s.q().ListWorkspaceUnits(ctx, sqlc.ListWorkspaceUnitsParams{
		WorkspaceID: wsID, Limit: clampLimit(in.Limit), Offset: in.Offset, RunID: optStr(in.RunID),
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_units", err.Error())
	}
	// MISON-14：任务空间会暴露私有项目的分支/目录名，按所属 run 的可见性过滤。
	out := make([]sqlc.WorkspaceUnit, 0, len(rows))
	for _, u := range rows {
		if err := s.guardUnitAccess(ctx, wsID, sub, u); err != nil {
			continue
		}
		out = append(out, u)
	}
	return out, nil
}

// guardUnitAccess unit→run→issue→project 链；无 run 归属的空间保持可读。
func (s *Service) guardUnitAccess(ctx context.Context, wsID string, sub authz.Subject, u sqlc.WorkspaceUnit) error {
	if u.RunID == nil || *u.RunID == "" {
		return nil
	}
	run, err := s.q().GetRun(ctx, sqlc.GetRunParams{WorkspaceID: wsID, ID: *u.RunID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("workspace_unit", u.ID)
		}
		return newError(httpStatusInternal, "get_run", err.Error())
	}
	return guardRun(ctx, s.q(), wsID, sub, run)
}

// GetWorkspaceUnit 读单个任务空间。
func (s *Service) GetWorkspaceUnit(ctx context.Context, sub authz.Subject, id string) (sqlc.WorkspaceUnit, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.WorkspaceUnit{}, err
	}
	if err := s.authorize(ctx, sub, "read", "workspace_unit", id); err != nil {
		return sqlc.WorkspaceUnit{}, err
	}
	u, err := s.q().GetWorkspaceUnit(ctx, sqlc.GetWorkspaceUnitParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.WorkspaceUnit{}, errNotFound("workspace_unit", id)
		}
		return sqlc.WorkspaceUnit{}, newError(httpStatusInternal, "get_unit", err.Error())
	}
	if err := s.guardUnitAccess(ctx, wsID, sub, u); err != nil {
		return sqlc.WorkspaceUnit{}, err
	}
	return u, nil
}

// ensureUnitForClaim 在认领事务内确保 run 有 active 的工作副本：
// 已有 active unit 就复用（blocked 后续跑、interrupted 续跑不换工作副本），
// 否则新建一份 worktree 形态的 unit 并把 run.unit_id 指向它。
func (s *Service) ensureUnitForClaim(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject, run sqlc.Run) (*string, error) {
	existing, err := q.GetActiveUnitByRun(ctx, sqlc.GetActiveUnitByRunParams{WorkspaceID: wsID, RunID: &run.ID})
	if err == nil {
		if run.UnitID != nil && *run.UnitID != existing.ID {
			if _, uerr := q.SetRunUnitID(ctx, sqlc.SetRunUnitIDParams{WorkspaceID: wsID, ID: run.ID, UnitID: &existing.ID}); uerr != nil {
				return nil, newError(httpStatusInternal, "set_run_unit", uerr.Error())
			}
		}
		return &existing.ID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, newError(httpStatusInternal, "get_unit", err.Error())
	}
	// 分支带 run 标识（ADR-010 §1）：superade/run/<runID>；目录按 run 标识区分。
	short := run.ID
	if len(short) > 12 {
		short = short[:12]
	}
	branch := "superade/run/" + run.ID
	workdir := "runs/" + short
	var repoID *string
	if iss, ierr := q.GetIssue(ctx, sqlc.GetIssueParams{WorkspaceID: wsID, ID: run.IssueID}); ierr == nil && iss.ProjectID != nil {
		if r, rerr := q.GetFirstProjectRepo(ctx, sqlc.GetFirstProjectRepoParams{
			WorkspaceID: wsID, ProjectID: *iss.ProjectID,
		}); rerr == nil {
			repoID = &r.ID
		}
	}
	runID := run.ID
	now := s.now().UTC().Truncate(time.Microsecond)
	unit, err := q.CreateWorkspaceUnit(ctx, sqlc.CreateWorkspaceUnitParams{
		ID: ids.New(), WorkspaceID: wsID, Kind: unitKindWorktree, Status: unitStatusActive,
		Branch: &branch, Path: &workdir, RunID: &runID, RepoID: repoID, LastActiveAt: &now,
	})
	if err != nil {
		if isCheckViolation(err) {
			return nil, errInvalid("invalid_unit_field", "workspace_unit 字段不在枚举内")
		}
		return nil, newError(httpStatusInternal, "create_unit", err.Error())
	}
	if _, err := q.SetRunUnitID(ctx, sqlc.SetRunUnitIDParams{WorkspaceID: wsID, ID: run.ID, UnitID: &unit.ID}); err != nil {
		return nil, newError(httpStatusInternal, "set_run_unit", err.Error())
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditUnitCreate, "workspace_unit", unit.ID, run.ID, "",
		map[string]any{
			"unit_id": unit.ID, "run_id": run.ID, "kind": unit.Kind,
			"branch": branch, "path": workdir,
		}); err != nil {
		return nil, err
	}
	return &unit.ID, nil
}

// recycleUnit 把一个 run 的 active 工作副本按结果标态（幂等：已非 active 的不再改）：
// merged（合并）/ abandoned（打回/取消未占用）/ dirty（孤儿，需要人看现场）。
func (s *Service) recycleUnit(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string, sub authz.Subject,
	runID string, unitID *string, status string, auditRunID string) error {
	if unitID == nil || *unitID == "" {
		return nil
	}
	u, err := q.GetWorkspaceUnit(ctx, sqlc.GetWorkspaceUnitParams{WorkspaceID: wsID, ID: *unitID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return newError(httpStatusInternal, "get_unit", err.Error())
	}
	if u.Status != unitStatusActive {
		return nil // 已回收/已回收过：幂等跳过
	}
	updated, err := q.SetWorkspaceUnitStatus(ctx, sqlc.SetWorkspaceUnitStatusParams{
		WorkspaceID: wsID, ID: u.ID, Status: status,
	})
	if err != nil {
		return newError(httpStatusInternal, "recycle_unit", err.Error())
	}
	if _, err := s.appendAudit(ctx, tx, wsID, sub, auditUnitRecycle, "workspace_unit", updated.ID, auditRunID,
		"run="+runID,
		map[string]any{"unit_id": updated.ID, "run_id": runID, "from": u.Status, "to": updated.Status}); err != nil {
		return err
	}
	return nil
}

// recycleUnitForTransition 在状态迁移的事务里响应占用态离开/终态：
// merged→merged、cancelled/failed→abandoned、orphaned→dirty；
// blocked 保留 active（等人答复后续跑复用同一副本）；
// blocked→queued 也保留（答复续跑，同一 attempt）；其余 →queued（打回返工、租约回收）
// 意味着本 attempt 收尾，标 abandoned，下次认领新建干净副本。
func (s *Service) recycleUnitForTransition(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string,
	sub authz.Subject, run sqlc.Run, from, to string) error {
	if run.UnitID == nil {
		return nil
	}
	status := ""
	switch to {
	case domain.RunMerged:
		status = "merged"
	case domain.RunCancelled, domain.RunFailed:
		status = "abandoned"
	case domain.RunQueued:
		if from == domain.RunBlocked {
			return nil
		}
		status = "abandoned"
	case domain.RunOrphaned:
		status = "dirty"
	default:
		return nil
	}
	return s.recycleUnit(ctx, tx, q, wsID, sub, run.ID, run.UnitID, status, run.ID)
}

// RepoTokenSource 解析仓库访问凭据（GitLab token）。生产实现从 secret 表信封解密；
// 未配置时返回空（匿名访问只能读公共仓库）。密钥不落日志、不进事件 payload。
type RepoTokenSource interface {
	RepoToken(ctx context.Context, q *sqlc.Queries, repo sqlc.Repo) (string, error)
}

// SecretRepoTokenSource 从 repo.auth_secret_id → secret（envelope 解密）取 token。
type SecretRepoTokenSource struct {
	Env *crypto.Envelope
}

func (t *SecretRepoTokenSource) RepoToken(ctx context.Context, q *sqlc.Queries, repo sqlc.Repo) (string, error) {
	if repo.AuthSecretID == nil || *repo.AuthSecretID == "" || t.Env == nil {
		return "", nil
	}
	sec, err := q.GetSecretByID(ctx, *repo.AuthSecretID)
	if err != nil {
		return "", err
	}
	if sec.WorkspaceID != repo.WorkspaceID {
		return "", errors.New("secret workspace mismatch")
	}
	pt, err := t.Env.Decrypt(sec.KeyID, sec.Ciphertext)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(pt)), nil
}

// vcsRefFor 构造 VCS 调用定位（base_url 由 clone_url 推导 + 仓库凭据）。
func (s *Service) vcsRefFor(ctx context.Context, q *sqlc.Queries, repo sqlc.Repo) (vcs.RepoRef, error) {
	base, err := vcs.BaseURLFromCloneURL(repo.CloneUrl)
	if err != nil {
		return vcs.RepoRef{}, newError(httpStatusInternal, "repo_clone_url", err.Error())
	}
	ref := vcs.RepoRef{
		HostKind: repo.HostKind, BaseURL: base, ProjectID: repo.ExternalID,
	}
	if s.vcsTokens != nil {
		tok, terr := s.vcsTokens.RepoToken(ctx, q, repo)
		if terr != nil {
			return vcs.RepoRef{}, newError(httpStatusInternal, "repo_token", terr.Error())
		}
		ref.Token = tok
	}
	return ref, nil
}
