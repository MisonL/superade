package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
	"github.com/superade/superade/internal/tenancy"
)

// 领域错误：handler 负责映射到 SPEC-P1-03 错误包络，服务层不回 HTTP 语义。
var (
	ErrAlreadyBootstrapped = errors.New("identity: system already bootstrapped")
	ErrInvalidCredentials  = errors.New("identity: invalid email or password")
	ErrInvalidRefresh      = errors.New("identity: invalid or expired refresh token")
	ErrUnknownInvitation   = errors.New("identity: invitation not found, expired or already used")
	ErrEmailTaken          = errors.New("identity: email already registered")
	ErrInvitationExists    = errors.New("identity: invitation for this email already exists")
	ErrNoMembership        = errors.New("identity: not a member of this workspace")
	ErrLastOwner           = errors.New("identity: workspace must keep at least one owner")
	ErrInvalidInput        = errors.New("identity: invalid input")
)

const (
	keyProvider    = "local_file"
	defaultKeyVer  = int32(1)
	secretNamePw   = "password:" // secret.name = password:<user_id>
	refreshPrefix  = "sar_"      // SuperADE refresh
	invitationTTL  = 14 * 24 * time.Hour
	emailDomainMax = 254
)

// Deps 是服务装配依赖；全部显式注入，缺一项构造即失败（不静默回退）。
type Deps struct {
	Pool     *pgxpool.Pool
	Issuer   *TokenIssuer
	Envelope *crypto.Envelope
	Chain    *audit.Appender
}

// Service 实现 SPEC-P1-03 §1 的引导/认证/邀请/成员流。
type Service struct {
	q     *sqlc.Queries
	pool  *pgxpool.Pool
	i     *TokenIssuer
	env   *crypto.Envelope
	chain *audit.Appender
}

func NewService(d Deps) (*Service, error) {
	if d.Pool == nil || d.Issuer == nil || d.Envelope == nil || d.Chain == nil {
		return nil, errors.New("identity: incomplete dependencies")
	}
	return &Service{
		q:     sqlc.New(d.Pool),
		pool:  d.Pool,
		i:     d.Issuer,
		env:   d.Envelope,
		chain: d.Chain,
	}, nil
}

// Bundle 是一次认证成功签发的凭据组。RefreshToken 只出现一次，服务端仅存哈希。
type Bundle struct {
	AccessToken  string    `json:"access_token"`
	TokenType    string    `json:"token_type"`
	ExpiresIn    int64     `json:"expires_in"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"-"`
}

type UserView struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
}

type MembershipView struct {
	WorkspaceID string `json:"workspace_id"`
	Slug        string `json:"slug,omitempty"`
	Role        string `json:"role"`
}

func (s *Service) ensureTx(ctx context.Context, fn func(tx pgx.Tx, q *sqlc.Queries) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("identity: begin tx: %w", err)
	}
	if err := fn(tx, sqlc.New(tx)); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("identity: commit: %w", err)
	}
	return nil
}

// ------------------------------------------------------------------ bootstrap

type BootstrapInput struct {
	Email         string
	Name          string
	Password      string
	WorkspaceSlug string
	WorkspaceName string
}

type BootstrapResult struct {
	User      UserView       `json:"user"`
	Workspace MembershipView `json:"workspace"`
	Bundle    Bundle         `json:"bundle"`
}

