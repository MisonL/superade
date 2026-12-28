package service

// MISON-43：daemon WS pr.created 的服务端落点 + 关键路径评审请求的自动接线。
//
// 口径：
//   - daemon 在 push 分支并开出 PR 后上报帧；服务端把 PR 身份写进生命周期
//     （pr_ref.source='daemon'），与 run.done 的证据核验串成一条链——ci_mode=ci 的
//     核验本来就以"已登记 PR 的 tip == 证据 head_sha 且该 SHA CI 绿"为准，PR 不再
//     只靠 agent 事后 REST 自登记，链路从 daemon 数据面闭环。
//   - 帧载荷只有来历与身份（协议层就没有 merged/CI 字段的位置）；PR 的 CI 结论、
//     是否合并、是否冲突一律由服务端读回（prsync.go），daemon/agent 自述不作证据。
//   - 幂等：(run_id, seq, 'daemon') 主键占流内去重位，重放不重复登记；登记核心按
//     (repo, number) 幂等；评审请求按 pending+head 幂等（gate_request_pending_once
//     唯一索引兜底）——同一 PR 重放上报不重复建行、不重复触发评审请求。
//   - ADR-019：关键路径（critical|unknown）PR 落库即触发对 Verifier 的评审请求；
//     pr.created 早于 run.done 是正常时序，此时置 gate_request_due，run 进 review
//     的事务里补发（第二路评审的对象是"带证据的产出"，这条边界继承 MISON-39）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

// runEventGateDeferred 是"评审请求补发被业务拒绝"的服务端留痕事件 kind：
// gate_request_due 保留、原因进 payload，回放与 run.detail 都看得见，不静默。
const runEventGateDeferred = "gate_request_deferred"

// prReportKind 是 daemon 上报在转录流里占位去重的事件 kind（进回放时间线）。
const prReportKind = "pr_create"

const gateReasonDaemonPR = "daemon 上报 pr.created，关键路径自动发起（MISON-43/ADR-019）"

// DaemonPRInput 是 pr.created 帧的落点入参（字段与 protocol.PRCreateMsg 同构）。
type DaemonPRInput struct {
	RunID    string
	Epoch    int64
	Seq      int64
	Provider string
	Repo     string // repo.id 或托管侧仓库路径（如 group/project）
	Number   int64
	URL      string
	HeadSHA  string
	BaseSHA  string
	Title    string
}

// DaemonPRResult 是给 daemon 的 ack 明细（protocol.PRCreatedAckData 的服务端源）。
type DaemonPRResult struct {
	PRID     string
	Number   int64
	URL      string
	Replayed bool
	// GateNote：requested | replayed | deferred[:code] | not_required。
	// deferred 表示 run 还没进 review（或补发被业务拒绝），标记挂在库里等补发。
	GateNote  string
	GateClass string
}

