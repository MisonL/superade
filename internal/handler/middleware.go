// Package handler 是 REST 传输层（SPEC-P1-04 §三骨架 handler/）。
// M4-C 交付：认证端点 + 每请求身份回源 + Gate 收口的写保护 + 多租户作用域注入。
package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/httpx"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/tenancy"
)

// Guarded 是经过鉴权后的处理器入参：作用域 ctx + 主体。
type Guarded func(w http.ResponseWriter, r *http.Request, ctx context.Context, p *identity.Principal)

// authenticate 解析 Bearer JWT -> Principal（用户回源 membership；agent 复核存在性）。
func (h *Handler) authenticate(r *http.Request) (*identity.Principal, error) {
	hdr := r.Header.Get("Authorization")
	if !strings.HasPrefix(hdr, "Bearer ") {
		return nil, identity.ErrInvalidCredentials
	}
	token := strings.TrimSpace(strings.TrimPrefix(hdr, "Bearer "))
	claims, err := h.iss.Parse(token)
	if err != nil {
		return nil, identity.ErrInvalidCredentials
	}
	switch claims.Typ {
	case identity.TypUser:
		return h.id.ResolveUser(r.Context(), claims.Subject)
	case identity.TypAgent:
		return h.id.ResolveAgent(r.Context(), claims.Subject, claims.Workspace)
	}
	return nil, identity.ErrInvalidCredentials
}

// Require 返回带鉴权+授权+租户作用域的路由包装。
// verb/objectType 走 authz.Gate 单点判定（SPEC-P1-03 §1 端点级鉴权）。
// workspaceFromPath 非空时从 r.PathValue(workspaceFromPath) 取目标空间，否则按
// X-Workspace-ID 或唯一成员关系选择。
func (h *Handler) Require(verb, objectType, workspaceFromPath string, fn Guarded) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := h.authenticate(r)
		if err != nil {
			httpx.WriteError(w, http.StatusUnauthorized, httpx.CodeUnauthenticated, "missing or invalid bearer token", nil)
			return
		}
		reqWS := ""
		if workspaceFromPath != "" {
			reqWS = r.PathValue(workspaceFromPath)
			if !p.InWorkspace(reqWS) {
				httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, "not a member of this workspace", nil)
				return
			}
		} else if verb != authz.VerbWorkspaceCreate {
			// workspace.create 不依赖既有成员关系，不做作用域预选。
			if err := p.SelectWorkspace(r.Header.Get("X-Workspace-ID")); err != nil {
				if errors.Is(err, identity.ErrWorkspaceChoice) {
					httpx.WriteError(w, http.StatusBadRequest, httpx.CodeWorkspaceReq, err.Error(), nil)
				} else {
					httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, "workspace scope denied", nil)
				}
				return
			}
		}
		ctx := r.Context()
		if verb != authz.VerbWorkspaceCreate {
			var err error
			ctx, err = identity.ScopeCtx(ctx, p)
			if err != nil {
				httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, "workspace scope required", nil)
				return
			}
		}
		dec, err := h.gate.Decide(ctx, p.Subject(), authz.Action{
			Verb: verb, ObjectType: objectType, ObjectID: r.PathValue("id"), WorkspaceID: p.WorkspaceID,
		})
		if err != nil {
			h.serverError(r.Context(), w, err)
			return
		}
		if !dec.Allowed {
			httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, dec.Reason, nil)
			return
		}
		fn(w, r, ctx, p)
	}
}

// mapDomainError 把领域错误映射到 HTTP；未知错误按 500（不吞、不伪装成功）。
// ctx 用于 5xx 落日志时带上 request_id（M5-E：错误日志贯穿请求关联）。
func (h *Handler) mapDomainError(ctx context.Context, w http.ResponseWriter, err error) {
	// MISON-8 的领域错误自带状态码与稳定 code（状态机/证据/租约要按 code 分支），
	// 必须先于通用映射，否则全被吞成 internal_error。
	if h.mapServiceError(ctx, w, err) {
		return
	}
	switch {
	case errors.Is(err, identity.ErrAlreadyBootstrapped):
		httpx.WriteError(w, http.StatusConflict, httpx.CodeConflict, "system already bootstrapped", nil)
	case errors.Is(err, identity.ErrInvalidCredentials):
		httpx.WriteError(w, http.StatusUnauthorized, httpx.CodeUnauthenticated, "invalid credentials", nil)
	case errors.Is(err, identity.ErrInvalidRefresh):
		httpx.WriteError(w, http.StatusUnauthorized, httpx.CodeUnauthenticated, "invalid refresh token", nil)
	case errors.Is(err, identity.ErrUnknownInvitation):
		httpx.WriteError(w, http.StatusNotFound, httpx.CodeNotFound, "invitation not found, expired or already used", nil)
	case errors.Is(err, identity.ErrInvitationExists), errors.Is(err, identity.ErrEmailTaken), errors.Is(err, identity.ErrLastOwner):
		httpx.WriteError(w, http.StatusConflict, httpx.CodeConflict, "conflict", map[string]any{"detail": trimMsg(err)})
	case errors.Is(err, identity.ErrNoMembership), errors.Is(err, identity.ErrPermission), errors.Is(err, authz.ErrDenied):
		httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, "not permitted", nil)
	case errors.Is(err, identity.ErrAgentGone):
		httpx.WriteError(w, http.StatusUnauthorized, httpx.CodeUnauthenticated, "agent deleted", nil)
	case errors.Is(err, identity.ErrInvalidInput), errors.Is(err, service.ErrInvalidInput):
		httpx.WriteError(w, http.StatusBadRequest, httpx.CodeInvalidRequest, trimMsg(err), nil)
	case errors.Is(err, service.ErrNotFound):
		httpx.WriteError(w, http.StatusNotFound, httpx.CodeNotFound, "resource not found", nil)
	case errors.Is(err, tenancy.ErrNoWorkspace):
		httpx.WriteError(w, http.StatusForbidden, httpx.CodeWorkspaceReq, "workspace scope required", nil)
	case errors.Is(err, authz.ErrNoReach):
		httpx.WriteError(w, http.StatusForbidden, httpx.CodeForbidden, "resource outside agent reach policy", nil)
	default:
		h.serverError(ctx, w, err)
	}
}

// serverError 是 5xx 的统一出口：完整错误进服务端日志（slog：request_id +
// source file:line + 脱敏），响应只回泛化文案（不泄露内部细节）。
func (h *Handler) serverError(ctx context.Context, w http.ResponseWriter, err error) {
	observability.Logger(ctx).ErrorContext(ctx, "handler: internal", "err", err)
	httpx.WriteError(w, http.StatusInternalServerError, httpx.CodeInternal, "internal error", nil)
}

func trimMsg(err error) string {
	msg := err.Error()
	if len(msg) > 200 {
		return msg[:200]
	}
	return msg
}
