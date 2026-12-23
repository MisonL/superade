package handler

import (
	"net/http"
	"strings"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/service"
)

// HeaderResolver 从显式的请求头读取调用者身份。
//
// 这不是生产鉴权：它只在 config 里 SUPERADE_DEV_TRUST_HEADERS=1 时被装配，
// 用于 MISON-8 阶段在没有 JWT 的情况下把 REST 接口跑通与做集成测试。
// MISON-9（M4-C 身份/多租户/授权）会用签名凭据替换它；届时只要换一个 Resolver，
// service 层的鉴权点不用改。默认（未开启）走 nil Resolver → 全量 401。
type HeaderResolver struct{}

const (
	headerActorType  = "X-Superade-Actor-Type"
	headerActorID    = "X-Superade-Actor-Id"
	headerWorkspace  = "X-Superade-Workspace-Id"
	headerPrivileged = "X-Superade-Privileged" // admin|owner|""
)

func (HeaderResolver) Subject(r *http.Request) (authz.Subject, error) {
	typ := strings.ToLower(strings.TrimSpace(r.Header.Get(headerActorType)))
	id := strings.TrimSpace(r.Header.Get(headerActorID))
	ws := strings.TrimSpace(r.Header.Get(headerWorkspace))
	if typ == "" || id == "" {
		return authz.Subject{}, service.NewUnauthenticated("missing_identity",
			"缺少 "+headerActorType+"/"+headerActorID+"（未接入 JWT 前的开发用头）")
	}
	switch typ {
	case string(domain.ActorUser), string(domain.ActorAgent), string(domain.ActorSys):
	default:
		return authz.Subject{}, service.NewUnauthenticated("bad_actor_type", "actor type 只能是 user|agent|system")
	}
	sub := authz.Subject{ActorType: typ, ActorID: id, WorkspaceID: ws}
	switch strings.ToLower(strings.TrimSpace(r.Header.Get(headerPrivileged))) {
	case "admin":
		sub.IsAdmin = true
	case "owner":
		sub.IsOwner = true
		sub.IsAdmin = true
	}
	return sub, nil
}
