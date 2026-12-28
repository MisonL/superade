package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
)

// Deps 是传输层装配依赖。
type Deps struct {
	Identity *identity.Service
	Issuer   *identity.TokenIssuer
	Gate     authz.Gate
	Override *service.OverrideService
	// Domain 是 MISON-8 的 issue/run 领域服务；为空则不挂领域路由（只跑 M4-C）。
	Domain *service.Service
	// Hub 是 daemon WS 连接表（MISON-10）；为空则 /api/v1/daemon/ws 不挂载。
	Hub *DaemonHub
	Log *log.Logger
	// Metrics 是 M5-E 指标集（入站回调判定计数等）；nil 不采集。
	Metrics *observability.Metrics
}

// Handler 承载 M4-C 的全部端点。
type Handler struct {
	id       *identity.Service
	iss      *identity.TokenIssuer
	gate     authz.Gate
	override *service.OverrideService
	domain   *service.Service
	hub      *DaemonHub
	log      *log.Logger
	metrics  *observability.Metrics
	// 认证端点限流（AGENTS：登录/引导要限流防撞库）。
	authLimiter *httpx.Limiter
	// 入站回调限流（MISON-12）：机器流量宽一些，但必须有界（防刷审计链）。
	inboundLimiter *httpx.Limiter
	// PR 手动读回限流（MISON-43）：sync 是外向 VCS 调用，按 PR 收口防读风暴。
	syncLimiter *httpx.Limiter
}

func New(d Deps) (*Handler, error) {
	if d.Identity == nil || d.Issuer == nil || d.Gate == nil || d.Override == nil {
		return nil, errors.New("handler: incomplete deps")
	}
	lg := d.Log
	if lg == nil {
		lg = log.Default()
	}
	return &Handler{
		id: d.Identity, iss: d.Issuer, gate: d.Gate, override: d.Override,
		domain: d.Domain, hub: d.Hub, log: lg, metrics: d.Metrics,
		authLimiter:    httpx.NewLimiter(10, 20),
		inboundLimiter: httpx.NewLimiter(60, 120),
		syncLimiter:    httpx.NewLimiter(10, 20),
	}, nil
}

