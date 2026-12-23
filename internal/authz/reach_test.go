package authz

import (
	"testing"

	"github.com/superade/superade/internal/store/sqlc"
)

func ptr(s string) *string { return &s }

func policies() []sqlc.AgentReachPolicy {
	return []sqlc.AgentReachPolicy{
		{ID: "p1", RepoID: ptr("repo-1"), AllowCommands: []string{"go build", "go test ./..."}, DenyCommands: []string{"git:*"}},
		{ID: "p2", EnvScope: ptr("secrets")},
		{ID: "p3", RepoID: ptr("repo-2"), AllowCommands: []string{"npm:*"}},
	}
}

// 验收点：未授权 repo 不可达；授权 repo 可达；无策略行的 agent 一切不可达。
func TestReachRepo(t *testing.T) {
	d, err := ReachRepo(policies(), "repo-1")
	if err != nil || !d.Allowed {
		t.Fatalf("granted repo denied: %v %s", err, d.Reason)
	}
	if d, _ := ReachRepo(policies(), "repo-9"); d.Allowed {
		t.Fatal("ungranted repo must be denied")
	}
	if d, _ := ReachRepo(nil, "repo-1"); d.Allowed {
		t.Fatal("no policy rows must deny by default")
	}
}

// 验收点：未授权 secret 不可达（env_scope=secrets 才放行）。
func TestReachSecret(t *testing.T) {
	if d, _ := ReachEnvScope(policies(), "secrets"); !d.Allowed {
		t.Fatal("agent with secrets scope should be allowed")
	}
	if d, _ := ReachEnvScope([]sqlc.AgentReachPolicy{{ID: "x", RepoID: ptr("repo-1")}}, "secrets"); d.Allowed {
		t.Fatal("agent without secrets scope must be denied")
	}
	if d, _ := ReachEnvScope(nil, "secrets"); d.Allowed {
		t.Fatal("default deny for empty policies")
	}
}

func TestReachCommand(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{"go build", true},
		{"go test ./...", true},
		{"git push origin main", false}, // deny 前缀命中
		{"git", false},                  // deny "git:*" 精确覆盖裸命令
		{"npm install", true},           // allow 前缀
		{"curl evil.com", false},        // 无授权
	}
	for _, c := range cases {
		d, err := ReachCommand(policies(), c.cmd)
		if err != nil {
			t.Fatalf("ReachCommand(%q): %v", c.cmd, err)
		}
		if d.Allowed != c.want {
			t.Fatalf("ReachCommand(%q) allowed=%v want %v (%s)", c.cmd, d.Allowed, c.want, d.Reason)
		}
	}
}

func TestMatchCommand(t *testing.T) {
	if !MatchCommand("git:*", "git commit -m x") {
		t.Fatal("prefix wildcard failed")
	}
	if !MatchCommand("git:*", "git") {
		t.Fatal("bare command should match wildcard")
	}
	if MatchCommand("git:*", "github-cli") {
		t.Fatal("prefix must align on token boundary")
	}
	if MatchCommand("go build", "go builds") {
		t.Fatal("exact pattern leaked")
	}
}

func TestDecideInvoke(t *testing.T) {
	members := InvokeACL{}
	if d := members.DecideInvoke(userSub("member")); !d.Allowed {
		t.Fatal("members mode should allow member")
	}
	if d := members.DecideInvoke(userSub("readonly")); d.Allowed {
		t.Fatal("readonly must not invoke")
	}
	list := InvokeACL{Mode: "allowlist", Users: []string{"other"}, Agents: []string{"a1"}}
	if d := list.DecideInvoke(userSub("owner")); d.Allowed {
		t.Fatal("owner outside allowlist must be denied (可见≠可调用)")
	}
	if d := list.DecideInvoke(agentSub()); !d.Allowed {
		t.Fatal("listed agent should be allowed")
	}
	if _, err := ParseInvokeACL([]byte(`{"mode":"bogus"}`)); err == nil {
		t.Fatal("unknown mode must error (no silent open)")
	}
	if _, err := ParseInvokeACL([]byte(`not-json`)); err == nil {
		t.Fatal("malformed acl must error")
	}
	acl, err := ParseInvokeACL(nil)
	if err != nil || acl.Mode != "members" {
		t.Fatalf("empty acl default: %+v %v", acl, err)
	}
}
