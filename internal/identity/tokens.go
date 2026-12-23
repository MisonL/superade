package identity

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Token 类型（claims.typ）。可见≠可调用：agent token 在服务端只会拿到受限 Subject。
const (
	TypUser  = "user"
	TypAgent = "agent"
)

// 默认 TTL（SPEC-P1-03 §7 精神：短期凭据 + 可续）。
const (
	AccessTTL         = 15 * time.Minute
	RefreshTTL        = 30 * 24 * time.Hour
	AgentTokenDefault = 24 * time.Hour
	AgentTokenMax     = 30 * 24 * time.Hour
	Issuer            = "superade"
)

// Claims 是访问令牌载荷。角色不进 claims——每请求回源 membership 表（防旧 token 带旧权）。
type Claims struct {
	jwt.RegisteredClaims
	Typ       string `json:"typ"`
	Workspace string `json:"ws,omitempty"` // 仅 agent token 必填：agent 固定归属一个 workspace
}

// TokenIssuer 签发/校验 HS256 访问令牌。校验固定 ValidMethods，杜绝算法混淆。
type TokenIssuer struct {
	key []byte
}

func NewTokenIssuer(key []byte) (*TokenIssuer, error) {
	if len(key) < 32 {
		return nil, errors.New("identity: jwt key shorter than 32 bytes")
	}
	return &TokenIssuer{key: append([]byte(nil), key...)}, nil
}

func (ti *TokenIssuer) Issue(subjectID, typ, workspace string, ttl time.Duration) (string, error) {
	if subjectID == "" || (typ != TypUser && typ != TypAgent) {
		return "", errors.New("identity: bad token parameters")
	}
	if typ == TypAgent && workspace == "" {
		return "", errors.New("identity: agent token requires workspace")
	}
	if ttl <= 0 {
		return "", errors.New("identity: non-positive token ttl")
	}
	now := time.Now()
	claims := Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    Issuer,
			Subject:   subjectID,
			ID:        RandomToken(),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
		Typ:       typ,
		Workspace: workspace,
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(ti.key)
}

// Parse 校验签名与过期，返回 claims；任何不合法都拒绝（包括 typ 非法、ws 缺失的 agent）。
func (ti *TokenIssuer) Parse(tokenString string) (*Claims, error) {
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"HS256"}),
		jwt.WithIssuer(Issuer),
		jwt.WithExpirationRequired(),
	)
	claims := &Claims{}
	tok, err := parser.ParseWithClaims(tokenString, claims, func(t *jwt.Token) (any, error) {
		return ti.key, nil
	})
	if err != nil {
		return nil, fmt.Errorf("identity: parse token: %w", err)
	}
	if !tok.Valid {
		return nil, errors.New("identity: invalid token")
	}
	switch claims.Typ {
	case TypUser:
	case TypAgent:
		if claims.Workspace == "" {
			return nil, errors.New("identity: agent token missing workspace")
		}
	default:
		return nil, fmt.Errorf("identity: unknown token typ %q", claims.Typ)
	}
	return claims, nil
}

// RandomToken 生成 32 字节随机数的 base64url 表示（refresh/邀请 token 用）。
func RandomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("identity: entropy source failed: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// HashToken 计算 refresh token 的存储形态（sha256；明文不落库）。
func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// TokenEqual 比较两个不透明 token（防时序侧信道）。
func TokenEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
