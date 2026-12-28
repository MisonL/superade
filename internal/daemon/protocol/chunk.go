// 大输出的有界策略（MISON-41）。
//
// Phase 1 保持零外部依赖，不引入对象存储，因此超限转录事件既不整条丢弃、也不塞进
// 事件表撑爆存储，而是走「有界分块 + 截断留痕 + 全文哈希」：
//
//   - 单条事件正文超过 MaxEventPayloadBytes 时，daemon 把它按 rune 边界切成
//     最多 MaxEventChunks 块，每块各自占一个 run 流 seq（复用既有的
//     (run_id,seq,src) 去重，重放天然幂等）。
//   - 块数或字节仍不够装下原文时，保留前若干块并置 truncated=true，绝不静默丢：
//     full_sha256 始终是**切块前完整 payload** 的哈希，kept_sha256 是**实际上报正文
//     拼接**后的哈希，两者不等就是"这里被截了"的可核验证据。
//   - run 的 log_hash 由 harness 适配器在全量输出上算出，与传输分块无关，
//     所以截断不会削弱证据链（可核验的是"少了一段"，不是"这段内容变了"）。
//
// 本文件只放两端共用的编解码与校验，业务判定在 daemon（生产侧）与 service（受理侧）。
package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

const (
	// MaxEventPayloadBytes 是单条 run.event 正文的落库上限。服务端
	// service.maxRunEventPayload 与本值同源（SPEC-P1-03 §2）。
	MaxEventPayloadBytes = 256 * 1024
	// EventChunkTextBytes 是每块正文的起始预算。真正的上限由 shrinkToFit 按
	// 编码后的字节数收敛（Go 默认转义把 < > & 写成 6 字节的 ），最坏情况
	// 正文会膨胀约 6 倍，所以不能只按预算长度切一刀就算完。
	EventChunkTextBytes = 64 * 1024
	// MaxEventChunks 是一次超限事件的块数上限（8 × 64KiB ≈ 512KiB 正文）。
	// 再多的原文按截断处理：有界优先于完整（工具输出可达 MB 级，无界分块等于
	// 把事件表当对象存储用）。
	MaxEventChunks = 8
	// chunkHashPrefix 是哈希字段的前缀（与 evidence.log_hash 同形态）。
	chunkHashPrefix = "sha256:"
	// chunkTotalCap 是声称的原文大小上限（1GiB）：超出就是不可信的自报值，拒收。
	chunkTotalCap = 1 << 30
	// chunkMinLimit 是能安全分块的最小事件上限：低于它，封套开销就可能吃掉正文，
	// 不如按原样上报让服务端显式拒绝（可见的失败优于假装分块成功）。
	chunkMinLimit = 4096
)

// ChunkMeta 是超限事件的留痕头，随每一块重复携带：部分入库、乱序或只读到其中
// 一块时，仍能判断"这是第几段、原文多大、总共保留了多少、有没有被截"。
type ChunkMeta struct {
	Index      int    `json:"index"`
	Count      int    `json:"count"`
	Kind       string `json:"kind,omitempty"`
	TotalBytes int    `json:"total_bytes"`
	KeptBytes  int    `json:"kept_bytes"`
	FullSHA256 string `json:"full_sha256"`
	KeptSHA256 string `json:"kept_sha256"`
	Truncated  bool   `json:"truncated"`
}

// ChunkEvent 是一条超限事件的落库形态：kind 保持原事件类型，正文进 Text。
//
// V 是封套形态版本（返修 F8）：判读必须同时认 `chunked` 与 `v`。只凭顶层
// `chunked:true` 认定封套的话，将来某类 harness 的原始转录根对象带同名键就会被
// 误判成分块封套、进而被服务端按 chunk_invalid 整条拒收——那是把别人的正文
// 当成我们的信封。
type ChunkEvent struct {
	Chunked bool      `json:"chunked"`
	V       int       `json:"v"`
	Chunk   ChunkMeta `json:"chunk"`
	Text    string    `json:"text"`
}