// DaemonPRCreated 处理 daemon 的 pr.created 上行：归属核验 + 租约围栏 + 流内 seq
// 去重 + 共享登记核心（与 POST /runs/{id}/pr 同一颗，幂等/分级/head 作废口径不漂移），
// 再按 ADR-019 接评审请求。业务拒绝（pr_taken / invalid_* 等）以 *Error 返回，
// handler 层映射成 nack；500 类同样返回，daemon 侧按失败处理但不会死循环重试。
func (s *Service) DaemonPRCreated(ctx context.Context, sub authz.Subject, in DaemonPRInput) (DaemonPRResult, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return DaemonPRResult{}, err
	}
	if in.Seq <= 0 {
		return DaemonPRResult{}, errInvalid("seq_required", "pr.created 必须携带正数流序号 seq")
	}
	rawURL := strings.TrimSpace(in.URL)
	if !validPRHTTPURL(rawURL) {
		return DaemonPRResult{}, errInvalid("url_invalid", "pr.created 的 url 必须是 http(s) 绝对地址")
	}
	head := strings.ToLower(strings.TrimSpace(in.HeadSHA))
	if !validSHALike(head) {
		return DaemonPRResult{}, errInvalid("head_sha_invalid", "pr.created 的 head_sha 必须是 7~64 位十六进制")
	}
	var out DaemonPRResult
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		run, err := q.GetRunForUpdate(ctx, sqlc.GetRunForUpdateParams{WorkspaceID: wsID, ID: in.RunID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("run", in.RunID)
			}
			return newError(httpStatusInternal, "get_run", err.Error())
		}
		if err := requireAgentOwnsRun(sub, run); err != nil {
			return err
		}
		// 已进 review / 终态后的重放（首达 ack 丢失、daemon 重连补发）：已登记就按
		// 幂等回放返回，不再改生命周期行——晚到的帧不得翻动已定态的记录。
		if run.State == domain.RunReview || domain.Terminal(run.State) {
			pr, ok := s.findReportedPRTx(ctx, q, wsID, run.ID, rawURL)
			if ok {
				out = DaemonPRResult{
					PRID: pr.ID, Number: pr.Number, URL: pr.Url, Replayed: true,
					GateClass: gateClassOrDefault(pr.GateClass), GateNote: gateNoteFor(pr, run.State),
				}
				return nil
			}
			return errConflict("run_terminal", "run 已离开占用态，daemon 不再新登记 PR（请走 POST /runs/{id}/pr 由实现方补登记）").
				withDetails("state", run.State, "run_id", run.ID)
		}
		if !domain.WindingDown(run.State) {
			return errConflict("run_not_occupied", "run 不在占用态，拒绝上报 PR").
				withDetails("run_id", run.ID, "state", run.State)
		}
		// 围栏口径与 WS 数据面其余上行同源（MISON-47）：epoch + 持有者身份，帧不带 runtime_id 传空。
		if err := s.fence(ctx, tx, sub, run, &in.Epoch, ""); err != nil {
			return err
		}
		reportPayload, _ := json.Marshal(map[string]any{
			"provider": in.Provider, "repo": in.Repo, "number": in.Number,
			"url": rawURL, "head_sha": head, "base_sha": strings.TrimSpace(in.BaseSHA),
			"title": in.Title,
		})
		if _, ierr := q.InsertDaemonRunEvent(ctx, sqlc.InsertDaemonRunEventParams{
			RunID: run.ID, Seq: in.Seq, Kind: prReportKind, Payload: reportPayload, Attempt: run.Attempt,
		}); ierr != nil {
			if errors.Is(ierr, pgx.ErrNoRows) {
				// 断线重放：首达的业务写已随其事务提交，回放既有行即可，
				// 绝不二次登记/二次触发评审请求（验收口径"重放幂等"）。
				pr, ok := s.findReportedPRTx(ctx, q, wsID, run.ID, rawURL)
				if !ok {
					return newError(httpStatusInternal, "pr_row_missing",
						"pr.created 重放命中流占位但找不到对应生命周期行")
				}
				out = DaemonPRResult{
					PRID: pr.ID, Number: pr.Number, URL: pr.Url, Replayed: true,
					GateClass: gateClassOrDefault(pr.GateClass), GateNote: gateNoteFor(pr, run.State),
				}
				return nil
			}
			return newError(httpStatusInternal, "insert_pr_event", ierr.Error())
		}
		var numPtr *int64
		if in.Number > 0 {
			n := in.Number
			numPtr = &n
		}
		repoID, err := s.resolveReportedRepo(ctx, q, wsID, in, rawURL)
		if err != nil {
			return err
		}
		pr, coreReplayed, rerr := s.registerPRCoreTx(ctx, tx, q, wsID, sub, run, PRInput{
			URL: rawURL, HeadSHA: head, BaseSHA: strings.TrimSpace(in.BaseSHA),
			Number: numPtr, RepoID: repoID, Title: in.Title,
			Reason: "daemon pr.created", Source: "daemon",
		}, "daemon")
		if rerr != nil {
			return rerr
		}
		gateNote, gerr := s.wireGateRequestForPRTx(ctx, tx, q, wsID, sub, run, pr, coreReplayed)
		if gerr != nil {
			return gerr // 接线系统故障反滚整帧：登记与 ADR-019 接线同成同败
		}
		if !coreReplayed && pr.RunID != nil {
			// 首达给 issue 留一条来历痕：人在 issue 上直接看到"daemon 上报了哪条 PR、
			// 挂在哪个 run"，不用翻审计。重放不重复刷评论。
			trace := fmt.Sprintf(
				"daemon 上报产出 PR !%d（head %s，来源 %s）：已写入 run %s 的 PR 生命周期；"+
					"CI 结论与合并/冲突状态由服务端读回回流，daemon 自述不作证据。",
				pr.Number, shortSHA(pr.HeadSha), reportOrigin(in), run.ID)
			if err := s.gateCommentTx(ctx, tx, q, wsID, sub, run.IssueID, trace); err != nil {
				return err
			}
		}
		out = DaemonPRResult{
			PRID: pr.ID, Number: pr.Number, URL: pr.Url, Replayed: coreReplayed,
			GateClass: gateClassOrDefault(pr.GateClass), GateNote: gateNote,
		}
		return nil
	})
	if err != nil {
		return DaemonPRResult{}, err
	}
	return out, nil
}

