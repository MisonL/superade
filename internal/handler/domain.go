package handler

import (
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"context"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
)

// RegisterDomain 挂 MISON-8 的 issue/run 领域路由。身份、作用域与授权一律复用
// M4-C 的那一套（h.Require -> authz.Gate -> tenancy），这里不再自建鉴权中间件。
//
// 空间的创建/列举不在这里：main 上的 identity 路由会同时写 membership，
// 领域侧只保留 PATCH/DELETE（改名、归档），否则会出现"建了空间但没人是成员"。
func (h *Handler) RegisterDomain(mux *http.ServeMux) {
	if h.domain == nil {
		return
	}
	guard := func(verb, obj string, fn Guarded) http.HandlerFunc { return h.Require(verb, obj, "", fn) }

	mux.HandleFunc("GET /api/v1/issue-statuses", guard(authz.VerbRead, "issue_status", h.listIssueStatuses))

	if h.hub != nil {
		// daemon WS：自行做 agent token 鉴权（Upgrade 前）与 workspace 作用域选择。
		mux.HandleFunc("GET /api/v1/daemon/ws", h.handleDaemonWS)
	}

	// MISON-48：workspace 名称/settings 写侧 user-only（agent token 403，角色矩阵不变）。
	mux.HandleFunc("PATCH /api/v1/workspaces/{id}", h.Require(authz.VerbWorkspaceConfig, "workspace", "id", h.updateWorkspace))
	mux.HandleFunc("DELETE /api/v1/workspaces/{id}", h.Require(authz.VerbDelete, "workspace", "id", h.deleteWorkspace))

	mux.HandleFunc("POST /api/v1/projects", guard(authz.VerbCreate, "project", h.createProject))
	mux.HandleFunc("GET /api/v1/projects", guard(authz.VerbRead, "project", h.listProjects))
	mux.HandleFunc("GET /api/v1/projects/{id}", guard(authz.VerbRead, "project", h.getProject))
	mux.HandleFunc("PATCH /api/v1/projects/{id}", guard(authz.VerbUpdate, "project", h.updateProject))
	mux.HandleFunc("DELETE /api/v1/projects/{id}", guard(authz.VerbDelete, "project", h.deleteProject))

	mux.HandleFunc("POST /api/v1/issues", guard(authz.VerbCreate, "issue", h.createIssue))
	mux.HandleFunc("GET /api/v1/issues", guard(authz.VerbRead, "issue", h.listIssues))
	mux.HandleFunc("GET /api/v1/issues/{id}", guard(authz.VerbRead, "issue", h.getIssue))
	mux.HandleFunc("PATCH /api/v1/issues/{id}", guard(authz.VerbUpdate, "issue", h.updateIssue))
	mux.HandleFunc("DELETE /api/v1/issues/{id}", guard(authz.VerbDelete, "issue", h.deleteIssue))
	mux.HandleFunc("POST /api/v1/issues/{id}/status", guard(authz.VerbUpdate, "issue", h.setIssueStatus))
	mux.HandleFunc("POST /api/v1/issues/{id}/assign", guard(authz.VerbUpdate, "issue", h.assignIssue))
	mux.HandleFunc("GET /api/v1/issues/{id}/comments", guard(authz.VerbRead, "comment", h.listComments))
	mux.HandleFunc("POST /api/v1/issues/{id}/comments", guard(authz.VerbCreate, "comment", h.createComment))
	mux.HandleFunc("GET /api/v1/issues/{id}/runs", guard(authz.VerbRead, "run", h.listIssueRuns))

	mux.HandleFunc("GET /api/v1/comments/{id}", guard(authz.VerbRead, "comment", h.getComment))
	mux.HandleFunc("PATCH /api/v1/comments/{id}", guard(authz.VerbUpdate, "comment", h.updateComment))
	mux.HandleFunc("DELETE /api/v1/comments/{id}", guard(authz.VerbDelete, "comment", h.deleteComment))
	mux.HandleFunc("GET /api/v1/comments/{id}/trigger-outcomes", guard(authz.VerbRead, "trigger_outcome", h.listTriggerOutcomes))

	// MISON-48：派 run 是人工调度面（协作起 run 走评论触发的 wake/pass_on 路径，
	// 有 trigger comment 归属）；agent 替他人入队一律 403。服务层同 verb 再核一道。
	mux.HandleFunc("POST /api/v1/runs", guard(authz.VerbRunDispatch, "run", h.createRun))
	mux.HandleFunc("GET /api/v1/runs", guard(authz.VerbRead, "run", h.listRuns))
	mux.HandleFunc("POST /api/v1/runs/recover-expired", guard(authz.VerbWrite, "run", h.recoverExpired))
	mux.HandleFunc("GET /api/v1/runs/{id}", guard(authz.VerbRead, "run", h.getRun))
	mux.HandleFunc("POST /api/v1/runs/{id}/claim", guard(authz.VerbWrite, "run", h.claimRun))
	mux.HandleFunc("POST /api/v1/runs/{id}/transitions", guard(authz.VerbWrite, "run", h.transitionRun))
	mux.HandleFunc("POST /api/v1/runs/{id}/lease/renew", guard(authz.VerbWrite, "run", h.renewLease))
	mux.HandleFunc("POST /api/v1/runs/{id}/review", guard(authz.VerbReview, "run", h.reviewRun))
	mux.HandleFunc("POST /api/v1/runs/{id}/cancel", guard(authz.VerbUpdate, "run", h.cancelRun))
	// MISON-41：服务端主动下发取消/打断（run.cancel / run.interrupt 控制帧）。
	mux.HandleFunc("POST /api/v1/runs/{id}/interrupt", guard(authz.VerbUpdate, "run", h.interruptRun))
	// MISON-11（M4-E）：run↔代码↔PR 生命周期、证据核验与合并门。
	mux.HandleFunc("POST /api/v1/runs/{id}/pr", guard(authz.VerbWrite, "run", h.registerPR))
	mux.HandleFunc("GET /api/v1/runs/{id}/prs", guard(authz.VerbRead, "run", h.listRunPRs))
	mux.HandleFunc("GET /api/v1/prs/{id}", guard(authz.VerbRead, "pr", h.getPR))
	mux.HandleFunc("POST /api/v1/prs/{id}/merge", guard(authz.VerbMerge, "pr", h.mergePR))
	// MISON-43：PR 状态回流的手动刷新口（事实来自服务端 VCS 读回，事件泵之外的兜底）。
	mux.HandleFunc("POST /api/v1/prs/{id}/sync", guard(authz.VerbUpdate, "pr", h.syncPR))
	mux.HandleFunc("GET /api/v1/workspace-units", guard(authz.VerbRead, "workspace_unit", h.listWorkspaceUnits))
	mux.HandleFunc("GET /api/v1/workspace-units/{id}", guard(authz.VerbRead, "workspace_unit", h.getWorkspaceUnit))
	mux.HandleFunc("GET /api/v1/runs/{id}/transcript", guard(authz.VerbRead, "run", h.runTranscript))
	mux.HandleFunc("GET /api/v1/runs/{id}/review-decisions", guard(authz.VerbRead, "run", h.listReviewDecisions))
}