// Register 把路由挂到 mux。main.go 只调用这一个入口（与 M4-B 的领域路由并行扩展）。
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/auth/bootstrap", h.rate(h.handleBootstrap))
	mux.HandleFunc("POST /api/v1/auth/login", h.rate(h.handleLogin))
	mux.HandleFunc("POST /api/v1/auth/refresh", h.rate(h.handleRefresh))
	mux.HandleFunc("POST /api/v1/auth/logout", h.handleLogout)
	mux.HandleFunc("GET /api/v1/auth/me", h.handleMe)

	mux.HandleFunc("POST /api/v1/workspaces", h.Require(authz.VerbWorkspaceCreate, "workspace", "", h.handleCreateWorkspace))
	mux.HandleFunc("GET /api/v1/workspaces", h.handleListWorkspaces)

	mux.HandleFunc("POST /api/v1/workspaces/{id}/invitations", h.Require(authz.VerbInvite, "invitation", "id", h.handleCreateInvitation))
	mux.HandleFunc("GET /api/v1/workspaces/{id}/invitations", h.Require(authz.VerbRead, "invitation", "id", h.handleListInvitations))
	mux.HandleFunc("POST /api/v1/invitations/{token}/accept", h.rate(h.handleAcceptInvitation))

	mux.HandleFunc("GET /api/v1/workspaces/{id}/members", h.Require(authz.VerbRead, "membership", "id", h.handleListMembers))
	mux.HandleFunc("PATCH /api/v1/workspaces/{id}/members/{userId}", h.Require(authz.VerbRoleManage, "membership", "id", h.handleUpdateMember))
	mux.HandleFunc("DELETE /api/v1/workspaces/{id}/members/{userId}", h.Require(authz.VerbMemberRemove, "membership", "id", h.handleRemoveMember))

	// {id} 是对象 id 而非 workspace：作用域走 X-Workspace-ID/唯一成员关系，
	// 服务层再校验对象归属该 workspace。
	mux.HandleFunc("POST /api/v1/agents/{id}/tokens", h.Require(authz.VerbAgentToken, "agent", "", h.handleIssueAgentToken))
	mux.HandleFunc("POST /api/v1/runs/{id}/human-override", h.Require(authz.VerbOverride, "run", "", h.handleHumanOverride))

	// MISON-8：issue/run 领域路由（同一套鉴权与作用域）。
	h.RegisterDomain(mux)
	// MISON-12：协作路由（trigger-preview/看板/成本/verify/diff）与入站回调白名单。
	h.registerCollab(mux)
	h.registerInbound(mux)
	// MISON-14：私有项目 RBAC（project_member / project_repo）。
	if h.domain != nil {
		h.registerProjectRBAC(mux)
	}
	// MISON-29：RBAC 收尾件路由（PATCH 角色变更别名；内部自守卫 domain nil）。
	h.registerM5A2(mux)
	// MISON-22：issue_context 结构化状态（GET/PATCH /issues/{id}/context；内部自守卫 domain nil）。
	h.registerIssueContext(mux)
	// MISON-17：事件驱动站内通知与 Web 收件箱（/notifications*；内部自守卫 domain nil）。
	h.registerNotifications(mux)
	// MISON-18：软性预算告警（GET/PUT/DELETE /budget；内部自守卫 domain nil）。
	h.registerBudget(mux)
	// MISON-23：模型供应商/价目 CRUD + 成本核验（内部自守卫 domain nil）。
	h.registerModelCost(mux)
	// MISON-27：run 回放时间线（GET /runs/{id}/replay；内部自守卫 domain nil）。
	h.registerReplay(mux)
	// MISON-19：DoR 模板 / 示例项目 / §6 指标汇总（内部自守卫 domain nil）。
	h.registerM5F(mux)
	// MISON-32：外部身份待认领队列（/pending-claims*；内部自守卫 domain nil）。
	h.registerClaims(mux)
	// MISON-33：Skills 最简集（/skills* 与 /agents/{id}/skills；内部自守卫 domain nil）。
	h.registerSkills(mux)
	// MISON-35：飞书入站配置面（/integrations/feishu 的 GET/PUT/verify）。
	h.registerFeishuIn(mux)
	// MISON-36：飞书出站（test-message / notifications channels；内部自守卫 domain nil）。
	h.registerFeishuOut(mux)
	// MISON-39：验收门分级（/prs/{id}/gate* 与 /gate/requests/{id}/verdict；内部自守卫 domain nil）。
	h.registerGate(mux)
}

func (h *Handler) rate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.authLimiter.Allow(httpx.ClientIP(r) + "|" + r.URL.Path) {
			httpx.WriteError(w, http.StatusTooManyRequests, httpx.CodeRateLimited, "too many requests, retry later", nil)
			return
		}
		next(w, r)
	}
}

// ------------------------------------------------------------- auth endpoints

type bootstrapReq struct {
	Email         string `json:"email"`
	Name          string `json:"name"`
	Password      string `json:"password"`
	WorkspaceSlug string `json:"workspace_slug"`
	WorkspaceName string `json:"workspace_name"`
}

func (h *Handler) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	var in bootstrapReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	res, err := h.id.Bootstrap(r.Context(), identity.BootstrapInput(in))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, res)
}

type loginReq struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in loginReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	u, b, err := h.id.Login(r.Context(), in.Email, in.Password)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u, "bundle": b})
}

type refreshReq struct {
	RefreshToken string `json:"refresh_token"`
}

