package handler

// MISON-39（ADR-019）：验收门分级的传输层。
//
// 路由单独成文件（与 MISON-14/17/22/32 同一手法），Register 末尾只挂一行，
// h.domain 为空不挂。鉴权走 authz.VerbGateRequest/VerbGateVerdict（Gate 收口
// "谁能发起/下结论"的 actor 类型，"实现方本人 / 被指派 Verifier / 不得自评"的
// 身份判定在服务层收紧，handler 不做二次权限判定）。
//
// 端点：
//   POST /api/v1/prs/{id}/gate/requests     发起第二路评审（实现方或人）
//   POST /api/v1/gate/requests/{id}/verdict Verifier 回写结论
//   GET  /api/v1/prs/{id}/gate              读某 PR 的验收门状态与请求历史

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

func (h *Handler) registerGate(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }
	mux.HandleFunc("POST /api/v1/prs/{id}/gate/requests", guard(authz.VerbGateRequest, "pr", h.gateRequest))
	mux.HandleFunc("POST /api/v1/gate/requests/{id}/verdict", guard(authz.VerbGateVerdict, "gate_request", h.gateVerdict))
	mux.HandleFunc("GET /api/v1/prs/{id}/gate", guard(authz.VerbRead, "pr", h.gateShow))
}

type gateRequestReq struct {
	VerifierAgentID string `json:"verifier_agent_id"`
	Reason          string `json:"reason"`
}

func (h *Handler) gateRequest(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req gateRequestReq
	if !h.decode(w, r, &req) {
		return
	}
	gate, replayed, err := h.domain.RequestGateReview(r.Context(), p.Subject(), r.PathValue("id"), service.GateRequestInput{
		VerifierAgentID: req.VerifierAgentID, Reason: req.Reason,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, toGateRequest(gate))
}

type gateVerdictReq struct {
	Verdict string `json:"verdict"`
	Finding string `json:"finding"`
	Reason  string `json:"reason"`
}

func (h *Handler) gateVerdict(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	var req gateVerdictReq
	if !h.decode(w, r, &req) {
		return
	}
	gate, err := h.domain.RecordGateVerdict(r.Context(), p.Subject(), r.PathValue("id"), service.GateVerdictInput{
		Verdict: req.Verdict, Finding: req.Finding, Reason: req.Reason,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toGateRequest(gate))
}

func (h *Handler) gateShow(w http.ResponseWriter, r *http.Request, _ context.Context, p *identity.Principal) {
	st, err := h.domain.GetGateStatus(r.Context(), p.Subject(), r.PathValue("id"))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	items := make([]gateRequestView, 0, len(st.Requests))
	for _, g := range st.Requests {
		items = append(items, toGateRequest(g))
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"pr_id": st.PRID, "gate_class": st.GateClass, "categories": st.Categories,
		"requests": items,
	})
}

type gateRequestView struct {
	ID              string          `json:"id"`
	PrID            string          `json:"pr_id"`
	RunID           string          `json:"run_id,omitempty"`
	IssueID         string          `json:"issue_id,omitempty"`
	RequesterType   string          `json:"requester_type"`
	RequesterID     string          `json:"requester_id"`
	VerifierAgentID string          `json:"verifier_agent_id"`
	HeadSHA         string          `json:"head_sha"`
	Categories      json.RawMessage `json:"categories,omitempty"`
	State           string          `json:"state"`
	Finding         string          `json:"finding,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	RequestedAt     *string         `json:"requested_at"`
	DecidedAt       *string         `json:"decided_at,omitempty"`
	DowngradedAt    *string         `json:"downgraded_at,omitempty"`
	ReworkIssueID   string          `json:"rework_issue_id,omitempty"`
}

func toGateRequest(g sqlc.GateReviewRequest) gateRequestView {
	return gateRequestView{
		ID: g.ID, PrID: g.PrID, RunID: g.RunID, IssueID: g.IssueID,
		RequesterType: g.RequesterType, RequesterID: g.RequesterID,
		VerifierAgentID: g.VerifierAgentID, HeadSHA: g.HeadSha,
		Categories: json.RawMessage(g.Categories), State: g.State,
		Finding: nz(g.Finding), Reason: g.Reason,
		RequestedAt: ts(g.RequestedAt),
		DecidedAt:   tsp(g.DecidedAt), DowngradedAt: tsp(g.DowngradedAt),
		ReworkIssueID: nz(g.ReworkIssueID),
	}
}
