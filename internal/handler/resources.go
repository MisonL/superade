package handler

import (
	"net/http"

	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store/sqlc"
)

// --- workspace ---

type createWorkspaceReq struct {
	Slug        string         `json:"slug"`
	DisplayName string         `json:"display_name"`
	Settings    map[string]any `json:"settings"`
}

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req createWorkspaceReq
	if !decodeJSON(w, r, &req) {
		return
	}
	ws, err := s.svc.CreateWorkspace(r.Context(), sub, service.CreateWorkspaceInput{
		Slug: req.Slug, DisplayName: req.DisplayName, Settings: req.Settings,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toWorkspace(ws))
}

func (s *Server) getWorkspace(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	ws, err := s.svc.GetWorkspace(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspace(ws))
}

func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	rows, err := s.svc.ListWorkspaces(r.Context(), sub, queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := make([]workspaceView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toWorkspace(x))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type updateWorkspaceReq struct {
	DisplayName *string        `json:"display_name"`
	Settings    map[string]any `json:"settings"`
}

func (s *Server) updateWorkspace(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	// 路径 id 与作用域必须一致：避免拿 A 的身份改 B。
	id := urlParam(r, "id")
	if id != "" && id != sub.WorkspaceID {
		s.fail(w, r, service.NewForbidden("cross_workspace", "只能操作自己作用域内的 workspace"))
		return
	}
	var req updateWorkspaceReq
	if !decodeJSON(w, r, &req) {
		return
	}
	ws, err := s.svc.UpdateWorkspace(r.Context(), sub, service.UpdateWorkspaceInput{
		DisplayName: req.DisplayName, Settings: req.Settings,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspace(ws))
}

func (s *Server) deleteWorkspace(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	id := urlParam(r, "id")
	if id != "" && id != sub.WorkspaceID {
		s.fail(w, r, service.NewForbidden("cross_workspace", "只能操作自己作用域内的 workspace"))
		return
	}
	ws, err := s.svc.DeleteWorkspace(r.Context(), sub)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWorkspace(ws))
}

func (s *Server) listIssueStatuses(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	rows, err := s.svc.ListIssueStatuses(r.Context(), sub)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := make([]statusView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toStatus(x))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// --- project ---

type projectReq struct {
	Name       string  `json:"name"`
	Slug       string  `json:"slug"`
	Visibility *string `json:"visibility"`
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req projectReq
	if !decodeJSON(w, r, &req) {
		return
	}
	p, err := s.svc.CreateProject(r.Context(), sub, req.Name, req.Slug, dereq(req.Visibility))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, toProject(p))
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	p, err := s.svc.GetProject(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toProject(p))
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	rows, err := s.svc.ListProjects(r.Context(), sub, queryInt(r, "limit", 50), queryInt(r, "offset", 0))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := make([]projectView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toProject(x))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	var req projectReq
	if !decodeJSON(w, r, &req) {
		return
	}
	p, err := s.svc.UpdateProject(r.Context(), sub, urlParam(r, "id"),
		nameOrEmpty(req.Name), req.Visibility)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toProject(p))
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	sub, ok := s.subject(w, r)
	if !ok {
		return
	}
	p, err := s.svc.DeleteProject(r.Context(), sub, urlParam(r, "id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toProject(p))
}

func dereq(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// nameOrEmpty 把空串翻译成"不改"（service 侧 nil 才跳过）。
func nameOrEmpty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func rowsToIssues(rows []sqlc.Issue) []issueView {
	items := make([]issueView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toIssue(x))
	}
	return items
}

func rowsToProjects(rows []sqlc.Project) []projectView {
	items := make([]projectView, 0, len(rows))
	for _, x := range rows {
		items = append(items, toProject(x))
	}
	return items
}
