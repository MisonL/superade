package service

// MISON-32（M3-C）：外部身份待认领队列 —— 「未绑定身份挂起」（SPEC-P1-03 §0(c)）
// 的操作闭环。
//
// 入站管道（inbound.go）是 pending_claim 唯一生产者：未绑定的 external_user_id
// 挂起、绑定前不得建 issue/起 run。本文件提供消费侧三个动作：列表 / 认领绑定 /
// 忽略，不改动三要件管道。认领语义的几条硬线：
//   - bind：写 external_identity（复合 FK 保证目标与本空间 membership 同源；
//     同键 upsert 不产生重复行，已绑定他人时显式拒绝、不覆盖），置认领行
//     status=bound + claimed_by/claimed_at，事件脊柱同事务留痕（actor=user，含理由）。
//   - dismiss：置 dropped，且这不代表放行——同一外部身份后续来件仍走身份映射
//     未命中、挂起成新的 pending 行（0006 的部分唯一索引只覆盖 pending 态），
//     防止一次误忽略变成永久放行。
//   - 权限：bind = workspace 管理员，或认领人=目标用户本人；dismiss = 管理员。
//     agent/readonly 在 Gate（authz.VerbClaim* user-only）拦下，这里保二次防线。
//   - 列表可见性：管理员全量；普通成员只见「待认领件 + 与自己相关的历史记录」
//     （自己认领的、或外部身份已挂到自己名下的），看不到他人绑定史。
//   - payload 原文属外部不可信内容（AGENTS：外部内容按不可信数据处理），
//     任何出口只回显身份键与时间等必要字段，绝不透出原文。

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// pendingClaimStatuses 是认领记录的状态枚举（与 0001 CHECK 一致）。
var pendingClaimStatuses = map[string]bool{"pending": true, "bound": true, "dropped": true}

// subjectIsWorkspaceAdmin 判定真人管理员（owner/admin）。不复用 canBypassProjects：
// 它把 system actor 也视为可绕过，而认领队列动作必须落在具体的人（事件脊柱记 actor）。
func subjectIsWorkspaceAdmin(sub authz.Subject) bool {
	if sub.ActorType != string(domain.ActorUser) {
		return false
	}
	return sub.IsOwner || sub.IsAdmin ||
		sub.ExplicitRole == "owner" || sub.ExplicitRole == "admin"
}

// ListPendingClaims 队列读面。可见性收窄在 SQL 里完成（分页语义才诚实）：
// 管理员 viewer 传空 = 不过滤；成员传本人 id。
func (s *Service) ListPendingClaims(ctx context.Context, sub authz.Subject, provider, status string, limit, offset int32) ([]sqlc.ListPendingClaimsRow, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, authz.VerbClaimRead, "pending_claim", ""); err != nil {
		return nil, err
	}
	if sub.ActorType != string(domain.ActorUser) {
		return nil, errForbidden("claim_requires_human", "认领队列仅人类成员可见（agent 不是认领人）")
	}
	st := strings.TrimSpace(status)
	if st != "" && !pendingClaimStatuses[st] {
		return nil, errInvalid("invalid_status", "status 只能是 pending|bound|dropped")
	}
	var viewer *string
	if !subjectIsWorkspaceAdmin(sub) {
		v := sub.ActorID
		viewer = &v
	}
	rows, err := s.q().ListPendingClaims(ctx, sqlc.ListPendingClaimsParams{
		WorkspaceID:  wsID,
		Provider:     optStr(provider),
		Status:       optStr(st),
		ViewerUserID: viewer,
		LimitVal:     clampLimit(limit),
		OffsetVal:    offset,
	})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_pending_claims", err.Error())
	}
	return rows, nil
}

// ClaimPendingInput 一次认领：认领记录 id、目标用户与理由。
type ClaimPendingInput struct {
	ClaimID      string
	TargetUserID string
	Reason       string
}