// wireGateRequestForPRTx 按 ADR-019 接线评审请求。返回给 ack 的结果标签：
//   - standard：not_required（清掉可能的旧标记）；
//   - critical/unknown 且 run 已在 review：立即发请求（requested/replayed）；
//   - 其余：置 gate_request_due，run 进 review 的事务里补发（deferred）。
//
// 业务拒绝（Verifier 未配置等）保留 due 标记并在标签里带原因码，登记不回滚；
// 500 类以 error 返回，由调用方反滚整帧——不能出现"PR 登记了、关键路径接线
// 半截失败还回 ack"的静默中间态。
// wireGateRequestForPRTx 按 ADR-019 接线评审请求。返回给 ack 的结果标签：
//   - standard：not_required（清掉可能的旧标记）；
//   - critical/unknown：置 gate_request_due——WS 路径的 run 必在占用态（进 review
//     的晚到帧在入口就被拒），第二路评审绑定"带证据的产出"，所以请求在 run 进
//     review 的事务里由 fireDueGateRequestsTx 补发。
func (s *Service) wireGateRequestForPRTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string,
	sub authz.Subject, run sqlc.Run, pr sqlc.PrRef, coreReplayed bool,
) (string, error) {
	setDue := func(v bool) error {
		if err := q.SetPRRefGateDue(ctx, sqlc.SetPRRefGateDueParams{
			WorkspaceID: wsID, ID: pr.ID, GateRequestDue: v,
		}); err != nil {
			return newError(httpStatusInternal, "set_gate_due", err.Error())
		}
		return nil
	}
	if gateClassOrDefault(pr.GateClass) == domain.GateClassStandard {
		if pr.GateRequestDue {
			if err := setDue(false); err != nil {
				return "", err
			}
		}
		return "not_required", nil
	}
	if !pr.GateRequestDue {
		if err := setDue(true); err != nil {
			return "", err
		}
	}
	return "deferred", nil
}

// fireDueGateRequestsTx 在 run 进 review 的事务里补发 pr.created 标记过的关键路径
// 评审请求（MISON-43；SPEC-P1-03 §2 的"落库即触发"在时序上的另一半：第二路评审
// 绑定带证据的产出，pr.created 早于 run.done 时由这里兑现）。
// 业务拒绝不阻断进 review——留痕 + 保留标记；500 类随迁移反滚。
func (s *Service) fireDueGateRequestsTx(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, wsID string,
	sub authz.Subject, run sqlc.Run,
) error {
	rows, err := q.ListGateDuePRRefsByRun(ctx, sqlc.ListGateDuePRRefsByRunParams{
		WorkspaceID: wsID, RunID: &run.ID,
	})
	if err != nil {
		return newError(httpStatusInternal, "list_gate_due", err.Error())
	}
	for _, pr := range rows {
		if pr.Merged {
			if err := q.SetPRRefGateDue(ctx, sqlc.SetPRRefGateDueParams{
				WorkspaceID: wsID, ID: pr.ID, GateRequestDue: false,
			}); err != nil {
				return newError(httpStatusInternal, "clear_gate_due", err.Error())
			}
			continue
		}
		_, _, gerr := s.requestGateReviewTx(ctx, tx, q, wsID, sub, pr.ID,
			GateRequestInput{Reason: gateReasonDaemonPR})
		if gerr == nil {
			if err := q.SetPRRefGateDue(ctx, sqlc.SetPRRefGateDueParams{
				WorkspaceID: wsID, ID: pr.ID, GateRequestDue: false,
			}); err != nil {
				return newError(httpStatusInternal, "clear_gate_due", err.Error())
			}
			continue
		}
		var se *Error
		if errors.As(gerr, &se) && se.Status < httpStatusInternal {
			// 业务拒绝（如 Verifier 未配置）：请求没发成必须看得见——服务端事件 +
			// 保留 due 标记（下一次进 review / head 更新会重试；合并门仍 fail closed
			// 报 gate_verdict_missing）。
			if aerr := s.appendServerEventTx(ctx, q, run.ID, runEventGateDeferred, map[string]any{
				"pr_id": pr.ID, "pr_number": pr.Number, "code": se.Code,
			}); aerr != nil {
				return aerr
			}
			continue
		}
		return gerr
	}
	return nil
}

