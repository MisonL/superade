package audit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/store/sqlc"
)

// Appender 把业务写与审计事件收口到同一事务（SPEC-P1-03 §6：AuditLog.Append(ctx, tx, e)）。
// 生产路径要求 tx 持有 chain_head 的 FOR UPDATE 锁；本类型封装锁、seq、哈希与落库。
type Appender struct {
	Key []byte // HMAC 链密钥（keystore chain）
	// OnAppend 非空时，每次 Append（无论成败）回调一次耗时，供
	// observability.Metrics 记录链 append 延迟（M5-E：锁竞争/慢写可见）。
	OnAppend func(elapsed time.Duration)
}

// AppendInput 是调用方提供的未编号事件（Seq/哈希由 Appender 决定）。
type AppendInput struct {
	WorkspaceID string
	ActorType   string // user | agent | system（SPEC-P1-02：CHECK 枚举）
	ActorID     string
	Verb        string
	ObjectType  string
	ObjectID    string
	RunID       string // 可选
	Reason      string // 可选
	Payload     any    // 任意可 JSON 序列化对象；nil => {}
}

// Append 在同一 tx 内：锁 chain_head -> 计算 seq/prev_hash/hash -> INSERT event ->
// UPSERT chain_head。返回入库后的行。创世约定 seq=1、prev_hash 全零（SPEC-P1-02 §8）。
func (a *Appender) Append(ctx context.Context, tx pgx.Tx, in AppendInput) (sqlc.Event, error) {
	if a.OnAppend != nil {
		start := time.Now()
		defer func() { a.OnAppend(time.Since(start)) }()
	}
	if a.Key == nil {
		return sqlc.Event{}, errors.New("audit: chain key not set")
	}
	if in.WorkspaceID == "" || in.ActorType == "" || in.ActorID == "" || in.Verb == "" {
		return sqlc.Event{}, errors.New("audit: incomplete event (workspace/actor/verb required)")
	}
	switch in.ActorType {
	case "user", "agent", "system":
	default:
		return sqlc.Event{}, fmt.Errorf("audit: invalid actor_type %q", in.ActorType)
	}
	q := sqlc.New(tx)

	head, err := q.LockChainHead(ctx, in.WorkspaceID)
	zero := make([]byte, sha256.Size)
	var prevSeq int64
	var prevHash []byte
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		prevSeq, prevHash = 0, zero // 创世
	case err != nil:
		return sqlc.Event{}, fmt.Errorf("audit: lock chain head: %w", err)
	default:
		prevSeq, prevHash = head.LastSeq, head.LastHash
	}

	payload := json.RawMessage("{}")
	if in.Payload != nil {
		raw, err := json.Marshal(in.Payload)
		if err != nil {
			return sqlc.Event{}, fmt.Errorf("audit: payload: %w", err)
		}
		payload = raw
	}
	// 哈希必须对“读回时逐字节相同”的输入计算：jsonb 会把文本规范化（键序/空白），
	// 所以先在同一事务里过一遍 jsonb::text 取规范化形态；timestamptz 精度为微秒，
	// ts 也截断到微秒，保证 Append 与 Verify 两侧编码一致。
	norm, err := q.CanonicalJSON(ctx, payload)
	if err != nil {
		return sqlc.Event{}, fmt.Errorf("audit: canonicalize payload: %w", err)
	}
	payload = json.RawMessage(norm)
	ts := time.Now().UTC().Truncate(time.Microsecond)

	ev := Event{
		WorkspaceID: in.WorkspaceID,
		Seq:         uint64(prevSeq) + 1,
		ActorType:   in.ActorType,
		ActorID:     in.ActorID,
		Verb:        in.Verb,
		ObjectType:  in.ObjectType,
		ObjectID:    in.ObjectID,
		Payload:     payload,
		CreatedAt:   ts.Format(time.RFC3339Nano),
	}
	if in.RunID != "" {
		ev.RunID = in.RunID
	}
	if in.Reason != "" {
		ev.Reason = in.Reason
	}

	chain := &Chain{Key: a.Key, PrevHash: prevHash, PrevSeq: uint64(prevSeq)}
	hashHex, err := chain.Append(ev)
	if err != nil {
		return sqlc.Event{}, fmt.Errorf("audit: chain append: %w", err)
	}
	hash, err := hex.DecodeString(hashHex)
	if err != nil {
		return sqlc.Event{}, fmt.Errorf("audit: hash encoding: %w", err)
	}

	var runID, reason *string
	if in.RunID != "" {
		runID = &in.RunID
	}
	if in.Reason != "" {
		reason = &in.Reason
	}
	row, err := q.AppendAuditEvent(ctx, sqlc.AppendAuditEventParams{
		WorkspaceID: in.WorkspaceID,
		Seq:         int64(ev.Seq),
		Ts:          ts,
		ActorType:   in.ActorType,
		ActorID:     in.ActorID,
		Verb:        in.Verb,
		ObjectType:  in.ObjectType,
		ObjectID:    in.ObjectID,
		RunID:       runID,
		Reason:      reason,
		Payload:     payload,
		PrevHash:    prevHash,
		Hash:        hash,
	})
	if err != nil {
		return sqlc.Event{}, fmt.Errorf("audit: insert event: %w", err)
	}
	if _, err := q.UpsertChainHead(ctx, sqlc.UpsertChainHeadParams{
		WorkspaceID: in.WorkspaceID,
		LastSeq:     int64(ev.Seq),
		LastHash:    hash,
	}); err != nil {
		return sqlc.Event{}, fmt.Errorf("audit: advance head: %w", err)
	}
	return row, nil
}

