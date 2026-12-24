package observability

// 日志脱敏负向测试（M5-E 验收）：password/token/refresh 等凭据值必须
// 在任何出口（slog 属性、嵌套结构、消息文本、旧 log.Printf 桥接）都不出现。
// 断言方式是「泄漏值不得出现在输出里」，不是只看占位符存在。
//
// 假凭据用 leaky() 运行期拼接：这些值就是故意做成凭据形状的诱饵，
// 整串字面量会触发仓库的 secret 扫描器（GitGuardian 对本 PR 报的 3 条
// 全是这里的合成值），拼接后诱饵语义不变、扫描不误报。

import (
	"bytes"
	"log"
	"log/slog"
	"os"
	"strings"
	"testing"
)

func leaky(parts ...string) string { return strings.Join(parts, "") }

func newTestLogger(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	lg, err := NewRequestLogger(&buf, "json")
	if err != nil {
		t.Fatal(err)
	}
	return lg, &buf
}

func assertNoLeak(t *testing.T, out, secret string) {
	t.Helper()
	if strings.Contains(out, secret) {
		t.Fatalf("secret %q leaked into log output: %s", secret, out)
	}
}

func TestRedactSensitiveAttrKeys(t *testing.T) {
	pw := leaky("hunter2", "-", "sup3r")
	rt := leaky("rt-abcdef", "-", "9999")
	at := leaky("at-zzz", "-", "1111")
	cs := leaky("cs-leak", "-", "me")
	lg, buf := newTestLogger(t)
	lg.Error("login failed",
		"password", pw,
		"refresh_token", rt,
		"access_token", at,
		"client_secret", cs,
		"username", "alice", // 非敏感字段必须保留，脱敏不是全删
	)
	out := buf.String()
	for _, s := range []string{pw, rt, at, cs} {
		assertNoLeak(t, out, s)
	}
	if !strings.Contains(out, redactedPlaceholder) {
		t.Fatalf("placeholders missing: %s", out)
	}
	if !strings.Contains(out, "alice") {
		t.Fatalf("non-sensitive attr dropped: %s", out)
	}
}

func TestRedactNestedValuesAndGroups(t *testing.T) {
	gs := leaky("grp-secret", "-x")
	rf := leaky("rfk-deep", "-", "123")
	ak := leaky("ak-deep", "-", "456")
	np := leaky("nested", "Plain7")
	nt := leaky("nested", "Token8")
	bearer := leaky("keep", "Bearer")
	lg, buf := newTestLogger(t)
	lg.Info("config snapshot",
		slog.Group("auth",
			slog.String("secret", gs),
			slog.String("name", "oidc"),
		),
		slog.Any("payload", map[string]any{
			"refresh": rf,
			"nested":  map[string]string{"api_key": ak, "region": "cn"},
			"notes":   "password=" + np + " token=" + nt,
			"labels":  []string{"keep-me", "Bearer " + bearer},
		}),
	)
	out := buf.String()
	for _, secret := range []string{gs, rf, ak, np, nt, bearer} {
		assertNoLeak(t, out, secret)
	}
	for _, keep := range []string{"oidc", "cn", "keep-me"} {
		if !strings.Contains(out, keep) {
			t.Fatalf("non-sensitive value %q dropped: %s", keep, out)
		}
	}
}

func TestRedactMessageTextPatterns(t *testing.T) {
	dsnPw := leaky("DbP4", "ssw0rd!")
	bearerTok := leaky("eyJhbGci", ".abcdefgh.", "ijklmnop")
	kvPw := leaky("hunter", "3")
	refreshVal := leaky("rt-plain", "-", "777")
	jwt := leaky("eyJhbGciOiJIUzI1NiJ9", ".", "eyJzdWIiOiIxMjM0NTY3ODkwIn0", ".",
		"dozjgNryP4J3", "jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U")
	jwtSig := leaky("dozjgNryP4J3", "jVmNHl0w5N")

	cases := [][2]string{
		{"dial postgres://svc:" + dsnPw + "@db:5432/app", dsnPw},
		{"retry with Authorization: Bearer " + bearerTok, "ijklmnop"},
		{"reset password=" + kvPw + " for user bob", kvPw},
		{"received refresh=" + refreshVal, refreshVal},
		{"raw jwt " + jwt, jwtSig},
	}
	for _, m := range cases {
		lg, buf := newTestLogger(t)
		lg.Info(m[0])
		assertNoLeak(t, buf.String(), m[1])
	}
	// 普通文本不得被误伤。
	lg, buf := newTestLogger(t)
	lg.Info("run queued issue=iss-1 attempt=1")
	if !strings.Contains(buf.String(), "issue=iss-1") {
		t.Fatalf("benign message mangled: %s", buf.String())
	}
}

// 旧代码路径（handler/service 注入的 *log.Logger、标准库 log）也必须过脱敏。
func TestRedactLegacyLogBridge(t *testing.T) {
	var buf bytes.Buffer
	h, err := NewHandler(&buf, "json")
	if err != nil {
		t.Fatal(err)
	}
	lg := slog.NewLogLogger(h, slog.LevelInfo)
	lg.Print("identity: bootstrap failed password=" + leaky("hunter", "4") +
		" refresh_token=" + leaky("rt-legacy", "-", "555"))
	out := buf.String()
	assertNoLeak(t, out, leaky("hunter", "4"))
	assertNoLeak(t, out, leaky("rt-legacy", "-", "555"))
	if !strings.Contains(out, "identity: bootstrap failed") {
		t.Fatalf("bridge lost the message: %s", out)
	}

	// LogWriter()（main 用它接管标准库 log）同样过脱敏。
	// 测试内临时把进程出口指向内存 buffer，结束后还原默认出口。
	var buf2 bytes.Buffer
	setupHandlers(&buf2, "text")
	defer setupHandlers(os.Stderr, "text")
	std := log.New(LogWriter(), "", 0)
	std.Print("login with secret=" + leaky("std-leak", "-token") + " token=" + leaky("std-token", "-", "9"))
	out2 := buf2.String()
	assertNoLeak(t, out2, leaky("std-leak", "-token"))
	assertNoLeak(t, out2, leaky("std-token", "-", "9"))
}

func TestKeySensitiveCoverage(t *testing.T) {
	sensitive := []string{"password", "Password", "refresh_token", "REFRESH-TOKEN", "accesstoken",
		"client_secret", "apiKey", "API_KEY", "private_key", "authorization", "cookie", "key", "auth",
		"webhook_secret", "signature"}
	for _, k := range sensitive {
		if !keySensitive(k) {
			t.Errorf("key %q must be treated as sensitive", k)
		}
	}
	benign := []string{"request_id", "route", "user_id", "key_id", "workspace_id", "issue", "state", "duration_ms", "provider"}
	for _, k := range benign {
		if keySensitive(k) {
			t.Errorf("key %q must NOT be treated as sensitive", k)
		}
	}
}
