package db

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
)

var errInvalidEncryptionKey = errors.New("expected a 32-byte state encryption key")

type Cipher struct {
	aead       cipher.AEAD
	receiptKey []byte
}

func NewCipher(key []byte) (*Cipher, error) {
	if len(key) != 32 {
		return nil, errInvalidEncryptionKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	receiptKey, err := hkdf.Key(sha256.New, key, nil, "abiline execution receipt v1", 32)
	if err != nil {
		return nil, err
	}
	return &Cipher{
		aead:       aead,
		receiptKey: receiptKey,
	}, nil
}

func (c *Cipher) Seal(table, id, field, value string) []byte {
	return c.aead.Seal(nil, nil, []byte(value), fieldIdentity(table, id, field))
}

func (c *Cipher) Open(table, id, field string, encrypted []byte) (string, error) {
	value, err := c.aead.Open(nil, nil, encrypted, fieldIdentity(table, id, field))
	return string(value), err
}

func (c *Cipher) Receipt(payload []byte) []byte {
	mac := hmac.New(sha256.New, c.receiptKey)
	// hash.Hash.Write never returns an error.
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

func fieldIdentity(table, id, field string) []byte {
	return []byte(table + "\x00" + id + "\x00" + field)
}