// Bootstrap 首启建 owner：仅当全库还没有任何用户时可行（并发用 advisory lock 串行化）。
// 同一事务写 user/workspace/secret/credential/membership/session/审计事件。
func (s *Service) Bootstrap(ctx context.Context, in BootstrapInput) (*BootstrapResult, error) {
	if err := validateEmail(in.Email); err != nil {
		return nil, err
	}
	in.Email = NormalizeEmail(in.Email)
	if err := validateSlug(in.WorkspaceSlug); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.WorkspaceName) == "" {
		in.WorkspaceName = in.WorkspaceSlug
	}
	if err := checkPasswordPolicy(in.Password); err != nil {
		return nil, err
	}

	userID := ids.New()
	wsID := ids.New()
	hash, err := HashPassword(in.Password)
	if err != nil {
		return nil, err
	}

	var refresh string
	err = s.ensureTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		if err := q.LockBootstrapAdvisory(ctx); err != nil {
			return fmt.Errorf("identity: bootstrap lock: %w", err)
		}
		n, err := q.CountUsers(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrAlreadyBootstrapped
		}
		if _, err := q.GetWorkspaceBySlug(ctx, in.WorkspaceSlug); err == nil {
			return fmt.Errorf("%w: workspace slug taken", ErrInvalidInput)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		user, err := q.CreateUser(ctx, sqlc.CreateUserParams{ID: userID, Email: in.Email, Name: strings.TrimSpace(in.Name)})
		if err != nil {
			return err
		}
		ws, err := q.CreateWorkspace(ctx, sqlc.CreateWorkspaceParams{ID: wsID, Slug: in.WorkspaceSlug, DisplayName: in.WorkspaceName})
		if err != nil {
			return err
		}
		keyID, err := ensureEncryptionKey(ctx, q)
		if err != nil {
			return err
		}
		ct, err := s.env.Encrypt(keyID, []byte(hash))
		if err != nil {
			return err
		}
		sec, err := q.CreateSecret(ctx, sqlc.CreateSecretParams{
			ID: ids.New(), WorkspaceID: wsID, Name: secretNamePw + user.ID,
			Ciphertext: ct, KeyID: keyID, Scope: "credential",
		})
		if err != nil {
			return err
		}
		if _, err := q.CreateCredential(ctx, sqlc.CreateCredentialParams{
			ID: ids.New(), UserID: user.ID, Kind: "password", SecretID: &sec.ID,
		}); err != nil {
			return err
		}
		if _, err := q.UpsertMembership(ctx, sqlc.UpsertMembershipParams{
			ID: ids.New(), WorkspaceID: wsID, UserID: user.ID, Role: "owner",
		}); err != nil {
			return err
		}
		if _, err := s.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: wsID, ActorType: "system", ActorID: "bootstrap",
			Verb: "workspace.create", ObjectType: "workspace", ObjectID: wsID,
			Payload: map[string]string{"slug": ws.Slug},
		}); err != nil {
			return err
		}
		if _, err := s.chain.Append(ctx, tx, audit.AppendInput{
			WorkspaceID: wsID, ActorType: "user", ActorID: user.ID,
			Verb: "bootstrap.owner", ObjectType: "user", ObjectID: user.ID,
			Payload: map[string]string{"email": user.Email},
		}); err != nil {
			return err
		}
		bundle, err := s.issueSession(ctx, tx, q, user.ID)
		if err != nil {
			return err
		}
		refresh = bundle.RefreshToken
		return nil
	})
	if err != nil {
		return nil, err
	}
	access, err := s.i.Issue(userID, TypUser, "", AccessTTL)
	if err != nil {
		return nil, err
	}
	return &BootstrapResult{
		User:      UserView{ID: userID, Email: in.Email, Name: in.Name},
		Workspace: MembershipView{WorkspaceID: wsID, Slug: in.WorkspaceSlug, Role: "owner"},
		Bundle:    Bundle{AccessToken: access, TokenType: "Bearer", ExpiresIn: int64(AccessTTL.Seconds()), RefreshToken: refresh},
	}, nil
}

// ------------------------------------------------------------------ login family

// Login 校验口令并签发 access+refresh；失败只暴露一个错误（防用户枚举）。
func (s *Service) Login(ctx context.Context, email, password string) (*UserView, *Bundle, error) {
	if err := validateEmail(email); err != nil {
		return nil, nil, err
	}
	user, err := s.q.GetUserByEmail(ctx, strings.ToLower(email))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}
	missing := errors.Is(err, pgx.ErrNoRows)
	stored, err := s.storedPasswordHash(ctx, user.ID, missing)
	if err != nil {
		return nil, nil, err
	}
	ok, err := VerifyTimingSafe(password, stored, missing)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, ErrInvalidCredentials
	}

	// refresh session 与审计同事务；audit 落进用户第一个 membership 的 workspace。
	var bundle *Bundle
	err = s.ensureTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		b, err := s.issueSession(ctx, tx, q, user.ID)
		if err != nil {
			return err
		}
		bundle = b
		if ws, werr := s.primaryWorkspace(ctx, q, user.ID); werr == nil && ws != "" {
			_, aerr := s.chain.Append(ctx, tx, audit.AppendInput{
				WorkspaceID: ws, ActorType: "user", ActorID: user.ID,
				Verb: "auth.login", ObjectType: "user", ObjectID: user.ID,
			})
			return aerr
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	access, err := s.i.Issue(user.ID, TypUser, "", AccessTTL)
	if err != nil {
		return nil, nil, err
	}
	bundle.AccessToken = access
	bundle.TokenType = "Bearer"
	bundle.ExpiresIn = int64(AccessTTL.Seconds())
	u := UserView{ID: user.ID, Email: user.Email, Name: user.Name}
	return &u, bundle, nil
}