func (h *Handler) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var in refreshReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	b, userID, err := h.id.Refresh(r.Context(), in.RefreshToken)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user_id": userID, "bundle": b})
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	p, err := h.authenticate(r)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	var in refreshReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	if err := h.id.Logout(r.Context(), p.ActorID, in.RefreshToken); err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	p, err := h.authenticate(r)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	// 尽力解析当前空间（多空间未指明时 workspace/role 为空，memberships 仍完整）。
	_ = p.SelectWorkspace(r.Header.Get("X-Workspace-ID"))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"user":        map[string]string{"id": p.ActorID, "email": p.Email, "name": p.Name},
		"actor_type":  p.ActorType,
		"memberships": p.Memberships,
		"workspace":   p.WorkspaceID,
		"role":        p.Role,
	})
}

// ------------------------------------------------------------- workspace/members

type createWsReq struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

func (h *Handler) handleCreateWorkspace(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal) {
	var in createWsReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	res, err := h.id.CreateWorkspace(r.Context(), p.ActorID, in.Slug, in.Name)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, res)
}

func (h *Handler) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	p, err := h.authenticate(r)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	if p.ActorType != "user" {
		httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, "agents list own workspace via /auth/me", nil)
		return
	}
	ws, err := h.id.WorkspacesOf(r.Context(), p.ActorID)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"workspaces": ws})
}

type inviteReq struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

func (h *Handler) handleCreateInvitation(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal) {
	var in inviteReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	inv, err := h.id.CreateInvitation(r.Context(), p.ActorID, p.WorkspaceID, in.Email, in.Role)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, inv)
}

func (h *Handler) handleListInvitations(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal) {
	list, err := h.id.ListPendingInvitations(r.Context(), p.WorkspaceID)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"invitations": list})
}

type acceptReq struct {
	Email    string `json:"email"`
	Name     string `json:"name"`
	Password string `json:"password"`
}

// handleAcceptInvitation 无需已有登录态：邀请 token 即准入凭据（email 必须一致）。
func (h *Handler) handleAcceptInvitation(w http.ResponseWriter, r *http.Request) {
	var in acceptReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	b, u, err := h.id.AcceptInvitation(r.Context(), identity.AcceptInvitationInput{
		Token: r.PathValue("token"), Email: in.Email, Name: in.Name, Password: in.Password,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u, "bundle": b})
}

func (h *Handler) handleListMembers(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal) {
	members, err := h.id.ListMembers(r.Context(), p.WorkspaceID)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"members": members})
}

type memberRoleReq struct {
	Role string `json:"role"`
}

func (h *Handler) handleUpdateMember(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal) {
	var in memberRoleReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	if err := h.id.UpdateMemberRole(r.Context(), p.ActorInfo(), p.WorkspaceID, r.PathValue("userId"), in.Role); err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleRemoveMember(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal) {
	if err := h.id.RemoveMember(r.Context(), p.ActorInfo(), p.WorkspaceID, r.PathValue("userId")); err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ------------------------------------------------------------- agents & override

type agentTokenReq struct {
	TTLSeconds int64 `json:"ttl_seconds"`
}

func (h *Handler) handleIssueAgentToken(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal) {
	var in agentTokenReq
	// 空 body 合法（默认 TTL）。
	raw, err := io.ReadAll(io.LimitReader(r.Body, httpx.MaxBody))
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
			return
		}
	}
	ttl := time.Duration(in.TTLSeconds) * time.Second
	token, exp, err := h.id.IssueAgentToken(r.Context(), p.ActorInfo(), p.WorkspaceID, r.PathValue("id"), ttl)
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token": token, "token_type": "Bearer", "expires_at": exp.UTC().Format(time.RFC3339),
	})
}

type overrideReq struct {
	Reason  string `json:"reason"`
	HeadSHA string `json:"head_sha"`
}

func (h *Handler) handleHumanOverride(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal) {
	var in overrideReq
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, "invalid json body", nil)
		return
	}
	res, err := h.override.HumanOverride(ctx, p.Subject(), service.OverrideInput{
		RunID: r.PathValue("id"), Reason: in.Reason, HeadSHA: in.HeadSHA,
	})
	if err != nil {
		h.mapDomainError(r.Context(), w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, res)
}