// ChunkEventVersion 是当前分块封套的形态版本。
const ChunkEventVersion = 1

// EventChunk 是分块结果的一条（meta + 正文）；Payload() 编成落库/上报用的 JSON。
type EventChunk struct {
	Meta ChunkMeta
	Text string
}

// Payload 编码分块事件封套（与 shrinkToFit 的度量同一形态，不改字段）。
func (e EventChunk) Payload() (json.RawMessage, error) {
	raw, err := json.Marshal(ChunkEvent{Chunked: true, V: ChunkEventVersion, Chunk: e.Meta, Text: e.Text})
	if err != nil {
		return nil, fmt.Errorf("protocol: encode chunk: %w", err)
	}
	return raw, nil
}

// EncodeEventChunks 把分块结果编成实际可发送的封套。
//
// 某块编码失败时不"丢掉这一块、其余照发"：那样其余块自报的 count/kept_bytes/
// kept_sha256 就对不上真正送出去的内容，等于给落库内容作假证（返修 F8，
// "绝不静默丢"在这种情况下恰恰静默了）。做法是只保留失败前的连续前缀，按前缀
// 重算 count/kept_bytes/kept_sha256/truncated 再编一次，并把错误通过第二个返回值
// 告知调用方"有块没送出去"。
func EncodeEventChunks(chunks []EventChunk) ([]json.RawMessage, error) {
	var dropped error
	n := len(chunks)
	for n > 0 {
		kept := retraceChunks(chunks, n)
		out := make([]json.RawMessage, 0, n)
		for _, ch := range kept {
			raw, err := ch.Payload()
			if err != nil {
				if dropped == nil {
					dropped = err
				}
				n = len(out) // 丢掉这一块及其后，重算留痕后重试
				out = nil
				break
			}
			out = append(out, raw)
		}
		if out != nil {
			return out, dropped
		}
	}
	return nil, dropped
}

// retraceChunks 取前 n 块并按实际保留内容重算留痕头。
func retraceChunks(chunks []EventChunk, n int) []EventChunk {
	if n > len(chunks) {
		n = len(chunks)
	}
	if n <= 0 {
		return nil
	}
	var kept []byte
	for _, ch := range chunks[:n] {
		kept = append(kept, ch.Text...)
	}
	total, full, kind := chunks[0].Meta.TotalBytes, chunks[0].Meta.FullSHA256, chunks[0].Meta.Kind
	keptSum := chunkHash(kept)
	out := make([]EventChunk, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, EventChunk{Text: chunks[i].Text, Meta: ChunkMeta{
			Index: i, Count: n, Kind: kind,
			TotalBytes: total, KeptBytes: len(kept),
			FullSHA256: full, KeptSHA256: keptSum,
			// 内容真的少了一段才算截断；丢的是空块时 kept == total，
			// 此时标 truncated 反而与"标了截断却全文同哈希"的校验相冲。
			Truncated: len(kept) != total,
		}})
	}
	return out
}