// storedPasswordHash 取用户密码密文并解密；missing=true 返回哑哈希占位保持时序。
func (s *Service) storedPasswordHash(ctx context.Context, userID string, missing bool) (string, error) {
	if missing {
		return dummyHash, nil
	}
	cred, err := s.q.GetPasswordCredential(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return dummyHash, nil // 无口令凭据（SSO-only），走等价耗时假失败
		}
		return "", err
	}
	if cred.SecretID == nil {
		return "", ErrInvalidCredentials
	}
	sec, err := s.q.GetSecretByID(ctx, *cred.SecretID)
	if err != nil {
		return "", ErrInvalidCredentials
	}
	pt, err := s.env.Decrypt(sec.KeyID, sec.Ciphertext)
	if err != nil {
		return "", fmt.Errorf("identity: password secret unreadable: %w", err)
	}
	return string(pt), nil
}

// issueSession 创建 refresh 会话（family=首会话 id），返回只含 refresh 的半成品 Bundle。
func (s *Service) issueSession(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, userID string) (*Bundle, error) {
	sessID := ids.New()
	raw := refreshPrefix + RandomToken()
	_, err := q.CreateAuthSession(ctx, sqlc.CreateAuthSessionParams{
		ID: sessID, UserID: userID, Family: sessID,
		TokenHash: HashToken(raw), ExpiresAt: time.Now().Add(RefreshTTL),
	})
	if err != nil {
		return nil, fmt.Errorf("identity: create session: %w", err)
	}
	return &Bundle{RefreshToken: raw, ExpiresAt: time.Now().Add(RefreshTTL)}, nil
}

// Refresh 轮换 refresh token；检测到已撤销 token 重放时撤销整个 family。
func (s *Service) Refresh(ctx context.Context, refreshToken string) (*Bundle, string, error) {
	row, err := s.q.GetAuthSessionByTokenHash(ctx, HashToken(refreshToken))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrInvalidRefresh
		}
		return nil, "", err
	}
	if row.RevokedAt != nil {
		// 重放：整族撤销（含合法持有者的当前会话）。
		if err := s.q.RevokeAuthSessionFamily(ctx, row.Family); err != nil {
			return nil, "", err
		}
		return nil, "", ErrInvalidRefresh
	}
	if time.Now().After(row.ExpiresAt) {
		return nil, "", ErrInvalidRefresh
	}
	var newRaw string
	err = s.ensureTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		if err := q.RevokeAuthSession(ctx, row.ID); err != nil {
			return err
		}
		sessID := ids.New()
		raw := refreshPrefix + RandomToken()
		if _, err := q.CreateAuthSession(ctx, sqlc.CreateAuthSessionParams{
			ID: sessID, UserID: row.UserID, Family: row.Family,
			TokenHash: HashToken(raw), ExpiresAt: time.Now().Add(RefreshTTL),
		}); err != nil {
			return err
		}
		newRaw = raw
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	access, err := s.i.Issue(row.UserID, TypUser, "", AccessTTL)
	if err != nil {
		return nil, "", err
	}
	return &Bundle{
		AccessToken: access, TokenType: "Bearer",
		ExpiresIn: int64(AccessTTL.Seconds()), RefreshToken: newRaw,
	}, row.UserID, nil
}

