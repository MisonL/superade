package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

type createRunReq struct {
	IssueID          string `json:"issue_id"`
	AgentID          string `json:"agent_id"`
	IdempotencyKey   string `json:"idempotency_key"`
	TriggerCommentID string `json:"trigger_comment_id"`
	RuntimeID        string `json:"runtime_id"`
	CIMode           string `json:"ci_mode"`
	Reason           string `json:"reason"`
}

// idempotencyKey 优先取 Idempotency-Key 头（SPEC-P1-03 §0），其次取 body 字段。
func idempotencyKey(r *http.Request, body string) string {
	if h := r.Header.Get("Idempotency-Key"); h != "" {
		return h
	}
	return body
}

func (h *Handler) createRun(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req createRunReq
	if !h.decode(w, r, &req) {
		return
	}
	res, err := h.domain.EnqueueRun(r.Context(), sub, service.EnqueueInput{
		IssueID: req.IssueID, AgentID: req.AgentID,
		IdempotencyKey:   idempotencyKey(r, req.IdempotencyKey),
		TriggerCommentID: req.TriggerCommentID, RuntimeID: req.RuntimeID,
		CIMode: req.CIMode, Reason: req.Reason,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	// 201 = 新入队；200 = 命中 idempotency_key 的重放，不产生新的业务写。
	status := http.StatusCreated
	if res.Replayed {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, h.runView(r.Context(), sub, res.Run))
}

type transitionReq struct {
	To         string       `json:"to"`
	Reason     string       `json:"reason"`
	LeaseEpoch *int64       `json:"lease_epoch"`
	RuntimeID  string       `json:"runtime_id"`
	Retryable  bool         `json:"retryable"`
	Evidence   *evidenceReq `json:"evidence"`
}

type evidenceReq struct {
	HeadSHA  string `json:"head_sha"`
	TestCmd  string `json:"test_cmd"`
	TestExit int    `json:"test_exit"`
	HasTest  bool   `json:"has_test"`
	LogHash  string `json:"log_hash"`
	CIRef    string `json:"ci_ref"`
	// VerifiedBy 只是自称来源，服务端不会据此放行（SPEC-P1-03 §4）。
	VerifiedBy string `json:"verified_by"`
	Summary    string `json:"summary"`
}

func (e *evidenceReq) toInput() *service.EvidenceInput {
	if e == nil {
		return nil
	}
	return &service.EvidenceInput{
		HeadSHA: e.HeadSHA, TestCmd: e.TestCmd, TestExit: e.TestExit, HasTest: e.HasTest,
		LogHash: e.LogHash, CIRef: e.CIRef, ClaimedVerifiedBy: e.VerifiedBy, Summary: e.Summary,
	}
}

func (h *Handler) transitionRun(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req transitionReq
	if !h.decode(w, r, &req) {
		return
	}
	run, err := h.domain.TransitionRun(r.Context(), sub, r.PathValue("id"), service.TransitionInput{
		To: req.To, Reason: req.Reason, LeaseEpoch: req.LeaseEpoch,
		RuntimeID: req.RuntimeID, Retryable: req.Retryable, Evidence: req.Evidence.toInput(),
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, h.runView(r.Context(), sub, run))
}

type claimReq struct {
	RuntimeID  string `json:"runtime_id"`
	TTLSeconds int32  `json:"ttl_seconds"`
}

func (h *Handler) claimRun(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req claimReq
	if !h.decode(w, r, &req) {
		return
	}
	res, err := h.domain.ClaimRun(r.Context(), sub, r.PathValue("id"), req.RuntimeID, req.TTLSeconds)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	v := h.runView(r.Context(), sub, res.Run)
	v.LeaseEpoch = res.Lease.Epoch
	v.LeaseExpiresAt = ts(res.Lease.ExpiresAt)
	httpx.WriteJSON(w, http.StatusOK, v)
}

type renewReq struct {
	Epoch      int64  `json:"epoch"`
	RuntimeID  string `json:"runtime_id"`
	TTLSeconds int32  `json:"ttl_seconds"`
}

func (h *Handler) renewLease(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req renewReq
	if !h.decode(w, r, &req) {
		return
	}
	lease, err := h.domain.RenewLease(r.Context(), sub, r.PathValue("id"), service.RenewLeaseInput{
		Epoch: req.Epoch, RuntimeID: req.RuntimeID, TTLSeconds: req.TTLSeconds,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"run_id": lease.RunID, "lease_epoch": lease.Epoch,
		"expires_at": ts(lease.ExpiresAt),
	})
}

type reviewReq struct {
	Decision        string `json:"decision"`
	Reason          string `json:"reason"`
	ExpectedHeadSHA string `json:"expected_head_sha"`
	// Requirements 是打回时附带的返工要求，进 issue_context 供下一轮 run 继承（MISON-22）。
	Requirements []string `json:"requirements"`
}

func (h *Handler) reviewRun(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	var req reviewReq
	if !h.decode(w, r, &req) {
		return
	}
	run, err := h.domain.ReviewRun(r.Context(), sub, r.PathValue("id"), service.ReviewInput{
		Decision: req.Decision, Reason: req.Reason, ExpectedHeadSHA: req.ExpectedHeadSHA,
		Requirements: req.Requirements,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, h.runView(r.Context(), sub, run))
}

func (h *Handler) cancelRun(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	// cancel 幂等：允许空请求体。
	reason := ""
	if r.ContentLength > 0 {
		var req struct {
			Reason string `json:"reason"`
		}
		if h.decode(w, r, &req) {
			reason = req.Reason
		} else {
			return
		}
	}
	run, err := h.domain.CancelRun(r.Context(), sub, r.PathValue("id"), reason)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, h.runView(r.Context(), sub, run))
}

// interruptRun 打断 run 的当前执行（非终态）：落 interrupted 并下发 run.interrupt。
func (h *Handler) interruptRun(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	reason := ""
	if r.ContentLength > 0 {
		var req struct {
			Reason string `json:"reason"`
		}
		if h.decode(w, r, &req) {
			reason = req.Reason
		} else {
			return
		}
	}
	run, err := h.domain.InterruptRun(r.Context(), sub, r.PathValue("id"), reason)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, h.runView(r.Context(), sub, run))
}

func (h *Handler) getRun(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	run, err := h.domain.GetRun(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, h.runView(r.Context(), sub, run))
}

func (h *Handler) listRuns(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	in := service.ListRunsInput{
		IssueID: queryStr(r, "issue_id"), AgentID: queryStr(r, "agent_id"),
		OnlyActive: queryBool(r, "active"),
		Limit:      queryInt(r, "limit", 50), Offset: queryInt(r, "offset", 0),
	}
	rows, err := h.domain.ListRuns(r.Context(), sub, in)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": runsToViews(r.Context(), h, sub, rows)})
}

func (h *Handler) listIssueRuns(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListRuns(r.Context(), sub, service.ListRunsInput{
		IssueID: r.PathValue("id"),
		Limit:   queryInt(r, "limit", 50), Offset: queryInt(r, "offset", 0),
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": runsToViews(r.Context(), h, sub, rows)})
}

func (h *Handler) recoverExpired(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	res, err := h.domain.RecoverExpiredLeases(r.Context(), sub)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"requeued": res.Requeued, "orphaned": res.Orphaned, "cancelled": res.Cancelled,
	})
}

func (h *Handler) runTranscript(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	if _, err := h.domain.GetRun(r.Context(), sub, r.PathValue("id")); err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	rows, err := h.domain.ListRunEvents(r.Context(), sub, r.PathValue("id"),
		queryInt(r, "limit", 200), queryInt(r, "offset", 0))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]eventView, 0, len(rows))
	for _, x := range rows {
		v := toEvent(x)
		items = append(items, v)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) listReviewDecisions(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	sub := p.Subject()
	rows, err := h.domain.ListReviewDecisions(r.Context(), sub, r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]decisionView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toDecision(x))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

// runView 补齐租约信息与合法后继状态，让调用方（含 UI 的 trigger-preview）
// 不用自己复刻状态机就能知道"下一步能做什么"。
// MISON-47：租约信息只对 run 的归属 agent 外发——非归属 agent 读他人 run
// （公开项目可读是 MISON-14 的既定语义）时不再拿到 lease_epoch/lease_expires_at，
// 列表/详情曾是跨 agent 接管与无限续租他人租约的输入来源。人类 actor 照旧可见。
func (h *Handler) runView(ctx context.Context, sub authz.Subject, run sqlc.Run) runView {
	lease, err := h.domain.LeaseOf(ctx, run.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		lease = sqlc.Lease{}
	}
	showLease := sub.ActorType != string(domain.ActorAgent) || run.AgentID == sub.ActorID
	return toRun(run, lease, showLease)
}

func runsToViews(ctx context.Context, h *Handler, sub authz.Subject, rows []sqlc.Run) []runView {
	items := make([]runView, 0, len(rows))
	for _, x := range rows {
		items = append(items, h.runView(ctx, sub, x))
	}
	return items
}

func nextStates(state string) []string { return domain.NextStates(state) }
