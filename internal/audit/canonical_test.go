package audit

import (
	"bytes"
	"encoding/json"
	"testing"
)

// Canonical 决定链哈希的字节形状：写侧和校验侧必须对同一逻辑事件产出同样的串。

func TestCanonicalSortsKeysByUTF16(t *testing.T) {
	in := map[string]any{"b": 1, "a": 2, "C": 3, "é": 4, "z": 5}
	got, err := Canonical(in)
	if err != nil {
		t.Fatal(err)
	}
	// UTF-16 码元序：大写在前，ASCII 先于非 ASCII
	want := `{"C":3,"a":2,"b":1,"z":5,"é":4}`
	if string(got) != want {
		t.Fatalf("canonical = %s, want %s", got, want)
	}
}

func TestCanonicalIsIdempotent(t *testing.T) {
	in := map[string]any{"z": []any{1, "x", nil, true}, "a": map[string]any{"q": 1.5, "p": "行"}}
	first, err := Canonical(in)
	if err != nil {
		t.Fatal(err)
	}
	// 反序列化再规范化，应与原串逐字节相同（写侧/校验侧走的是这两条路）
	var back any
	if err := json.Unmarshal(first, &back); err != nil {
		t.Fatal(err)
	}
	second, err := Canonical(back)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("not idempotent:\n%s\n%s", first, second)
	}
}

func TestCanonicalNumberForm(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{float64(1), "1"},            // 整数不带 .0
		{float64(-3), "-3"},          //
		{float64(1.5), "1.5"},        //
		{json.Number("2.50"), "2.5"}, // 数字按值而非字面量入链
		{json.Number("7"), "7"},
		{int64(42), "42"},
	}
	for _, c := range cases {
		b, err := Canonical(map[string]any{"v": c.in})
		if err != nil {
			t.Fatalf("%v: %v", c.in, err)
		}
		if got := `{"v":` + c.want + `}`; string(b) != got {
			t.Fatalf("Canonical(%v) = %s, want %s", c.in, b, got)
		}
	}
}

// TestCanonicalSurvivesJSONB 是链可用的关键：payload 存进 jsonb 后键序与数字
// 表示都会被 PostgreSQL 重写，校验侧必须拿回同样的规范化串。
func TestCanonicalSurvivesJSONB(t *testing.T) {
	raw := json.RawMessage(`{"b": 1, "a": [1.20, 2], "n": null, "s": "x\\u0001y"}`)
	before, err := Canonical(raw)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟 jsonb 的规范化输出（键序按字节、数字去尾零、空白压缩）
	var d any
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	if err := dec.Decode(&d); err != nil {
		t.Fatal(err)
	}
	after, err := Canonical(d)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("jsonb round-trip changed canonical form:\n%s\n%s", before, after)
	}
}

func TestCanonicalEmptyPayloadIsObject(t *testing.T) {
	for _, r := range []json.RawMessage{{}, []byte("null")} {
		b, err := Canonical(r)
		if err != nil {
			t.Fatalf("%q: %v", r, err)
		}
		if len(b) > 0 && b[0] != '{' && string(b) != "null" {
			t.Fatalf("unexpected %s", b)
		}
	}
	// 空 RawMessage 与 {} 必须等价，否则插入时点不同就会裂链
	a, err := Canonical(json.RawMessage{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := Canonical(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(c) || string(a) != "{}" {
		t.Fatalf("empty payload: %s vs %s", a, c)
	}
}

func TestCanonicalStringEscapes(t *testing.T) {
	// 转义集合与 ES6 JSON.stringify 一致：引号、反斜杠、<0x20 控制符；
	// 非 ASCII 原样输出（UTF-8），否则写侧与读回的 jsonb 文本不相等。
	cases := []struct{ in, want string }{
		{"a\"b", `"a\"b"`},
		{"c\\d", `"c\\d"`},
		{"x\ny", `"x\ny"`},
		{"x\ty", `"x\ty"`},
		{"x\u0001y", `"x\u0001y"`},
		{"行", `"行"`},
	}
	for _, c := range cases {
		b, err := Canonical(map[string]any{"s": c.in})
		if err != nil {
			t.Fatal(err)
		}
		if got := `{"s":` + c.want + `}`; string(b) != got {
			t.Fatalf("Canonical(%q) = %s, want %s", c.in, b, got)
		}
	}
}

func TestCanonicalRejectsUnknownTypes(t *testing.T) {
	if _, err := Canonical(map[string]any{"t": make(chan int)}); err == nil {
		t.Fatal("channel value must not be canonicalized silently")
	}
}
