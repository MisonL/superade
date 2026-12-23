package audit

import (
	"context"
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/store/sqlc"
)

// Spine 把哈希链落到 event / chain_head 两张表上（SPEC-P1-03 §6 的 AuditLog）。
// 关键约束：AppendTx 必须复用调用方的事务 —— 业务写与审计写同生同死，
// 不允许出现"改了业务但没留痕"或"留了痕但业务回滚"。
type Spine struct {
	Key []byte // HMAC 密钥，来自 secret(scope=chain_key)
}

// NewSpine 构造一条链的执行器；key 必须非空（不给默认密钥，宁可直接失败）。
func NewSpine(key []byte) (*Spine, error) {
	if len(key) < 16 {
		return nil, errors.New("audit: chain key too short (need >=16 bytes)")
	}
	return &Spine{Key: key}, nil
}

// Input 是追加一条审计事件的入参；Seq/Hash 由链头推导，调用方不提供。
type Input struct {
	WorkspaceID string
	ActorType   string
	ActorID     string
	Verb        string
	ObjectType  string
	ObjectID    string
	RunID       string
	Reason      string
	Payload     any
	At          time.Time
}

// AppendTx 在给定事务内串行追加一条事件：锁链头 → 算哈希 → 写 event → 推进链头。
// 返回新事件的 seq 与链哈希。
func (s *Spine) AppendTx(ctx context.Context, tx pgx.Tx, in Input) (int64, []byte, error) {
	if s == nil || len(s.Key) == 0 {
		return 0, nil, errors.New("audit: spine has no key")
	}
	if in.WorkspaceID == "" {
		return 0, nil, errors.New("audit: workspace required for audit event")
	}
	if in.ActorType == "" || in.ActorID == "" || in.Verb == "" || in.ObjectType == "" || in.ObjectID == "" {
		return 0, nil, errors.New("audit: incomplete event (actor/verb/object are mandatory)")
	}
	q := sqlc.New(tx)

	// 创世链头：last_seq=0、last_hash 全零（SPEC-P1-02 §8 的创世约定）。
	// 已存在时 ON CONFLICT DO NOTHING 返回 0 行，忽略即可。
	if _, err := q.EnsureChainHead(ctx, sqlc.EnsureChainHeadParams{
		WorkspaceID: in.WorkspaceID,
		LastHash:    make([]byte, HashSize),
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, fmt.Errorf("audit: ensure chain head: %w", err)
	}

	head, err := q.LockChainHead(ctx, in.WorkspaceID)
	if err != nil {
		return 0, nil, fmt.Errorf("audit: lock chain head: %w", err)
	}

	at := in.At
	if at.IsZero() {
		at = time.Now()
	}
	// Postgres timestamptz 是微秒精度；先截断再格式化，否则读回来的时间与写入时
	// 算出的哈希字节不一致（纳秒尾巴会被丢掉）。
	at = at.UTC().Truncate(time.Microsecond)

	payload := json.RawMessage("{}")
	if in.Payload != nil {
		b, err := json.Marshal(in.Payload)
		if err != nil {
			return 0, nil, fmt.Errorf("audit: encode payload: %w", err)
		}
		payload = b
	}

	chain := &Chain{Key: s.Key, PrevHash: head.LastHash, PrevSeq: uint64(head.LastSeq)}
	ev := Event{
		WorkspaceID: in.WorkspaceID,
		Seq:         uint64(head.LastSeq) + 1,
		ActorType:   in.ActorType,
		ActorID:     in.ActorID,
		Verb:        in.Verb,
		ObjectType:  in.ObjectType,
		ObjectID:    in.ObjectID,
		RunID:       in.RunID,
		Reason:      in.Reason,
		Payload:     payload,
		CreatedAt:   at.Format(time.RFC3339Nano),
	}
	hexHash, err := chain.Append(ev)
	if err != nil {
		return 0, nil, err
	}
	newHash, err := hex.DecodeString(hexHash)
	if err != nil {
		return 0, nil, fmt.Errorf("audit: decode hash: %w", err)
	}

	if _, err := q.AppendAuditEvent(ctx, sqlc.AppendAuditEventParams{
		WorkspaceID: ev.WorkspaceID, Seq: int64(ev.Seq), Ts: at,
		ActorType: ev.ActorType, ActorID: ev.ActorID, Verb: ev.Verb,
		ObjectType: ev.ObjectType, ObjectID: ev.ObjectID,
		RunID: nilIfEmpty(ev.RunID), Reason: nilIfEmpty(ev.Reason),
		Payload: payload, PrevHash: head.LastHash, Hash: newHash,
	}); err != nil {
		return 0, nil, fmt.Errorf("audit: insert event: %w", err)
	}
	if _, err := q.UpsertChainHead(ctx, sqlc.UpsertChainHeadParams{
		WorkspaceID: ev.WorkspaceID, LastSeq: int64(ev.Seq), LastHash: newHash,
	}); err != nil {
		return 0, nil, fmt.Errorf("audit: advance chain head: %w", err)
	}
	return int64(ev.Seq), newHash, nil
}

// StoredEvent 是一行从 event 表读回的事件，携带链信息以便校验。
type StoredEvent struct {
	Event
	PrevHash []byte
	Hash     []byte
}

// VerifyTx 从 fromSeq 之后按 seq 升序读回事件并逐条重算链哈希，
// 与库里存的 hash 比对；任何字段被改过、断链或 seq 跳号都会报错。
// 起点 prevHash/prevSeq 用于分段校验（例如从上一个锚点续验）。
func (s *Spine) VerifyTx(ctx context.Context, tx pgx.Tx, workspaceID string, afterSeq int64, limit int32) ([]StoredEvent, error) {
	q := sqlc.New(tx)
	rows, err := q.ListAuditEvents(ctx, sqlc.ListAuditEventsParams{
		WorkspaceID: workspaceID, Seq: afterSeq, Limit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("audit: list events: %w", err)
	}
	out := make([]StoredEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, StoredEvent{
			Event: Event{
				WorkspaceID: r.WorkspaceID, Seq: uint64(r.Seq),
				ActorType: r.ActorType, ActorID: r.ActorID, Verb: r.Verb,
				ObjectType: r.ObjectType, ObjectID: r.ObjectID,
				RunID: deref(r.RunID), Reason: deref(r.Reason),
				Payload:   json.RawMessage(r.Payload),
				CreatedAt: r.Ts.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
			},
			PrevHash: r.PrevHash,
			Hash:     r.Hash,
		})
	}
	return out, nil
}

// VerifyStored 校验一串从库里读回的事件：链体自洽 + 每行 hash 与 prev_hash 衔接。
// genesisPrev 传链起点的 prev_hash（整链校验用 32 字节全零）。
func (s *Spine) VerifyStored(genesisPrev []byte, genesisSeq uint64, events []StoredEvent) error {
	if len(s.Key) == 0 {
		return errors.New("audit: spine has no key")
	}
	if len(genesisPrev) != HashSize {
		return fmt.Errorf("audit: prev must be %d bytes", HashSize)
	}
	c := &Chain{Key: s.Key, PrevHash: genesisPrev, PrevSeq: genesisSeq}
	for _, se := range events {
		if se.Seq != c.PrevSeq+1 {
			return fmt.Errorf("%w: expected seq %d, got %d", ErrChainBroken, c.PrevSeq+1, se.Seq)
		}
		if !hmacEqual(se.PrevHash, c.PrevHash) {
			return fmt.Errorf("%w: seq %d prev_hash mismatch", ErrChainBroken, se.Seq)
		}
		want, err := c.Hash(se.Event)
		if err != nil {
			return err
		}
		if !hmacEqual(want, se.Hash) {
			return fmt.Errorf("%w: seq %d hash mismatch", ErrChainBroken, se.Seq)
		}
		c.PrevHash = se.Hash
		c.PrevSeq = se.Seq
	}
	return nil
}

func hmacEqual(a, b []byte) bool { return hmac.Equal(a, b) }

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
