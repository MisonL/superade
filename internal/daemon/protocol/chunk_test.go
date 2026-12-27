package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func hashOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func TestSplitEventChunksNoopWhenUnderLimit(t *testing.T) {
	raw := []byte(`{"text":"small"}`)
	if got := SplitEventChunks("assistant", raw, 0); got != nil {
		t.Fatalf("未超限不应分块: %+v", got)
	}
}

func TestSplitEventChunksRoundTripAndHashes(t *testing.T) {
	// 300KiB ASCII 原文（> 256KiB 上限）：应分成若干块，拼接等于原文，不截断。
	raw := []byte(`{"text":"` + strings.Repeat("a", 300*1024) + `"}`)
	chunks := SplitEventChunks("assistant", raw, MaxEventPayloadBytes)
	if len(chunks) == 0 {
		t.Fatal("超限事件应分块")
	}
	if len(chunks) > MaxEventChunks {
		t.Fatalf("块数超过上限: %d", len(chunks))
	}
	var joined bytes.Buffer
	for i, ch := range chunks {
		payload, err := ch.Payload()
		if err != nil {
			t.Fatalf("chunk payload: %v", err)
		}
		if len(payload) > MaxEventPayloadBytes {
			t.Fatalf("第 %d 块编码后 %d 字节，超过上限 %d", i, len(payload), MaxEventPayloadBytes)
		}
		if ch.Meta.Index != i || ch.Meta.Count != len(chunks) {
			t.Fatalf("meta 序号/总数错: %+v (块数 %d)", ch.Meta, len(chunks))
		}
		if ch.Meta.Kind != "assistant" || ch.Meta.TotalBytes != len(raw) {
			t.Fatalf("meta 字段错: %+v", ch.Meta)
		}
		if ch.Meta.FullSHA256 != hashOf(raw) {
			t.Fatalf("full_sha256 应为原文哈希")
		}
		if ch.Meta.Truncated {
			t.Fatalf("300KiB 原文应能完整装进 %d 块，不该截断", MaxEventChunks)
		}
		if err := ValidateChunk(ch.Meta, MaxEventPayloadBytes); err != nil {
			t.Fatalf("自产分块应通过校验: %v", err)
		}
		joined.WriteString(ch.Text)
	}
	if joined.Len() != len(raw) {
		t.Fatalf("拼接长度 %d != 原文 %d", joined.Len(), len(raw))
	}
	if !bytes.Equal(joined.Bytes(), raw) {
		t.Fatal("拼接内容应逐字节等于原文")
	}
	if chunks[0].Meta.KeptBytes != len(raw) || chunks[0].Meta.KeptSHA256 != hashOf(raw) {
		t.Fatalf("kept 应等于全文: kept=%d/%d", chunks[0].Meta.KeptBytes, len(raw))
	}
}

func TestSplitEventChunksTruncatesBeyondCapAndKeepsEvidence(t *testing.T) {
	// 1.5MiB 原文：8×64KiB 装不下 → 必须截断，但 full_sha256 仍是全文哈希。
	raw := []byte(`{"text":"` + strings.Repeat("0123456789", 150*1024) + `"}`)
	chunks := SplitEventChunks("result", raw, MaxEventPayloadBytes)
	if len(chunks) != MaxEventChunks {
		t.Fatalf("应打满块数上限 %d，实际 %d", MaxEventChunks, len(chunks))
	}
	meta := chunks[0].Meta
	if !meta.Truncated {
		t.Fatal("1.5MiB 原文应标 truncated")
	}
	if meta.TotalBytes != len(raw) {
		t.Fatalf("total_bytes=%d want %d", meta.TotalBytes, len(raw))
	}
	if meta.KeptBytes >= meta.TotalBytes {
		t.Fatalf("截断后 kept(%d) 必须小于 total(%d)", meta.KeptBytes, meta.TotalBytes)
	}
	if meta.FullSHA256 != hashOf(raw) {
		t.Fatal("full_sha256 必须是切块前全文的哈希")
	}
	var joined bytes.Buffer
	for _, ch := range chunks {
		joined.WriteString(ch.Text)
	}
	if joined.Len() != meta.KeptBytes {
		t.Fatalf("kept_bytes(%d) 应等于实际保留正文(%d)", meta.KeptBytes, joined.Len())
	}
	if meta.KeptSHA256 != hashOf(joined.Bytes()) {
		t.Fatal("kept_sha256 应是实际保留正文拼接后的哈希")
	}
	if !bytes.HasPrefix(raw, joined.Bytes()) {
		t.Fatal("保留正文应是原文的完整前缀")
	}
	if err := ValidateChunk(meta, MaxEventPayloadBytes); err != nil {
		t.Fatalf("截断形态应通过校验: %v", err)
	}
	// 未截断却 kept<total 要被拒。
	bad := meta
	bad.Truncated = false
	if err := ValidateChunk(bad, MaxEventPayloadBytes); err == nil {
		t.Fatal("未标 truncated 但 kept<total 应校验失败")
	}
}