// resolveReportedRepo 把 daemon 上报的 repo 字段解析成内部 repo.id：
// 先按 id 命中，再按 (provider|URL 推断的 host_kind, 上报路径) 命中外部标识；
// 都不中就返回空串走核心既有解析（项目绑定 → URL 推导）。上报原文已随
// run 事件行留痕，不存在"静默丢字段"。
func (s *Service) resolveReportedRepo(ctx context.Context, q *sqlc.Queries, wsID string,
	in DaemonPRInput, rawURL string,
) (string, error) {
	id := strings.TrimSpace(in.Repo)
	if id == "" {
		return "", nil
	}
	if _, err := q.GetRepo(ctx, sqlc.GetRepoParams{WorkspaceID: wsID, ID: id}); err == nil {
		return id, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", newError(httpStatusInternal, "get_repo", err.Error())
	}
	kind := strings.TrimSpace(in.Provider)
	if !validHostKind(kind) {
		kind = inferHostKindFromURL(rawURL)
	}
	path := strings.Trim(strings.TrimSpace(id), "/")
	if ext, err := q.GetRepoByExternal(ctx, sqlc.GetRepoByExternalParams{
		WorkspaceID: wsID, HostKind: kind, ExternalID: path,
	}); err == nil {
		return ext.ID, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", newError(httpStatusInternal, "get_repo_external", err.Error())
	}
	if derived := repoExternalIDFromURL(rawURL); derived != "" && derived != path {
		if ext, err := q.GetRepoByExternal(ctx, sqlc.GetRepoByExternalParams{
			WorkspaceID: wsID, HostKind: kind, ExternalID: derived,
		}); err == nil {
			return ext.ID, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return "", newError(httpStatusInternal, "get_repo_external", err.Error())
		}
	}
	return "", nil
}

// findReportedPRTx 在重放路径上找回既有行：优先 (repo, number) 精确（与登记核心的
// 幂等键同源——URL 被改写、编号未变时仍回放同一行），再按 URL 兜底（URL 命中即同
// 一条托管 PR）。
func (s *Service) findReportedPRTx(ctx context.Context, q *sqlc.Queries, wsID, runID, rawURL string) (sqlc.PrRef, bool) {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		if kind := inferHostKindFromURL(rawURL); validHostKind(kind) {
			if ext := repoExternalIDFromURL(rawURL); ext != "" {
				if repo, rerr := q.GetRepoByExternal(ctx, sqlc.GetRepoByExternalParams{
					WorkspaceID: wsID, HostKind: kind, ExternalID: ext,
				}); rerr == nil {
					if n := trailingNumber(rawURL); n > 0 {
						if pr, perr := q.GetPRRefByRepoNumber(ctx, sqlc.GetPRRefByRepoNumberParams{
							WorkspaceID: wsID, RepoID: repo.ID, Number: n,
						}); perr == nil && pr.RunID != nil && *pr.RunID == runID {
							return pr, true
						}
					}
				}
			}
		}
	}
	rows, err := q.ListPRRefsByRun(ctx, sqlc.ListPRRefsByRunParams{WorkspaceID: wsID, RunID: &runID})
	if err != nil {
		return sqlc.PrRef{}, false
	}
	for _, pr := range rows {
		if pr.Url == rawURL {
			return pr, true
		}
	}
	return sqlc.PrRef{}, false
}

// gateNoteFor 给重放 ack 标评审接线状态（只读判定，不补发）。
func gateNoteFor(pr sqlc.PrRef, runState string) string {
	if gateClassOrDefault(pr.GateClass) == domain.GateClassStandard {
		return "not_required"
	}
	if pr.GateRequestDue || runState != domain.RunReview {
		return "deferred"
	}
	return "requested"
}

func reportOrigin(in DaemonPRInput) string {
	// 留痕正文只放行白名单托管名（AGENTS §7：agent 产出也按外部输入处置）。
	// P3-a：原样透传会把上报帧里任意 provider 字符串直接渲染给所有看 issue 的人。
	// 判不出就写"未知"，不展示原值。
	if p := strings.ToLower(strings.TrimSpace(in.Provider)); validHostKind(p) {
		return p
	}
	if k := inferHostKindFromURL(in.URL); validHostKind(k) {
		return k
	}
	return "未知"
}

func validPRHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

func validSHALike(v string) bool {
	if len(v) < 7 || len(v) > 64 {
		return false
	}
	for _, c := range v {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
