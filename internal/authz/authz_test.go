package authz

import "testing"

func TestOnlyUserCanDone(t *testing.T) {
	if err := RequireDone(Subject{ActorType: "agent"}); err == nil {
		t.Fatal("agent must not be allowed to set done")
	}
	if err := RequireDone(Subject{ActorType: "user"}); err != nil {
		t.Fatalf("user should be allowed: %v", err)
	}
}

func TestOverrideAdminOrOwner(t *testing.T) {
	if err := RequireOverride(Subject{ActorType: "user", IsAdmin: true}); err != nil {
		t.Errorf("admin override: %v", err)
	}
	if err := RequireOverride(Subject{ActorType: "user", IsOwner: true}); err != nil {
		t.Errorf("owner override: %v", err)
	}
	if err := RequireOverride(Subject{ActorType: "user", IsAdmin: false, IsOwner: false}); err == nil {
		t.Error("plain member must not override")
	}
}