func TestSplitEventChunksRuneBoundaryAndHTMLInflation(t *testing.T) {
	// 中文 + 大量 <（Go 默认 JSON 转义把 < 写成 <，膨胀 6 倍）：
	// 每块既是合法 UTF-8，编码后又不超过上限。
	raw := []byte(`{"text":"` + strings.Repeat("中文输出<", 60*1024) + `"}`)
	chunks := SplitEventChunks("assistant", raw, MaxEventPayloadBytes)
	if len(chunks) == 0 {
		t.Fatal("应分块")
	}
	var joined bytes.Buffer
	for i, ch := range chunks {
		payload, err := ch.Payload()
		if err != nil {
			t.Fatalf("chunk payload: %v", err)
		}
		if len(payload) > MaxEventPayloadBytes {
			t.Fatalf("第 %d 块编码后 %d 字节超过上限（转义膨胀没被收敛）", i, len(payload))
		}
		if !utf8.ValidString(ch.Text) {
			t.Fatalf("第 %d 块不是合法 UTF-8（按字节硬切了多字节字符）", i)
		}
		joined.WriteString(ch.Text)
	}
	if !bytes.HasPrefix(raw, joined.Bytes()) {
		t.Fatal("保留正文应是原文前缀")
	}
	if !utf8.Valid(joined.Bytes()) {
		t.Fatal("拼接结果必须是合法 UTF-8")
	}
	if chunks[0].Meta.KeptSHA256 != hashOf(joined.Bytes()) {
		t.Fatal("kept_sha256 应与保留正文一致")
	}
	if len(joined.Bytes()) != chunks[0].Meta.KeptBytes {
		t.Fatalf("kept_bytes(%d) 应等于实际保留正文(%d)", chunks[0].Meta.KeptBytes, joined.Len())
	}
	if err := ValidateChunk(chunks[0].Meta, MaxEventPayloadBytes); err != nil {
		t.Fatalf("校验失败: %v", err)
	}
	if chunks[0].Meta.Truncated && len(joined.Bytes()) >= chunks[0].Meta.TotalBytes {
		t.Fatal("truncated 应意味着有字节没保留")
	}
}

func TestValidateChunkRejectsMalformed(t *testing.T) {
	good := ChunkMeta{
		Index: 0, Count: 2, Kind: "assistant", TotalBytes: 100, KeptBytes: 100,
		FullSHA256: hashOf([]byte("x")), KeptSHA256: hashOf([]byte("x")),
	}
	cases := map[string]func(m *ChunkMeta){
		"count_zero":      func(m *ChunkMeta) { m.Count = 0 },
		"count_over":      func(m *ChunkMeta) { m.Count = MaxEventChunks + 1 },
		"index_out":       func(m *ChunkMeta) { m.Index = 2 },
		"index_negative":  func(m *ChunkMeta) { m.Index = -1 },
		"total_zero":      func(m *ChunkMeta) { m.TotalBytes = 0 },
		"kept_over_total": func(m *ChunkMeta) { m.KeptBytes = 101 },
		"kept_too_loose":  func(m *ChunkMeta) { m.Count = 1; m.KeptBytes = 10 * 1024 * 1024 },
		"bad_hash":        func(m *ChunkMeta) { m.FullSHA256 = "md5:abc" },
		"untruncated_gap": func(m *ChunkMeta) { m.KeptBytes = 50; m.Truncated = false },
		"truncated_same":  func(m *ChunkMeta) { m.Truncated = true }, // 哈希相等却标 truncated
	}
	for name, mutate := range cases {
		m := good
		mutate(&m)
		if err := ValidateChunk(m, MaxEventPayloadBytes); err == nil {
			t.Errorf("%s: 应被校验拒绝", name)
		}
	}
	if err := ValidateChunk(good, MaxEventPayloadBytes); err != nil {
		t.Fatalf("合法最小样例应通过: %v", err)
	}
	// ChunkMetaOf 只认 chunked=true 的封套。
	payload, _ := (EventChunk{Meta: good, Text: "x"}).Payload()
	if m, ok := ChunkMetaOf(payload); !ok || m.Count != 2 {
		t.Fatalf("ChunkMetaOf 应识别分块封套: ok=%v m=%+v", ok, m)
	}
	if _, ok := ChunkMetaOf([]byte(`{"text":"plain"}`)); ok {
		t.Fatal("普通 payload 不应被当成分块封套")
	}
	var raw map[string]any
	if err := json.Unmarshal(payload, &raw); err != nil || raw["chunked"] != true {
		t.Fatalf("分块封套必须带 chunked=true: %s", payload)
	}
}

func TestSplitEventChunksTooSmallLimitNoop(t *testing.T) {
	// 上限小到装不下封套时不做假分块：返回 nil，由服务端按超限显式拒收。
	raw := []byte(strings.Repeat("x", 1000))
	if got := SplitEventChunks("assistant", raw, 100); got != nil {
		t.Fatalf("limit 过小时不应分块: %+v", got)
	}
}
