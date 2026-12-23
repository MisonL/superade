package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// CreateWorkspace 登录用户新建 workspace，创建者即 owner；同事务审计。
func (s *Service) CreateWorkspace(ctx context.Context, userID, slug, displayName string) (*MembershipView, error) {
	if err := validateSlug(slug); err != nil {
		return nil, err
	}
	if strings.TrimSpace(displayName) == "" {
		displayName = slug
	}
	wsID := ids.New()
	err := s.ensureTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := q.CreateWorkspace(ctx, sqlc.CreateWorkspaceParams{ID: wsID, Slug: slug, DisplayName: displayName}); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return fmt.Errorf("%w: workspace slug taken", ErrInvalidInput)
			}
			return err
		}
		if _, err := q.UpsertMembership(ctx, sqlc.UpsertMembershipParams{
			ID: ids.New(), WorkspaceID: wsID, UserID: userID, Role: "owner",
		}); err != nil {
			return err
		}
		_, err := s.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: wsID, ActorType: "user", ActorID: userID,
			Verb: "workspace.create", ObjectType: "workspace", ObjectID: wsID,
			Payload: map[string]string{"slug": slug},
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &MembershipView{WorkspaceID: wsID, Slug: slug, Role: "owner"}, nil
}

// WorkspacesOf 用户可见的 workspace 列表（按 membership 过滤，天然跨租户不可见）。
func (s *Service) WorkspacesOf(ctx context.Context, userID string) ([]MembershipView, error) {
	member, err := s.Memberships(ctx, userID)
	if err != nil {
		return nil, err
	}
	for i, m := range member {
		ws, err := s.q.GetWorkspace(ctx, m.WorkspaceID)
		if err != nil {
			continue // 软删/消失的 workspace 不展示，但 membership 保留待 B 的清理流
		}
		member[i].Slug = ws.Slug
	}
	return member, nil
}

// ------------------------------------------------------------------ invitations

// CreateInvitation 生成邀请（仅 owner/admin；handler 已判 Gate invite）。
// token 明文只出现在响应里；库内 UNIQUE(workspace_id,email) 防重复邀请。
func (s *Service) CreateInvitation(ctx context.Context, actorID, workspaceID, email, role string) (*InvitationView, error) {
	if err := validateEmail(email); err != nil {
		return nil, err
	}
	if !validMemberRole(role) || role == "owner" {
		return nil, fmt.Errorf("%w: invitation role must be admin, member or readonly", ErrInvalidInput)
	}
	email = NormalizeEmail(email)
	token := RandomToken()
	invID := ids.New()
	expires := time.Now().Add(invitationTTL)
	var created sqlc.Invitation
	err := s.ensureTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		inv, err := q.CreateInvitation(ctx, sqlc.CreateInvitationParams{
			ID: invID, WorkspaceID: workspaceID, Email: email, Role: role, Token: token,
			InvitedBy: &actorID, ExpiresAt: &expires,
		})
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return ErrInvitationExists
			}
			return err
		}
		created = inv
		_, err = s.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: workspaceID, ActorType: "user", ActorID: actorID,
			Verb: "invitation.create", ObjectType: "invitation", ObjectID: inv.ID,
			Payload: map[string]string{"email": email, "role": role},
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &InvitationView{
		ID: created.ID, Email: created.Email, Role: created.Role,
		Token: token, Status: created.Status, ExpiresAt: expires,
	}, nil
}

