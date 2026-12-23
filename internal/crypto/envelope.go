// Package crypto 提供信封加密最小实现（SPEC-P1-03 §9）：
// 数据明文用 AES-256-GCM 加密，数据密钥由 keystore 主 key 经 HKDF-SHA256 按版本派生；
// key_id/scope 进 AAD，防止密文跨记录搬移。外部 KMS 属 P3，接口不变。
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"

	"crypto/sha256"
	"golang.org/x/crypto/hkdf"
)

const nonceSize = 12

// Envelope 绑定一把主 key 与一个版本号（对应 encryption_key.key_version）。
type Envelope struct {
	master  []byte
	version int
}

// NewEnvelope 校验参数；主 key 至少 32 字节，版本 >=1。
func NewEnvelope(master []byte, version int) (*Envelope, error) {
	if len(master) < 32 {
		return nil, errors.New("crypto: master key shorter than 32 bytes")
	}
	if version < 1 {
		return nil, fmt.Errorf("crypto: invalid key version %d", version)
	}
	return &Envelope{master: append([]byte(nil), master...), version: version}, nil
}

func (e *Envelope) dataKey(keyID string) ([]byte, error) {
	info := fmt.Sprintf("superade-envelope-v%d:%s", e.version, keyID)
	hk := hkdf.New(sha256.New, e.master, nil, []byte(info))
	dk := make([]byte, 32)
	if _, err := io.ReadFull(hk, dk); err != nil {
		return nil, fmt.Errorf("crypto: derive data key: %w", err)
	}
	return dk, nil
}

// gcmFor 按 keyID 派生数据密钥并构造 AES-GCM。
func (e *Envelope) gcmFor(keyID string) (cipher.AEAD, error) {
	dk, err := e.dataKey(keyID)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(dk)
	if err != nil {
		return nil, fmt.Errorf("crypto: aes: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: gcm: %w", err)
	}
	return gcm, nil
}

// Encrypt 返回 nonce||ciphertext||tag。aad 参与认证但不入库明文。
func (e *Envelope) Encrypt(keyID string, plaintext []byte) ([]byte, error) {
	gcm, err := e.gcmFor(keyID)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("crypto: nonce: %w", err)
	}
	return gcm.Seal(nonce, nonce, plaintext, []byte(keyID)), nil
}

// Decrypt 还原密文；AAD 不匹配或内容被篡改时报错（绝不返回明文垃圾）。
func (e *Envelope) Decrypt(keyID string, ct []byte) ([]byte, error) {
	if len(ct) < nonceSize+16 {
		return nil, errors.New("crypto: ciphertext too short")
	}
	gcm, err := e.gcmFor(keyID)
	if err != nil {
		return nil, err
	}
	pt, err := gcm.Open(nil, ct[:nonceSize], ct[nonceSize:], []byte(keyID))
	if err != nil {
		return nil, errors.New("crypto: decrypt or auth failed")
	}
	return pt, nil
}
