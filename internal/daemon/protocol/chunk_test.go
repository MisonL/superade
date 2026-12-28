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
	// ChunkMetaOf 认封套要同时认 chunked 与形态版本 v（返修 F8）。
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
	if raw["v"] != float64(ChunkEventVersion) {
		t.Fatalf("分块封套必须带形态版本 v=%d: %s", ChunkEventVersion, payload)
	}
	// 他人正文里恰好带同名键时不能被认成我们的信封（误判会让服务端按 chunk_invalid 拒收
	// 一条本来合法的转录事件）。
	noVer := []byte(`{"chunked":true,"chunk":{"index":0,"count":2,"total_bytes":10}}`)
	if _, ok := ChunkMetaOf(noVer); ok {
		t.Fatalf("没有 v 位的 chunked 键不应被认作分块封套: %s", noVer)
	}
	wrongVer := []byte(`{"chunked":true,"v":99,"chunk":{"index":0,"count":2,"total_bytes":10}}`)
	if _, ok := ChunkMetaOf(wrongVer); ok {
		t.Fatalf("未知形态版本不应被按当前版本判读: %s", wrongVer)
	}
}

func TestEncodeEventChunksKeepsLedgerHonest(t *testing.T) {
	// 1.5MiB 原文 → 打满块数上限并截断；正常路径下编码结果应与逐块 Payload() 一致。
	raw := []byte(`{"text":"` + strings.Repeat("0123456789", 150*1024) + `"}`)
	chunks := SplitEventChunks("result", raw, MaxEventPayloadBytes)
	if len(chunks) != MaxEventChunks || !chunks[0].Meta.Truncated {
		t.Fatalf("用例前提不成立: 块数=%d truncated=%v", len(chunks), chunks[0].Meta.Truncated)
	}
	outs, err := EncodeEventChunks(chunks)
	if err != nil {
		t.Fatalf("全部块可用时不应报错: %v", err)
	}
	if len(outs) != len(chunks) {
		t.Fatalf("应送出 %d 块，实际 %d", len(chunks), len(outs))
	}
	for i, out := range outs {
		want, werr := chunks[i].Payload()
		if werr != nil || !bytes.Equal(out, want) {
			t.Fatalf("第 %d 块编码与 Payload() 不一致: %v", i, werr)
		}
	}

	// 尾巴少送一块（模拟发送中途失败）：留痕必须按实际保留内容重算，
	// 不能继续沿用自报的 8 块 / 原 kept_*，否则就是给落库内容作假证。
	retraced := retraceChunks(chunks, len(chunks)-1)
	if len(retraced) != len(chunks)-1 {
		t.Fatalf("重算后应剩 %d 块，实际 %d", len(chunks)-1, len(retraced))
	}
	var kept bytes.Buffer
	for _, ch := range retraced {
		kept.WriteString(ch.Text)
	}
	m := retraced[0].Meta
	if m.Count != len(retraced) {
		t.Fatalf("count 应按实际送出块数重算: %d != %d", m.Count, len(retraced))
	}
	if m.KeptBytes != kept.Len() || m.KeptSHA256 != hashOf(kept.Bytes()) {
		t.Fatalf("kept_bytes/kept_sha256 应与实际保留正文一致: %d/%s", m.KeptBytes, m.KeptSHA256)
	}
	if m.FullSHA256 != hashOf(raw) {
		t.Fatal("full_sha256 必须仍是切块前全文哈希（可核验'少了一段'）")
	}
	if !m.Truncated {
		t.Fatal("有块没送出去就必须标 truncated")
	}
	for _, ch := range retraced {
		if err := ValidateChunk(ch.Meta, MaxEventPayloadBytes); err != nil {
			t.Fatalf("重算后的留痕应通过同一套校验: %v", err)
		}
	}
	rev, rerr := EncodeEventChunks(retraced)
	if rerr != nil || len(rev) != len(retraced) {
		t.Fatalf("重算后的块应可正常编码: %v %+v", rerr, rev)
	}
	if _, ok := ChunkMetaOf(rev[0]); !ok {
		t.Fatal("重算后的封套仍要能被服务端判读")
	}

	// 丢的是空正文块时 kept == total：不该标 truncated（否则与"同哈希却标截断"的校验相冲）。
	body := []byte(`{"text":"hello"}`)
	meta := ChunkMeta{Index: 0, Count: 2, Kind: "assistant", TotalBytes: len(body),
		KeptBytes: len(body), FullSHA256: hashOf(body), KeptSHA256: hashOf(body)}
	second := meta
	second.Index = 1
	keptAll := retraceChunks([]EventChunk{{Text: string(body), Meta: meta}, {Text: "", Meta: second}}, 1)
	if keptAll[0].Meta.Truncated {
		t.Fatalf("只丢掉空正文块时不该标 truncated: %+v", keptAll[0].Meta)
	}
	if err := ValidateChunk(keptAll[0].Meta, MaxEventPayloadBytes); err != nil {
		t.Fatalf("未截断形态应通过校验: %v", err)
	}
}

func TestSplitEventChunksTooSmallLimitNoop(t *testing.T) {
	// 上限小到装不下封套时不做假分块：返回 nil，由服务端按超限显式拒收。
	raw := []byte(strings.Repeat("x", 1000))
	if got := SplitEventChunks("assistant", raw, 100); got != nil {
		t.Fatalf("limit 过小时不应分块: %+v", got)
	}
}
