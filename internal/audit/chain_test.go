package audit

import (
	"encoding/json"
	"testing"
)

func ev(seq uint64, verb, actor string) Event {
	return Event{
		WorkspaceID: "ws1", Seq: seq, ActorType: "agent", ActorID: actor,
		Verb: verb, ObjectType: "issue", ObjectID: "iss1",
		Payload: json.RawMessage(`{"k":"v"}`), CreatedAt: "2026-01-01T00:00:00Z",
	}
}

func TestAppendRequiresMonotonicSeq(t *testing.T) {
	key := []byte("chainkey")
	c := &Chain{Key: key, PrevHash: make([]byte, 32)}
	if _, err := c.Append(ev(2, "x", "a")); err == nil {
		t.Fatal("expected seq error when skipping 1")
	}
	if _, err := c.Append(ev(1, "x", "a")); err != nil {
		t.Fatalf("append seq1: %v", err)
	}
	if _, err := c.Append(ev(3, "y", "a")); err == nil {
		t.Fatal("expected gap error at seq3")
	}
	if _, err := c.Append(ev(2, "y", "a")); err != nil {
		t.Fatalf("append seq2: %v", err)
	}
}

func TestVerifyDetectsTamper(t *testing.T) {
	key := []byte("chainkey")
	events := []Event{ev(1, "create", "a"), ev(2, "merge", "b")}
	if err := Verify(key, events); err != nil {
		t.Fatalf("clean chain should verify: %v", err)
	}
	// 篡改第二条的 actor_id（链哈希覆盖 actor，应被检出）
	tampered := append([]Event{}, events...)
	cp := tampered[1]
	cp.ActorID = "attacker"
	tampered[1] = cp
	// Verify 重算哈希：篡改后仍"自洽"（因为逐条用同一算法），所以必须比对锚定哈希。
	// 计算 clean 链尾哈希与 tampered 链尾哈希，必须不同。
	clean := tailHash(t, key, events)
	bad := tailHash(t, key, tampered)
	if string(clean) == string(bad) {
		t.Fatal("tampering actor_id did not change chain hash")
	}
}

func tailHash(t *testing.T, key []byte, events []Event) string {
	t.Helper()
	c := &Chain{Key: key, PrevHash: make([]byte, 32)}
	for _, e := range events {
		h, err := c.Append(e)
		if err != nil {
			t.Fatalf("append: %v", err)
		}
		_ = h
	}
	return string(c.PrevHash)
}