// ClaimPending 把一条 pending 认领绑定到目标用户。返回值：更新后的认领行与
// external_identity 行（handler 透出绑定目标，不透出 payload）。
func (s *Service) ClaimPending(ctx context.Context, sub authz.Subject, in ClaimPendingInput) (sqlc.PendingClaim, sqlc.ExternalIdentity, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.PendingClaim{}, sqlc.ExternalIdentity{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbClaimBind, "pending_claim", in.ClaimID); err != nil {
		return sqlc.PendingClaim{}, sqlc.ExternalIdentity{}, err
	}
	if sub.ActorType != string(domain.ActorUser) {
		return sqlc.PendingClaim{}, sqlc.ExternalIdentity{},
			errForbidden("claim_requires_human", "认领动作必须由人执行（事件脊柱 actor=user）")
	}
	target := strings.TrimSpace(in.TargetUserID)
	if target == "" {
		return sqlc.PendingClaim{}, sqlc.ExternalIdentity{},
			errInvalid("target_user_required", "必须提供目标用户 user_id")
	}
	// 权限分支：管理员可代他人认领；普通成员只能认领给自己。
	if !subjectIsWorkspaceAdmin(sub) && target != sub.ActorID {
		return sqlc.PendingClaim{}, sqlc.ExternalIdentity{},
			errForbidden("claim_not_self", "只有 workspace 管理员可代他人认领；本人认领请用自身 user_id")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "认领外部身份"
	}

	var bound sqlc.PendingClaim
	var ident sqlc.ExternalIdentity
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		row, err := q.GetPendingClaimByID(ctx, sqlc.GetPendingClaimByIDParams{WorkspaceID: wsID, ID: in.ClaimID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("pending_claim", in.ClaimID)
		}
		if err != nil {
			return newError(httpStatusInternal, "get_pending_claim", err.Error())
		}
		idParams := sqlc.GetExternalIdentityParams{
			WorkspaceID: wsID, Provider: row.Provider, ExternalUserID: row.ExternalUserID,
		}
		switch row.Status {
		case "dropped":
			// 忽略不放行，也不能事后翻案：让新一波来件重新入队，队列行为可解释。
			return errConflict("claim_dismissed",
				"该挂起来件已被忽略，不能再认领；同一外部身份的后续来件会重新入队").
				withDetails("claim_id", row.ID)
		case "bound":
			// 幂等重试：同键同目标返回现状；不同目标是改绑诉求，按冲突拒绝。
			existing, eerr := q.GetExternalIdentity(ctx, idParams)
			if eerr != nil && !errors.Is(eerr, pgx.ErrNoRows) {
				return newError(httpStatusInternal, "get_external_identity", eerr.Error())
			}
			if eerr == nil && existing.UserID != nil && *existing.UserID == target {
				bound, ident = row, existing
				return nil
			}
			return errConflict("claim_state", "该来件已被认领；改绑他人属换绑能力，本期不支持").
				withDetails("claim_id", row.ID)
		}
		// 目标必须是本空间成员：先给可操作错误，复合 FK 在库侧兜底。
		if _, merr := q.GetMembership(ctx, sqlc.GetMembershipParams{WorkspaceID: wsID, UserID: target}); merr != nil {
			if errors.Is(merr, pgx.ErrNoRows) {
				return newError(http.StatusUnprocessableEntity, "target_not_member",
					"目标用户不是本 workspace 成员；请先邀请其加入").withDetails("user_id", target)
			}
			return newError(httpStatusInternal, "get_membership", merr.Error())
		}
		newIdent, uerr := q.UpsertExternalIdentity(ctx, sqlc.UpsertExternalIdentityParams{
			ID: ids.New(), WorkspaceID: wsID, Provider: row.Provider,
			ExternalUserID: row.ExternalUserID, UserID: &target,
		})
		if errors.Is(uerr, pgx.ErrNoRows) {
			// DO UPDATE 的 WHERE 未命中 = 该外部身份已绑定他人：拒绝静默覆盖。
			return errConflict("identity_bound_other",
				"该外部身份已绑定其他用户，本期不支持换绑；如需调整请管理员在事件脊柱核对后另行处理").
				withDetails("provider", row.Provider, "external_user_id", row.ExternalUserID)
		}
		if uerr != nil {
			return newError(httpStatusInternal, "upsert_external_identity", uerr.Error())
		}
		now := s.now().UTC()
		b, berr := q.BindPendingClaim(ctx, sqlc.BindPendingClaimParams{
			WorkspaceID: wsID, ID: row.ID, ClaimedBy: strPtr(sub.ActorID), ClaimedAt: &now,
		})
		if errors.Is(berr, pgx.ErrNoRows) {
			return errConflict("claim_state_changed", "认领状态已被并发修改，请刷新后重试")
		}
		if berr != nil {
			return newError(httpStatusInternal, "bind_pending_claim", berr.Error())
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub,
			"external_identity.bind", "pending_claim", row.ID, "", reason,
			map[string]any{
				"provider": row.Provider, "external_user_id": row.ExternalUserID,
				"user_id": target, "claim_id": row.ID,
			}); aerr != nil {
			return aerr
		}
		bound, ident = b, newIdent
		return nil
	})
	if err != nil {
		return sqlc.PendingClaim{}, sqlc.ExternalIdentity{}, err
	}
	return bound, ident, nil
}

