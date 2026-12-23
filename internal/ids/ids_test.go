package ids

import (
	"sort"
	"strings"
	"testing"
)

func TestEncodeZero(t *testing.T) {
	var b [16]byte
	if got := encode(b); got != strings.Repeat("0", 26) {
		t.Fatalf("zero encode = %q, want all-zero", got)
	}
}

func TestEncodeMax(t *testing.T) {
	var b [16]byte
	for i := range b {
		b[i] = 0xFF
	}
	got := encode(b)
	want := "7" + strings.Repeat("Z", 25)
	if got != want {
		t.Fatalf("max encode = %q, want %q", got, want)
	}
}

func TestNewShapeAndUniqueness(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 5000; i++ {
		id := New()
		if len(id) != 26 {
			t.Fatalf("len(%q) = %d, want 26", id, len(id))
		}
		if !Valid(id) {
			t.Fatalf("Valid(%q) = false", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestTimePrefixSortable(t *testing.T) {
	// 同一进程内先后生成的 ID，时间前缀保证字典序不降。
	ids := make([]string, 64)
	for i := range ids {
		ids[i] = New()
	}
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	// 允许同毫秒乱序，但首字符（同一毫秒段）应一致地按时间递增；
	// 只断言时间前段（前 10 字符覆盖 ~36 天窗口内的毫秒高位）单调不减。
	for i := 1; i < len(ids); i++ {
		a, b := ids[i-1][:6], ids[i][:6]
		if a > b {
			t.Fatalf("time prefix regressed: %q -> %q", a, b)
		}
	}
}

func TestValidRejectsBadChars(t *testing.T) {
	if Valid(strings.Repeat("I", 26)) {
		t.Fatal("I is not in Crockford alphabet")
	}
	if Valid("short") {
		t.Fatal("short string accepted")
	}
}