type InvitationView struct {
	ID        string    `json:"id"`
	Email     string    `json:"email"`
	Role      string    `json:"role"`
	Token     string    `json:"token"`
	Status    string    `json:"status"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s *Service) ListPendingInvitations(ctx context.Context, workspaceID string) ([]InvitationView, error) {
	rows, err := s.q.ListPendingInvitations(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	out := make([]InvitationView, 0, len(rows))
	for _, r := range rows {
		v := InvitationView{ID: r.ID, Email: r.Email, Role: r.Role, Status: r.Status}
		if r.ExpiresAt != nil {
			v.ExpiresAt = *r.ExpiresAt
		}
		out = append(out, v)
	}
	return out, nil
}

// AcceptInvitationInput token 是准入凭据；email 必须与邀请一致；
// 已注册用户需带原口令验证（泄露邀请 token 不等于接管账号），新用户直接建号。
type AcceptInvitationInput struct {
	Token    string
	Email    string
	Name     string
	Password string
}

func (s *Service) AcceptInvitation(ctx context.Context, in AcceptInvitationInput) (*Bundle, *UserView, error) {
	if err := validateEmail(in.Email); err != nil {
		return nil, nil, err
	}
	if err := checkPasswordPolicy(in.Password); err != nil {
		return nil, nil, err
	}
	email := NormalizeEmail(in.Email)

	var (
		userID  string
		user    UserView
		bundle  *Bundle
		invRole string
		invWS   string
	)
	err := s.ensureTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		inv, err := q.AcceptInvitationCAS(ctx, in.Token)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUnknownInvitation
			}
			return err
		}
		invRole, invWS = inv.Role, inv.WorkspaceID
		if inv.Email != email {
			return fmt.Errorf("%w: invitation email mismatch", ErrInvalidInput)
		}

		existing, gerr := q.GetUserByEmail(ctx, email)
		if gerr == nil {
			// 已注册用户：必须验证既有口令。
			stored, serr := s.storedPasswordHash(ctx, existing.ID, false)
			if serr != nil {
				return ErrInvalidCredentials
			}
			ok, verr := VerifyPassword(in.Password, stored)
			if verr != nil || !ok {
				return ErrInvalidCredentials
			}
			userID, user = existing.ID, UserView{ID: existing.ID, Email: existing.Email, Name: existing.Name}
		} else if errors.Is(gerr, pgx.ErrNoRows) {
			userID = ids.New()
			hash, herr := HashPassword(in.Password)
			if herr != nil {
				return herr
			}
			u, cerr := q.CreateUser(ctx, sqlc.CreateUserParams{ID: userID, Email: email, Name: strings.TrimSpace(in.Name)})
			if cerr != nil {
				var pgErr *pgconn.PgError
				if errors.As(cerr, &pgErr) && pgErr.Code == "23505" {
					return ErrEmailTaken
				}
				return cerr
			}
			keyID, kerr := ensureEncryptionKey(ctx, q)
			if kerr != nil {
				return kerr
			}
			ct, eerr := s.env.Encrypt(keyID, []byte(hash))
			if eerr != nil {
				return eerr
			}
			sec, serr := q.CreateSecret(ctx, sqlc.CreateSecretParams{
				ID: ids.New(), WorkspaceID: invWS, Name: secretNamePw + u.ID,
				Ciphertext: ct, KeyID: keyID, Scope: "credential",
			})
			if serr != nil {
				return serr
			}
			if _, cerr := q.CreateCredential(ctx, sqlc.CreateCredentialParams{
				ID: ids.New(), UserID: u.ID, Kind: "password", SecretID: &sec.ID,
			}); cerr != nil {
				return cerr
			}
			user = UserView{ID: u.ID, Email: u.Email, Name: u.Name}
			if _, aerr := s.chain.Append(ctx, tx, audit.AppendInput{
				WorkspaceID: invWS, ActorType: "system", ActorID: "invitation",
				Verb: "user.create", ObjectType: "user", ObjectID: u.ID,
				Payload: map[string]string{"via": "invitation", "email": email},
			}); aerr != nil {
				return aerr
			}
		} else {
			return gerr
		}

		// owner 角色不可经邀请授予（DDL 允许但业务禁止；防止邀请泄露即夺权）。
		if invRole == "owner" {
			invRole = "admin"
		}
		if _, merr := q.UpsertMembership(ctx, sqlc.UpsertMembershipParams{
			ID: ids.New(), WorkspaceID: invWS, UserID: userID, Role: invRole,
		}); merr != nil {
			return merr
		}
		if _, aerr := s.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: invWS, ActorType: "user", ActorID: userID,
			Verb: "invitation.accept", ObjectType: "invitation", ObjectID: inv.ID,
			Reason: "role=" + invRole,
		}); aerr != nil {
			return aerr
		}
		b, ierr := s.issueSession(ctx, tx, q, userID)
		if ierr != nil {
			return ierr
		}
		bundle = b
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	access, err := s.i.Issue(userID, TypUser, "", AccessTTL)
	if err != nil {
		return nil, nil, err
	}
	bundle.AccessToken, bundle.TokenType, bundle.ExpiresIn = access, "Bearer", int64(AccessTTL.Seconds())
	return bundle, &user, nil
}

func validMemberRole(role string) bool {
	switch role {
	case "owner", "admin", "member", "readonly":
		return true
	}
	return false
}
