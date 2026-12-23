package identity

import (
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func newIssuer(t *testing.T) *TokenIssuer {
	t.Helper()
	ti, err := NewTokenIssuer([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return ti
}

func TestTokenRoundTrip(t *testing.T) {
	ti := newIssuer(t)
	tok, err := ti.Issue("user-1", TypUser, "", AccessTTL)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ti.Parse(tok)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if c.Subject != "user-1" || c.Typ != TypUser {
		t.Fatalf("claims mismatch: %+v", c)
	}
}

func TestExpiredRejected(t *testing.T) {
	ti := newIssuer(t)
	tok, err := ti.Issue("user-1", TypUser, "", -time.Minute)
	if err == nil {
		// Issue 拒绝非正 TTL；万一签发成功也要被 Parse 拒绝。
		if _, perr := ti.Parse(tok); perr == nil {
			t.Fatal("expired token accepted")
		}
		return
	}
	if err.Error() == "" {
		t.Fatal("expected error")
	}
}

// 算法混淆攻击：unsigned alg=none / 换 HS512 必须被拒（ValidMethods 钉死）。
func TestAlgConfusionRejected(t *testing.T) {
	ti := newIssuer(t)
	key := []byte(strings.Repeat("k", 32))

	noneClaims := Claims{RegisteredClaims: jwt.RegisteredClaims{
		Issuer: Issuer, Subject: "attacker", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}, Typ: TypUser}
	noneTok := jwt.NewWithClaims(jwt.SigningMethodNone, noneClaims)
	s, err := noneTok.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ti.Parse(s); err == nil {
		t.Fatal("alg=none token accepted")
	}

	hs512 := jwt.NewWithClaims(jwt.SigningMethodHS512, noneClaims)
	s2, err := hs512.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ti.Parse(s2); err == nil {
		t.Fatal("HS512 token accepted under HS256-only parser")
	}

	// 篡改签名。
	tok, _ := ti.Issue("user-1", TypUser, "", time.Hour)
	bad := tok[:len(tok)-2] + "xx"
	if _, err := ti.Parse(bad); err == nil {
		t.Fatal("tampered signature accepted")
	}
}

func TestAgentTokenShape(t *testing.T) {
	ti := newIssuer(t)
	if _, err := ti.Issue("a1", TypAgent, "", time.Hour); err == nil {
		t.Fatal("agent token without workspace must fail")
	}
	tok, err := ti.Issue("a1", TypAgent, "ws1", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c, err := ti.Parse(tok)
	if err != nil || c.Workspace != "ws1" || c.Typ != TypAgent {
		t.Fatalf("agent token parse: %+v %v", c, err)
	}
	// 错误 issuer。
	other := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
		RegisteredClaims: jwt.RegisteredClaims{Issuer: "evil", Subject: "x", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))},
		Typ:              TypUser,
	})
	s, _ := other.SignedString([]byte(strings.Repeat("k", 32)))
	if _, err := ti.Parse(s); err == nil {
		t.Fatal("foreign issuer accepted")
	}
}

func TestPasswordHashVerify(t *testing.T) {
	h, err := HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=65536,t=3,p=1$") {
		t.Fatalf("unexpected encoding: %s", h)
	}
	ok, err := VerifyPassword("correct-horse-battery", h)
	if err != nil || !ok {
		t.Fatalf("verify ok=%v err=%v", ok, err)
	}
	ok, err = VerifyPassword("wrong-password-1234", h)
	if err != nil || ok {
		t.Fatalf("wrong password must fail: ok=%v err=%v", ok, err)
	}
}

func TestPasswordPolicy(t *testing.T) {
	if _, err := HashPassword("short1"); err == nil {
		t.Fatal("short password accepted")
	}
	if _, err := HashPassword(strings.Repeat("a", PasswordMax+1)); err == nil {
		t.Fatal("oversized password accepted (memory amplification risk)")
	}
	if _, err := VerifyPassword("x", "garbage"); err == nil {
		t.Fatal("malformed hash must error, not report mismatch")
	}
}

func TestRandomTokenUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		tok := RandomToken()
		if seen[tok] {
			t.Fatal("collision in random tokens")
		}
		seen[tok] = true
	}
}
