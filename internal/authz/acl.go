package authz

import (
	"encoding/json"
	"errors"
)

// InvokeACL 是 agent.invoke_acl 的 JSONB 形态（自拟格式，ADR-017 §7：可见≠可调用）：
//
//	{"mode": "members" | "allowlist", "users": ["<user_id>"], "agents": ["<agent_id>"]}
//
// 空对象/NULL = members 模式（workspace 成员级默认）。allowlist 模式仅列出的身份可调用。
type InvokeACL struct {
	Mode   string   `json:"mode"`
	Users  []string `json:"users"`
	Agents []string `json:"agents"`
}

// ParseInvokeACL 解析存储值；非法 JSON 报错（宁可拒绝服务，不可默认放开）。
func ParseInvokeACL(raw []byte) (InvokeACL, error) {
	var acl InvokeACL
	if len(raw) == 0 {
		acl.Mode = "members"
		return acl, nil
	}
	if err := json.Unmarshal(raw, &acl); err != nil {
		return acl, errors.New("authz: malformed invoke_acl json")
	}
	switch acl.Mode {
	case "", "members":
		acl.Mode = "members"
	case "allowlist":
		// allowlist 保留显式名单语义（空名单 = 无人可调）。
	default:
		return acl, errors.New("authz: unknown invoke_acl mode " + acl.Mode)
	}
	return acl, nil
}

// DecideInvoke 判定 actor 能否调用/指派目标 agent。subject 已完成 workspace 对齐检查。
func (acl InvokeACL) DecideInvoke(s Subject) Decision {
	if acl.Mode == "" || acl.Mode == "members" {
		// members 模式下仍要求最低成员级（readonly 不可派活；agent/system 视为 member 基线）。
		if s.Role() == "" || s.Role() == "readonly" {
			return deny("invoke requires member level")
		}
		return allow("members mode")
	}
	switch s.ActorType {
	case "user":
		for _, id := range acl.Users {
			if id == s.ActorID {
				return allow("allowlist user")
			}
		}
	case "agent":
		for _, id := range acl.Agents {
			if id == s.ActorID {
				return allow("allowlist agent")
			}
		}
	case "system":
		return allow("system bypass")
	}
	return deny("not in invoke allowlist")
}
