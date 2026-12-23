package handler

import (
	"net/http"

	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

type issueReq struct {
	ProjectID    string `json:"project_id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Status       string `json:"status"`
	Priority     string `json:"priority"`
	Acceptance   string `json:"acceptance"`
	CIMode       string `json:"ci_mode"`
	AssigneeType string `json:"assignee_type"`
	AssigneeID   string `json:"assignee_id"`
	Source       string `json:"source"`
}

func (s *Server) createIssue(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req issueReq
	if !decodeJSON(w, r, &req) {
		return
	}
	iss, err := s.svc.CreateIssue(r.Context(), sub, service.CreateIssueInput{
		ProjectID: req.ProjectID, Title: req.Title, Description: req.Description,
		Status: req.Status, Priority: req.Priority, Acceptance: req.Acceptance,
		CIMode: req.CIMode, Source: req.Source,
		Assignee: service.AssigneeInput{Type: req.AssigneeType, ID: req.AssigneeID},
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toIssue(iss))
}

func (s *Server) getIssue(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	iss, err := s.svc.GetIssue(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toIssue(iss))
}

func (s *Server) listIssues(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	rows, err := s.svc.ListIssues(r.Context(), sub,
		queryStr(r, "project_id"), queryStr(r, "status"), queryStr(r, "assignee_id"),
		queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": rowsToIssues(rows)})
}

func (s *Server) updateIssue(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req issueReq
	if !decodeJSON(w, r, &req) {
		return
	}
	iss, err := s.svc.UpdateIssue(r.Context(), sub, urlParam(r, "id"), service.CreateIssueInput{
		ProjectID: req.ProjectID, Title: req.Title, Description: req.Description,
		Priority: req.Priority, Acceptance: req.Acceptance, CIMode: req.CIMode,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toIssue(iss))
}

func (s *Server) deleteIssue(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	iss, err := s.svc.DeleteIssue(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toIssue(iss))
}

type statusReq struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func (s *Server) setIssueStatus(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req statusReq
	if !decodeJSON(w, r, &req) {
		return
	}
	iss, err := s.svc.SetIssueStatus(r.Context(), sub, urlParam(r, "id"), req.Status, req.Reason)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toIssue(iss))
}

type assignReq struct {
	AssigneeType string `json:"assignee_type"`
	AssigneeID   string `json:"assignee_id"`
	Reason       string `json:"reason"`
}

func (s *Server) assignIssue(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req assignReq
	if !decodeJSON(w, r, &req) {
		return
	}
	iss, err := s.svc.AssignIssue(r.Context(), sub, urlParam(r, "id"),
		service.AssigneeInput{Type: req.AssigneeType, ID: req.AssigneeID}, req.Reason)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toIssue(iss))
}

// --- comment + trigger_outcome ---

type mentionReq struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type commentReq struct {
	Content    string       `json:"content"`
	ParentID   string       `json:"parent_id"`
	Intent     string       `json:"intent"`
	Mentions   []mentionReq `json:"mentions"`
	SteerRunID string       `json:"steer_run_id"`
	Reason     string       `json:"reason"`
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req commentReq
	if !decodeJSON(w, r, &req) {
		return
	}
	in := service.CreateCommentInput{
		IssueID: urlParam(r, "id"), Content: req.Content, ParentID: req.ParentID,
		Intent: req.Intent, SteerRunID: req.SteerRunID, Reason: req.Reason,
	}
	for _, m := range req.Mentions {
		in.Mentions = append(in.Mentions, service.MentionInput{Kind: m.Kind, ID: m.ID})
	}
	res, err := s.svc.CreateComment(r.Context(), sub, in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, commentResultView{
		Comment:  toComment(res.Comment),
		Runs:     runsToViews(r.Context(), s, res.Runs),
		Outcomes: outcomesToViews(res.Outcomes),
	})
}

type commentResultView struct {
	Comment  commentView   `json:"comment"`
	Runs     []runView     `json:"runs,omitempty"`
	Outcomes []outcomeView `json:"trigger_outcomes,omitempty"`
}

func (s *Server) listComments(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	rows, err := s.svc.ListComments(r.Context(), sub, urlParam(r, "id"),
		queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := make([]commentView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toComment(x))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) getComment(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	cm, err := s.svc.GetComment(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toComment(cm))
}

func (s *Server) updateComment(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req commentReq
	if !decodeJSON(w, r, &req) {
		return
	}
	cm, err := s.svc.UpdateComment(r.Context(), sub, urlParam(r, "id"), req.Content)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toComment(cm))
}

func (s *Server) deleteComment(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	cm, err := s.svc.DeleteComment(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toComment(cm))
}

func (s *Server) listTriggerOutcomes(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	rows, err := s.svc.ListTriggerOutcomesByComment(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": outcomesToViews(rows)})
}

func outcomesToViews(rows []sqlc.TriggerOutcome) []outcomeView {
	items := make([]outcomeView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toOutcome(x))
	}
	return items
}