// SplitEventChunks 切分超限事件。返回 nil 表示不需要分块（原样上报即可）。
// limit ≤ 0 时取 MaxEventPayloadBytes；limit 小到装不下封套时同样返回 nil，
// 由服务端按 payload_too_large 显式拒绝——不静默丢也不假装成功。
func SplitEventChunks(kind string, raw []byte, limit int) []EventChunk {
	if limit <= 0 {
		limit = MaxEventPayloadBytes
	}
	if len(raw) <= limit || limit < chunkMinLimit {
		return nil
	}
	full := chunkHash(raw)
	pieces := splitRunes(raw, EventChunkTextBytes)
	// 超出块数上限的尾巴按截断处理：这是"原文没全送"的事实，与后面每块
	// 因转义膨胀再缩一次无关（那一刀只影响该块实际留了多少）。
	truncatedByCap := len(pieces) > MaxEventChunks
	if truncatedByCap {
		pieces = pieces[:MaxEventChunks]
	}
	out := make([]EventChunk, 0, len(pieces))
	var kept []byte
	for i, p := range pieces {
		// 度量用的封套与 Payload() 同形态（含 v 位），并按"最坏取值"填：
		// truncated=false 比 true 长一个字节、
		// kept_bytes 用 total_bytes（位数只多不少），于是收敛后的正文在定稿
		// meta 下也不会越界。
		provisional := ChunkMeta{
			Index: i, Count: len(pieces), Kind: kind,
			TotalBytes: len(raw), KeptBytes: len(raw),
			FullSHA256: full, KeptSHA256: chunkHash(p),
		}
		for {
			size, err := chunkLen(provisional, p)
			if err != nil {
				size = len(p)*6 + 256 // 编码失败按最坏膨胀估计，下一步继续收缩
			}
			if size <= limit || len(p) == 0 {
				break
			}
			p = cutRunes(p, shrinkTo(len(p), limit, size))
			provisional.KeptSHA256 = chunkHash(p)
		}
		kept = append(kept, p...)
		out = append(out, EventChunk{Text: string(p)})
	}
	keptSum := chunkHash(kept)
	truncated := truncatedByCap || len(kept) < len(raw)
	for i := range out {
		out[i].Meta = ChunkMeta{
			Index: i, Count: len(out), Kind: kind,
			TotalBytes: len(raw), KeptBytes: len(kept),
			FullSHA256: full, KeptSHA256: keptSum,
			Truncated: truncated,
		}
	}
	return out
}

// chunkLen 返回该块封套编码后的字节数（与 daemon 实际上报的 json.Marshal 同形态）。
func chunkLen(m ChunkMeta, text []byte) (int, error) {
	raw, err := json.Marshal(ChunkEvent{Chunked: true, V: ChunkEventVersion, Chunk: m, Text: string(text)})
	if err != nil {
		return 0, err
	}
	return len(raw), nil
}

// shrinkTo 按 limit/encoded 的比例算出新的正文字节预算（至少减 1 字节，
// 否则比例取整到原值会死循环）。
func shrinkTo(n, limit, encoded int) int {
	if encoded <= 0 {
		return n
	}
	next := n * limit / encoded
	if next >= n {
		next = n - 1
	}
	if next < 0 {
		return 0
	}
	return next
}

