// Package handler 是 REST 传输层（SPEC-P1-04 §3 的 internal/handler）：
// 只做参数解析、身份作用域注入、以及把 service 的领域错误映射成
// SPEC-P1-03 §0 约定的 {"error":{code,message,details}} 契约。
// 业务规则与状态机一律在 service/domain，这里不重复实现。
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/tenancy"
)

// maxBodyBytes 限制单次写入的请求体，避免被超大 JSON 打穿。
const maxBodyBytes = 1 << 20 // 1 MiB

// Resolver 把 HTTP 请求解析成 authz.Subject。
// 身份本身属 MISON-9（M4-C），本 issue 只定义接缝。
type Resolver interface {
	Subject(r *http.Request) (authz.Subject, error)
}

// Server 持有依赖并装配路由。
type Server struct {
	svc      *service.Service
	resolver Resolver
}

// New 构造 handler。resolver 为 nil 时 /api/v1 一律 401：
// 宁可不服务，也不要在没有身份模型的情况下假装已鉴权。
func New(svc *service.Service, resolver Resolver) *Server {
	return &Server{svc: svc, resolver: resolver}
}

// Routes 返回挂好 /api/v1 的 router。
func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(recoverMiddleware)
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(s.authenticate)

		// 建空间是作用域的根：唯一不带 workspace 头的写。
		r.Post("/workspaces", s.createWorkspace)

		// 其余一律要求显式作用域，避免"忘了带头"退化成跨租户读。
		r.Group(func(r chi.Router) {
			r.Use(s.requireScope)

			r.Get("/workspaces", s.listWorkspaces)
			r.Get("/workspaces/{id}", s.getWorkspace)
			r.Patch("/workspaces/{id}", s.updateWorkspace)
			r.Delete("/workspaces/{id}", s.deleteWorkspace)

			r.Get("/issue-statuses", s.listIssueStatuses)

			r.Post("/projects", s.createProject)
			r.Get("/projects", s.listProjects)
			r.Get("/projects/{id}", s.getProject)
			r.Patch("/projects/{id}", s.updateProject)
			r.Delete("/projects/{id}", s.deleteProject)

			r.Post("/issues", s.createIssue)
			r.Get("/issues", s.listIssues)
			r.Get("/issues/{id}", s.getIssue)
			r.Patch("/issues/{id}", s.updateIssue)
			r.Delete("/issues/{id}", s.deleteIssue)
			r.Post("/issues/{id}/status", s.setIssueStatus)
			r.Post("/issues/{id}/assign", s.assignIssue)
			r.Get("/issues/{id}/comments", s.listComments)
			r.Post("/issues/{id}/comments", s.createComment)
			r.Get("/issues/{id}/runs", s.listIssueRuns)

			r.Get("/comments/{id}", s.getComment)
			r.Patch("/comments/{id}", s.updateComment)
			r.Delete("/comments/{id}", s.deleteComment)
			r.Get("/comments/{id}/trigger-outcomes", s.listTriggerOutcomes)

			r.Post("/runs", s.createRun)
			r.Get("/runs", s.listRuns)
			r.Post("/runs/recover-expired", s.recoverExpired)
			r.Get("/runs/{id}", s.getRun)
			r.Post("/runs/{id}/claim", s.claimRun)
			r.Post("/runs/{id}/transitions", s.transitionRun)
			r.Post("/runs/{id}/lease/renew", s.renewLease)
			r.Post("/runs/{id}/review", s.reviewRun)
			r.Post("/runs/{id}/cancel", s.cancelRun)
			r.Get("/runs/{id}/transcript", s.runTranscript)
			r.Get("/runs/{id}/review-decisions", s.listReviewDecisions)
		})
	})
	return r
}

// requireScope 拦住"有身份但没作用域"的请求。缺头按 401 处理（不是 400）：
// 调用方需要改的是鉴权上下文，不是请求体。
func (s *Server) requireScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sub, ok := s.subject(w, r)
		if !ok {
			return
		}
		if sub.WorkspaceID == "" {
			writeError(w, r, service.NewUnauthenticated("missing_scope",
				"缺少 "+headerWorkspace+"（该端点必须在某个 workspace 作用域内调用）"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authenticate 解析身份，并把 workspace 作用域写入 context（tenancy 兜底）。
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.resolver == nil {
			writeError(w, r, service.NewUnauthenticated("identity_not_configured",
				"未配置身份解析（MISON-9 的 JWT resolver 尚未接入）"))
			return
		}
		sub, err := s.resolver.Subject(r)
		if err != nil {
			writeError(w, r, service.AsError(err))
			return
		}
		if sub.WorkspaceID != "" {
			r = r.WithContext(tenancy.WithWorkspace(r.Context(), sub.WorkspaceID))
		}
		next.ServeHTTP(w, r.WithContext(withSubject(r.Context(), sub)))
	})
}

type ctxKey int

const subjectKey ctxKey = 1

func withSubject(ctx context.Context, sub authz.Subject) context.Context {
	return context.WithValue(ctx, subjectKey, sub)
}

// subject 取出当前调用者；缺失即 401（不静默按匿名处理）。
func (s *Server) subject(w http.ResponseWriter, r *http.Request) (authz.Subject, bool) {
	sub, ok := r.Context().Value(subjectKey).(authz.Subject)
	if !ok || sub.ActorType == "" || sub.ActorID == "" {
		writeError(w, r, service.NewUnauthenticated("unauthenticated", "缺少调用者身份"))
		return authz.Subject{}, false
	}
	return sub, true
}

func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("handler panic: %v %s %s", rec, r.Method, r.URL.Path)
				writeError(w, r, service.NewInternal("panic", "内部错误"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// --- 请求/响应辅助 ---

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, r, service.NewInvalid("bad_body", "读取请求体失败"))
		return false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		writeError(w, r, service.NewInvalid("empty_body", "请求体不能为空"))
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, r, service.NewInvalid("invalid_json", "请求体不是合法 JSON: "+err.Error()))
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("handler: encode response: %v", err)
	}
}

type errorBody struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details,omitempty"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, r *http.Request, se *service.Error) {
	var b errorBody
	b.Error.Code = se.Code
	b.Error.Message = se.Message
	b.Error.Details = se.Details
	status := se.Status
	if status < 400 {
		status = http.StatusInternalServerError
	}
	if status >= 500 {
		log.Printf("handler %s %s: %s: %s", r.Method, r.URL.Path, se.Code, se.Message)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(b); err != nil {
		log.Printf("handler: encode error: %v", err)
	}
}

// fail 是"调用 service 后统一处理错误"的样板收口。
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	writeError(w, r, service.AsError(err))
}

func queryInt(r *http.Request, key string, def int32) int32 {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 0 {
		return def
	}
	return int32(n)
}

func queryStr(r *http.Request, key string) string { return strings.TrimSpace(r.URL.Query().Get(key)) }

func queryBool(r *http.Request, key string) bool {
	v := strings.ToLower(r.URL.Query().Get(key))
	return v == "1" || v == "true"
}

// urlParam 取路径参数。
func urlParam(r *http.Request, key string) string { return strings.TrimSpace(chi.URLParam(r, key)) }