// DismissPending 忽略一条 pending 认领（仅管理员，Gate+此处双层）。
// 幂等：已 dropped 再忽略返回现状；bound 拒绝（绑定件不能靠忽略抹线）。
func (s *Service) DismissPending(ctx context.Context, sub authz.Subject, claimID, reason string) (sqlc.PendingClaim, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return sqlc.PendingClaim{}, err
	}
	if err := s.authorize(ctx, sub, authz.VerbClaimDismiss, "pending_claim", claimID); err != nil {
		return sqlc.PendingClaim{}, err
	}
	if !subjectIsWorkspaceAdmin(sub) {
		return sqlc.PendingClaim{},
			errForbidden("dismiss_requires_admin", "忽略挂起来件仅 workspace 管理员可执行")
	}
	r := strings.TrimSpace(reason)
	if r == "" {
		r = "忽略待认领件"
	}

	var out sqlc.PendingClaim
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		row, err := q.GetPendingClaimByID(ctx, sqlc.GetPendingClaimByIDParams{WorkspaceID: wsID, ID: claimID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("pending_claim", claimID)
		}
		if err != nil {
			return newError(httpStatusInternal, "get_pending_claim", err.Error())
		}
		switch row.Status {
		case "bound":
			return errConflict("claim_bound", "已绑定的认领不能忽略；解绑不在本期范围").
				withDetails("claim_id", row.ID)
		case "dropped":
			out = row
			return nil
		}
		d, derr := q.DismissPendingClaim(ctx, sqlc.DismissPendingClaimParams{WorkspaceID: wsID, ID: row.ID})
		if errors.Is(derr, pgx.ErrNoRows) {
			return errConflict("claim_state_changed", "认领状态已被并发修改，请刷新后重试")
		}
		if derr != nil {
			return newError(httpStatusInternal, "dismiss_pending_claim", derr.Error())
		}
		if _, aerr := s.appendAudit(ctx, tx, wsID, sub,
			"pending_claim.dismiss", "pending_claim", row.ID, "", r,
			map[string]any{
				"provider": row.Provider, "external_user_id": row.ExternalUserID,
				"note": "忽略不放行：同一外部身份后续来件仍挂起",
			}); aerr != nil {
			return aerr
		}
		out = d
		return nil
	})
	if err != nil {
		return sqlc.PendingClaim{}, err
	}
	return out, nil
}