// Logout 撤销给定 refresh 会话；不存在/重复调用均幂等成功。
func (s *Service) Logout(ctx context.Context, userID, refreshToken string) error {
	row, err := s.q.GetAuthSessionByTokenHash(ctx, HashToken(refreshToken))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if err := s.q.RevokeAuthSession(ctx, row.ID); err != nil {
		return err
	}
	if ws, werr := s.primaryWorkspace(ctx, s.q, userID); werr == nil && ws != "" {
		return s.ensureTx(ctx, func(tx pgx.Tx, _ *sqlc.Queries) error {
			_, aerr := s.chain.Append(ctx, tx, audit.AppendInput{
				WorkspaceID: ws, ActorType: "user", ActorID: userID,
				Verb: "auth.logout", ObjectType: "user", ObjectID: userID,
			})
			return aerr
		})
	}
	return nil
}

// ------------------------------------------------------------------ lookups

func (s *Service) GetUser(ctx context.Context, userID string) (*UserView, error) {
	u, err := s.q.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoMembership
		}
		return nil, err
	}
	return &UserView{ID: u.ID, Email: u.Email, Name: u.Name}, nil
}

func (s *Service) Memberships(ctx context.Context, userID string) ([]MembershipView, error) {
	rows, err := s.q.ListMembershipsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]MembershipView, 0, len(rows))
	for _, m := range rows {
		out = append(out, MembershipView{WorkspaceID: m.WorkspaceID, Role: m.Role})
	}
	return out, nil
}

// RoleIn 返回用户在该 workspace 的角色；非成员返回 ("", ErrNoMembership)。
func (s *Service) RoleIn(ctx context.Context, userID, workspaceID string) (string, error) {
	if workspaceID == "" {
		return "", tenancy.ErrNoWorkspace
	}
	m, err := s.q.GetMembership(ctx, sqlc.GetMembershipParams{WorkspaceID: workspaceID, UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNoMembership
		}
		return "", err
	}
	return m.Role, nil
}

func (s *Service) primaryWorkspace(ctx context.Context, q *sqlc.Queries, userID string) (string, error) {
	rows, err := q.ListMembershipsByUser(ctx, userID)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[0].WorkspaceID, nil
}

// ------------------------------------------------------------------ helpers

func ensureEncryptionKey(ctx context.Context, q *sqlc.Queries) (string, error) {
	key, err := q.CreateEncryptionKey(ctx, sqlc.CreateEncryptionKeyParams{
		ID: ids.New(), Provider: keyProvider, KeyVersion: defaultKeyVer,
		Alg: "AES-256-GCM", Active: true,
	})
	if err == nil {
		return key.ID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) { // ON CONFLICT DO NOTHING -> 无返回行
		return "", err
	}
	found, gerr := q.GetEncryptionKey(ctx, sqlc.GetEncryptionKeyParams{Provider: keyProvider, KeyVersion: defaultKeyVer})
	if gerr != nil {
		return "", fmt.Errorf("identity: encryption key: %w", gerr)
	}
	return found.ID, nil
}

func checkPasswordPolicy(pw string) error {
	if len(pw) < PasswordMin {
		return fmt.Errorf("%w: password shorter than %d chars", ErrInvalidInput, PasswordMin)
	}
	if len(pw) > PasswordMax {
		return fmt.Errorf("%w: password longer than %d", ErrInvalidInput, PasswordMax)
	}
	if strings.TrimSpace(pw) == "" {
		return fmt.Errorf("%w: password blank", ErrInvalidInput)
	}
	return nil
}

func validateEmail(email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if len(email) == 0 || len(email) > emailDomainMax || strings.Count(email, "@") != 1 {
		return fmt.Errorf("%w: email", ErrInvalidInput)
	}
	at := strings.Index(email, "@")
	local, domain := email[:at], email[at+1:]
	if local == "" || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return fmt.Errorf("%w: email", ErrInvalidInput)
	}
	for _, r := range local + domain {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune(".+-_%", r)) {
			return fmt.Errorf("%w: email charset", ErrInvalidInput)
		}
	}
	return nil
}

// NormalizeEmail 统一小写去空白，所有入口（注册/邀请/登录）共用。
func NormalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

func validateSlug(slug string) error {
	if len(slug) < 3 || len(slug) > 40 {
		return fmt.Errorf("%w: slug length", ErrInvalidInput)
	}
	for _, r := range slug {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return fmt.Errorf("%w: slug charset", ErrInvalidInput)
		}
	}
	if slug[0] == '-' || slug[len(slug)-1] == '-' {
		return fmt.Errorf("%w: slug edges", ErrInvalidInput)
	}
	return nil
}
