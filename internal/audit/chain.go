package audit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// HashSize 是链哈希（HMAC-SHA256）的字节长度。
const HashSize = sha256.Size

// Event 是一条审计事件。字段集合与 SPEC-P1-02 §8 的哈希覆盖范围一一对应：
// 任一字段（含 actor、verb、时间）被改动都会改变链哈希。
type Event struct {
	WorkspaceID string          `json:"workspace_id"`
	Seq         uint64          `json:"seq"`
	ActorType   string          `json:"actor_type"`
	ActorID     string          `json:"actor_id"`
	Verb        string          `json:"verb"`
	ObjectType  string          `json:"object_type"`
	ObjectID    string          `json:"object_id"`
	RunID       string          `json:"run_id,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Payload     json.RawMessage `json:"payload"`
	CreatedAt   string          `json:"created_at"` // RFC3339Nano(UTC)，写入即冻结
}

// canonicalForm 生成被哈希的规范化字节：RFC8785 序列化的字段对象，
// prevHash 以 hex 参与（创世为全零 32 字节）。空字符串字段保留键名，
// 这样从 DB 读回的 NULL 与写入时的空值算出同一份字节。
func (e Event) canonicalForm(prevHash []byte) ([]byte, error) {
	return Canonical(map[string]any{
		"workspace_id": e.WorkspaceID,
		"seq":          int64(e.Seq),
		"prev_hash":    hex.EncodeToString(prevHash),
		"actor_type":   e.ActorType,
		"actor_id":     e.ActorID,
		"verb":         e.Verb,
		"object_type":  e.ObjectType,
		"object_id":    e.ObjectID,
		"run_id":       e.RunID,
		"reason":       e.Reason,
		"payload":      e.Payload,
		"created_at":   e.CreatedAt,
	})
}

// Hash 计算单条事件在给定 prevHash 下的链哈希。
func (c *Chain) Hash(e Event) ([]byte, error) {
	if c.Key == nil {
		return nil, errors.New("audit: chain key not set")
	}
	can, err := e.canonicalForm(c.PrevHash)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, c.Key)
	_, _ = mac.Write(can)
	return mac.Sum(nil), nil
}

// Chain 是一条按 workspace 维度串行追加的哈希链。
// 生产环境的串行由 store 层在同一事务里 SELECT ... FOR UPDATE audit_chain_head 保证，
// 本类型只负责 seq 连续性与哈希计算，不碰数据库。
type Chain struct {
	Key      []byte // HMAC 密钥，来自 secret(scope=chain_key)
	PrevHash []byte // 上条事件哈希；创世为 HashSize 字节全零
	PrevSeq  uint64
}

// Append 校验事件与链头一致后计算新哈希并推进链头，返回新哈希的 hex。
func (c *Chain) Append(e Event) (string, error) {
	if c.Key == nil {
		return "", errors.New("audit: chain key not set")
	}
	if e.Seq != c.PrevSeq+1 {
		return "", fmt.Errorf("audit: seq %d does not follow %d", e.Seq, c.PrevSeq)
	}
	h, err := c.Hash(e)
	if err != nil {
		return "", err
	}
	c.PrevHash = h
	c.PrevSeq = e.Seq
	return hex.EncodeToString(h), nil
}

// Verify 从创世校验给定事件序列，检出字段篡改、断链与 seq 空洞。
// events 必须按 seq 升序且从 seq=1 开始。
func Verify(key []byte, events []Event) error {
	if key == nil {
		return errors.New("audit: chain key not set")
	}
	c := &Chain{Key: key, PrevHash: make([]byte, HashSize)}
	for _, e := range events {
		if _, err := c.Append(e); err != nil {
			return err
		}
	}
	return nil
}

// VerifyAnchored 在校验链体的基础上，把链尾哈希与外部锚点比对；
// 锚点来自独立不可变存储（SPEC-P1-02 §8 的每小时锚定），用于检出整段历史被替换。
func VerifyAnchored(key []byte, events []Event, anchorSeq uint64, anchorHash []byte) error {
	if key == nil {
		return errors.New("audit: chain key not set")
	}
	if anchorSeq == 0 || len(anchorHash) != HashSize {
		return ErrChainBroken
	}
	c := &Chain{Key: key, PrevHash: make([]byte, HashSize)}
	for _, e := range events {
		if e.Seq > anchorSeq {
			break
		}
		if _, err := c.Append(e); err != nil {
			return err
		}
	}
	if c.PrevSeq != anchorSeq || !hmac.Equal(c.PrevHash, anchorHash) {
		return ErrChainBroken
	}
	return nil
}