// ChunkMetaOf 探测一条事件正文是否为分块封套（服务端受理与回放判读共用）。
func ChunkMetaOf(raw []byte) (ChunkMeta, bool) {
	if len(raw) == 0 {
		return ChunkMeta{}, false
	}
	var probe struct {
		Chunked bool      `json:"chunked"`
		V       int       `json:"v"`
		Chunk   ChunkMeta `json:"chunk"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	// 认封套要同时认 chunked 与形态版本（返修 F8）：只有 chunked 键不算分块事件。
	if err := dec.Decode(&probe); err != nil || !probe.Chunked || probe.V != ChunkEventVersion {
		return ChunkMeta{}, false
	}
	return probe.Chunk, true
}

// ValidateChunk 核自报的分块头：计数、区间、哈希形态、以及"未截断就必须全留"。
// 生产端与受理端都跑它——daemon 侧防自欺，服务端侧不信任未核的自报值。
func ValidateChunk(m ChunkMeta, limit int) error {
	if limit <= 0 {
		limit = MaxEventPayloadBytes
	}
	if m.Count < 1 || m.Count > MaxEventChunks {
		return fmt.Errorf("protocol: chunk count 越界: %d", m.Count)
	}
	if m.Index < 0 || m.Index >= m.Count {
		return fmt.Errorf("protocol: chunk index %d 不在 [0,%d)", m.Index, m.Count)
	}
	if m.TotalBytes < 1 || m.TotalBytes > chunkTotalCap {
		return fmt.Errorf("protocol: chunk total_bytes 不可信: %d", m.TotalBytes)
	}
	if m.KeptBytes < 0 || m.KeptBytes > m.TotalBytes {
		return fmt.Errorf("protocol: chunk kept_bytes(%d) 大于 total_bytes(%d)", m.KeptBytes, m.TotalBytes)
	}
	if m.KeptBytes > m.Count*limit {
		return fmt.Errorf("protocol: chunk kept_bytes(%d) 超过 %d 块可承载上限", m.KeptBytes, m.Count)
	}
	if !m.Truncated && m.KeptBytes != m.TotalBytes {
		return fmt.Errorf("protocol: 未标 truncated 但只保留 %d/%d 字节", m.KeptBytes, m.TotalBytes)
	}
	if len(m.Kind) > 64 {
		return fmt.Errorf("protocol: chunk kind 过长: %d", len(m.Kind))
	}
	for _, h := range []string{m.FullSHA256, m.KeptSHA256} {
		if !isChunkHash(h) {
			return fmt.Errorf("protocol: 分块哈希不是 %s<64hex> 形态", chunkHashPrefix)
		}
	}
	if m.Truncated && m.FullSHA256 == m.KeptSHA256 {
		return fmt.Errorf("protocol: 标了 truncated 但全文与保留内容同哈希")
	}
	return nil
}

// ChunkSummary 是给日志与回放用的一句话（原文大小、保留量、哈希短前缀、是否截断）。
func ChunkSummary(m ChunkMeta) string {
	s := fmt.Sprintf("超限事件分段第 %d/%d 段（原文 %d 字节，保留 %d 字节，full=%s）",
		m.Index+1, m.Count, m.TotalBytes, m.KeptBytes, shortHash(m.FullSHA256))
	if m.Truncated {
		s += "，已截断"
	}
	return s
}

func isChunkHash(h string) bool {
	if len(h) != len(chunkHashPrefix)+64 || h[:len(chunkHashPrefix)] != chunkHashPrefix {
		return false
	}
	_, err := hex.DecodeString(h[len(chunkHashPrefix):])
	return err == nil
}

func shortHash(h string) string {
	if len(h) <= len(chunkHashPrefix)+12 {
		return h
	}
	return h[:len(chunkHashPrefix)+12] + "…"
}

func chunkHash(b []byte) string {
	sum := sha256.Sum256(b)
	return chunkHashPrefix + hex.EncodeToString(sum[:])
}

// ChunkSHAOf 暴露与封套哈希字段同形态的摘要（daemon 日志里"整条没送出去"也要留
// 一个可核对的指纹，而不是只报字节数）。
func ChunkSHAOf(b []byte) string { return chunkHash(b) }

// splitRunes 按 rune 边界切成 ≤n 字节的片段。断裂的多字节字符会被 JSON 编解码
// 替换成 U+FFFD，拼接就不等于原文，所以只在完整字符边界下刀。
func splitRunes(b []byte, n int) [][]byte {
	if n <= 0 {
		n = EventChunkTextBytes
	}
	var out [][]byte
	for len(b) > 0 {
		cut := n
		if cut > len(b) {
			cut = len(b)
		} else {
			// 往前退到字符起始处（最多退 3 字节，UTF-8 序列上限 4 字节）。
			for cut > 0 && !utf8.RuneStart(b[cut]) {
				cut--
			}
		}
		if cut == 0 { // 极端畸形输入：整段都是 continuation byte，按原样切
			cut = n
			if cut > len(b) {
				cut = len(b)
			}
		}
		out = append(out, b[:cut])
		b = b[cut:]
	}
	return out
}

// cutRunes 截到 ≤n 字节的完整字符前缀。
func cutRunes(b []byte, n int) []byte {
	if n <= 0 {
		return nil
	}
	if n >= len(b) {
		return b
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return b[:cut]
}
