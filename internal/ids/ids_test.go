package ids

import (
	"sort"
	"testing"
)

func TestNewShapeAndUniqueness(t *testing.T) {
	seen := make(map[string]bool, 2000)
	for i := 0; i < 2000; i++ {
		id := New()
		if !Valid(id) {
			t.Fatalf("invalid id %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

// TestNewSortableWithinMillis 锁住同毫秒单调递增：run/issue 的排序依赖它。
func TestNewSortableWithinMillis(t *testing.T) {
	out := make([]string, 200)
	for i := range out {
		out[i] = New()
	}
	if !sort.StringsAreSorted(out) {
		t.Fatalf("ids generated in order are not sortable: %v", out[:5])
	}
}

func TestValidRejectsBadShape(t *testing.T) {
	for _, bad := range []string{"", "0", "0123456789ABCDEFGHIJKLMNOPQRS", "0123456789ABCDEFGHIJKLMNOPQO"} {
		if Valid(bad) {
			t.Errorf("Valid(%q) should be false", bad)
		}
	}
	if !Valid("0123456789abcdefghjkmnpqrs") {
		t.Error("lowercase form should be accepted")
	}
}