// decode 统一请求体解析：拒绝未知字段（httpx 已 DisallowUnknownFields），
// 空体与坏 JSON 分别给可区分的 code，便于 daemon 侧判断是自己没发还是发错了。
func (h *Handler) decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := httpx.DecodeJSON(r, dst); err != nil {
		code := "invalid_json"
		if errors.Is(err, io.EOF) {
			code = "empty_body"
		}
		httpx.WriteError(w, http.StatusBadRequest, code, "请求体不是合法 JSON", nil)
		return false
	}
	return true
}

// mapServiceError 把 MISON-8 的领域错误按原状态码与稳定 code 写出：
// 客户端要靠 illegal_transition / fenced / missing_evidence 这类 code 分支，
// 不能被泛化成 internal_error。
func (h *Handler) mapServiceError(ctx context.Context, w http.ResponseWriter, err error) bool {
	var de *service.Error
	if !errors.As(err, &de) {
		return false
	}
	status := de.Status
	if status < 400 {
		status = http.StatusInternalServerError
	}
	if status >= 500 {
		observability.Logger(ctx).ErrorContext(ctx, "handler: internal",
			"code", de.Code, "err", de.Message, "details", de.Details)
	}
	httpx.WriteError(w, status, de.Code, de.Message, de.Details)
	return true
}

func queryInt(r *http.Request, key string, def int32) int32 {
	v := strings.TrimSpace(r.URL.Query().Get(key))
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
	v := strings.ToLower(queryStr(r, key))
	return v == "1" || v == "true" || v == "yes"
}

// logPrintf 给包内其它地方复用（与 main 的 h.log 同源，避免两套日志出口）。
func (h *Handler) logPrintf(format string, v ...any) {
	if h.log == nil {
		log.Printf(format, v...)
		return
	}
	h.log.Printf(format, v...)
}
