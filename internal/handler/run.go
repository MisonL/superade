package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/domain"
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

func (s *Server) createRun(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req createRunReq
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.svc.EnqueueRun(r.Context(), sub, service.EnqueueInput{
		IssueID: req.IssueID, AgentID: req.AgentID,
		IdempotencyKey:   idempotencyKey(r, req.IdempotencyKey),
		TriggerCommentID: req.TriggerCommentID, RuntimeID: req.RuntimeID,
		CIMode: req.CIMode, Reason: req.Reason,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// 201 = 新入队；200 = 命中 idempotency_key 的重放，不产生新的业务写。
	status := http.StatusCreated
	if res.Replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, s.runView(r.Context(), res.Run))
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

func (s *Server) transitionRun(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req transitionReq
	if !decodeJSON(w, r, &req) {
		return
	}
	run, err := s.svc.TransitionRun(r.Context(), sub, urlParam(r, "id"), service.TransitionInput{
		To: req.To, Reason: req.Reason, LeaseEpoch: req.LeaseEpoch,
		RuntimeID: req.RuntimeID, Retryable: req.Retryable, Evidence: req.Evidence.toInput(),
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runView(r.Context(), run))
}

type claimReq struct {
	RuntimeID  string `json:"runtime_id"`
	TTLSeconds int32  `json:"ttl_seconds"`
}

func (s *Server) claimRun(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req claimReq
	if !decodeJSON(w, r, &req) {
		return
	}
	res, err := s.svc.ClaimRun(r.Context(), sub, urlParam(r, "id"), req.RuntimeID, req.TTLSeconds)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v := s.runView(r.Context(), res.Run)
	v.LeaseEpoch = res.Lease.Epoch
	v.LeaseExpiresAt = ts(res.Lease.ExpiresAt)
	writeJSON(w, http.StatusOK, v)
}

type renewReq struct {
	Epoch      int64  `json:"epoch"`
	RuntimeID  string `json:"runtime_id"`
	TTLSeconds int32  `json:"ttl_seconds"`
}

func (s *Server) renewLease(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req renewReq
	if !decodeJSON(w, r, &req) {
		return
	}
	lease, err := s.svc.RenewLease(r.Context(), sub, urlParam(r, "id"), service.RenewLeaseInput{
		Epoch: req.Epoch, RuntimeID: req.RuntimeID, TTLSeconds: req.TTLSeconds,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"run_id": lease.RunID, "lease_epoch": lease.Epoch,
		"expires_at": ts(lease.ExpiresAt),
	})
}

type reviewReq struct {
	Decision        string `json:"decision"`
	Reason          string `json:"reason"`
	ExpectedHeadSHA string `json:"expected_head_sha"`
}

func (s *Server) reviewRun(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req reviewReq
	if !decodeJSON(w, r, &req) {
		return
	}
	run, err := s.svc.ReviewRun(r.Context(), sub, urlParam(r, "id"), service.ReviewInput{
		Decision: req.Decision, Reason: req.Reason, ExpectedHeadSHA: req.ExpectedHeadSHA,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runView(r.Context(), run))
}

func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	// cancel 幂等：允许空请求体。
	reason := ""
	if r.ContentLength > 0 {
		var req struct {
			Reason string `json:"reason"`
		}
		if decodeJSON(w, r, &req) {
			reason = req.Reason
		} else {
			return
		}
	}
	run, err := s.svc.CancelRun(r.Context(), sub, urlParam(r, "id"), reason)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runView(r.Context(), run))
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	run, err := s.svc.GetRun(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runView(r.Context(), run))
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	in := service.ListRunsInput{
		IssueID: queryStr(r, "issue_id"), AgentID: queryStr(r, "agent_id"),
		OnlyActive: queryBool(r, "active"),
		Limit:      queryInt(r, "limit", 50), Offset: queryInt(r, "offset", 0),
	}
	rows, err := s.svc.ListRuns(r.Context(), sub, in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": runsToViews(r.Context(), s, rows)})
}

func (s *Server) listIssueRuns(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	rows, err := s.svc.ListRuns(r.Context(), sub, service.ListRunsInput{
		IssueID: urlParam(r, "id"),
		Limit:   queryInt(r, "limit", 50), Offset: queryInt(r, "offset", 0),
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": runsToViews(r.Context(), s, rows)})
}

func (s *Server) recoverExpired(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	res, err := s.svc.RecoverExpiredLeases(r.Context(), sub)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requeued": res.Requeued, "orphaned": res.Orphaned, "cancelled": res.Cancelled,
	})
}

func (s *Server) runTranscript(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	if _, err := s.svc.GetRun(r.Context(), sub, urlParam(r, "id")); err != nil {
		s.fail(w, r, err)
		return
	}
	rows, err := s.svc.ListRunEvents(r.Context(), sub, urlParam(r, "id"),
		queryInt(r, "limit", 200), queryInt(r, "offset", 0))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := make([]eventView, 0, len(rows))
	for _, x := range rows {
		v := toEvent(x)
		items = append(items, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) listReviewDecisions(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	rows, err := s.svc.ListReviewDecisions(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := make([]decisionView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toDecision(x))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// runView 补齐租约信息与合法后继状态，让调用方（含 UI 的 trigger-preview）
// 不用自己复刻状态机就能知道"下一步能做什么"。
func (s *Server) runView(ctx context.Context, run sqlc.Run) runView {
	lease, err := s.svc.LeaseOf(ctx, run.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		lease = sqlc.Lease{}
	}
	return toRun(run, lease)
}

func runsToViews(ctx context.Context, s *Server, rows []sqlc.Run) []runView {
	items := make([]runView, 0, len(rows))
	for _, x := range rows {
		items = append(items, s.runView(ctx, x))
	}
	return items
}

func nextStates(state string) []string { return domain.NextStates(state) }