// VerifyWorkspace 从创世起重放 event 表并校验哈希链（P3 合规导出前的 P1 自检点）。
// limit<=0 时一次读取最多 maxVerifyBatch 条。
func (a *Appender) VerifyWorkspace(ctx context.Context, q *sqlc.Queries, workspaceID string, afterSeq int64, limit int32) (int, error) {
	if limit <= 0 || limit > 10000 {
		limit = 10000
	}
	rows, err := q.ListAuditEvents(ctx, sqlc.ListAuditEventsParams{
		WorkspaceID: workspaceID,
		Seq:         afterSeq,
		Limit:       limit,
	})
	if err != nil {
		return 0, fmt.Errorf("audit: list events: %w", err)
	}
	var prev [sha256.Size]byte
	var prevSeq uint64
	for i, r := range rows {
		if r.Seq != int64(prevSeq)+1 {
			return i, fmt.Errorf("audit: seq gap at row %d (want %d, got %d)", i, prevSeq+1, r.Seq)
		}
		if i == 0 && afterSeq == 0 {
			if !allZero(r.PrevHash) {
				return i, errors.New("audit: genesis prev_hash not zero")
			}
		} else {
			if string(r.PrevHash) != string(prev[:]) {
				return i, fmt.Errorf("audit: broken link at seq %d (prev_hash mismatch)", r.Seq)
			}
		}
		ev := eventFromRow(r)
		chain := &Chain{Key: a.Key, PrevHash: r.PrevHash, PrevSeq: uint64(r.Seq) - 1}
		h, err := chain.hash(ev)
		if err != nil {
			return i, fmt.Errorf("audit: rehash: %w", err)
		}
		if string(h) != string(r.Hash) {
			return i, fmt.Errorf("audit: tampered event at seq %d (hash mismatch)", r.Seq)
		}
		copy(prev[:], r.Hash)
		prevSeq = uint64(r.Seq)
	}
	return len(rows), nil
}

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// eventFromRow 重建参与哈希的字段集。payload 用 Append 侧同一规则读回的 jsonb 规范化文本
// （Append 已先过 CanonicalJSON），两侧字节序列一致；时间统一 UTC 微秒 RFC3339Nano。
func eventFromRow(r sqlc.Event) Event {
	e := Event{
		WorkspaceID: r.WorkspaceID,
		Seq:         uint64(r.Seq),
		ActorType:   r.ActorType,
		ActorID:     r.ActorID,
		Verb:        r.Verb,
		ObjectType:  r.ObjectType,
		ObjectID:    r.ObjectID,
		Payload:     json.RawMessage(r.Payload),
		CreatedAt:   r.Ts.UTC().Format(time.RFC3339Nano),
	}
	if r.RunID != nil {
		e.RunID = *r.RunID
	}
	if r.Reason != nil {
		e.Reason = *r.Reason
	}
	return e
}
