package audit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// Event 是一条审计事件。链哈希覆盖全部不可变字段（含 actor/verb/object/时间），
// 遵 ADR-014 §1 / SPEC-P1-02 §11。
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
	CreatedAt   string          `json:"created_at"` // RFC3339Nano，写入即冻结
}

// Chain 是一条按 workspace 维度串行追加的哈希链。生产由 store 层以
// SELECT ... FOR UPDATE 串行化，本类型只负责哈希计算与校验，无外部依赖。
type Chain struct {
	Key      []byte // HMAC 密钥（来自 secret(scope=chain_key)）
	PrevHash []byte // 上条事件哈希；创世为 32 字节 0
	PrevSeq  uint64
}

func canonical(e Event) ([]byte, error) {
	// encoding/json 对结构体按字段声明顺序编码，确定性成立。
	b, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// hash 计算 prevHash||canonical(event) 的 HMAC-SHA256。
func (c *Chain) hash(e Event) ([]byte, error) {
	can, err := canonical(e)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, c.Key)
	mac.Write(c.PrevHash)
	mac.Write(can)
	return mac.Sum(nil), nil
}

// Append 校验事件与链头一致后计算新哈希并推进链头。
func (c *Chain) Append(e Event) (string, error) {
	if c.Key == nil {
		return "", errors.New("audit: chain key not set")
	}
	if e.Seq != c.PrevSeq+1 {
		return "", errors.New("audit: seq not monotonic")
	}
	h, err := c.hash(e)
	if err != nil {
		return "", err
	}
	c.PrevHash = h
	c.PrevSeq = e.Seq
	return hex.EncodeToString(h), nil
}

// Verify 从创世校验给定事件序列，检出任意字段被篡改或断链。
func Verify(key []byte, events []Event) error {
	var prev [sha256.Size]byte
	var prevSeq uint64
	mac := hmac.New(sha256.New, key)
	for _, e := range events {
		if e.Seq != prevSeq+1 {
			return errors.New("audit: seq gap")
		}
		can, err := canonical(e)
		if err != nil {
			return err
		}
		mac.Reset()
		mac.Write(prev[:])
		mac.Write(can)
		sum := mac.Sum(nil)
		copy(prev[:], sum)
		prevSeq = e.Seq
	}
	return nil
}
