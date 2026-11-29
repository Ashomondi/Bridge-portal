package billing

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

const passkeyCipherVersionPrefix = "v1:"

var (
	// ErrInvalidPasskeyKey indicates the configured AES-256 passkey encryption key is missing or malformed.
	ErrInvalidPasskeyKey = errors.New("billing: invalid Daraja passkey encryption key")
	// ErrPasskeyDecryptFailed indicates stored passkey ciphertext could not be authenticated or decrypted.
	ErrPasskeyDecryptFailed = errors.New("billing: failed to decrypt Daraja passkey")
)

// PasskeyCipher encrypts and decrypts per-school Daraja passkeys stored in
// school_mpesa_configs.passkey_encrypted using AES-256-GCM.
type PasskeyCipher struct {
	aead cipher.AEAD
}

// NewPasskeyCipher constructs an AES-256-GCM cipher from a base64-encoded 32-byte key.
// Validation errors never echo key material.
func NewPasskeyCipher(base64Key string) (*PasskeyCipher, error) {
	trimmed := strings.TrimSpace(base64Key)
	if trimmed == "" {
		return nil, ErrInvalidPasskeyKey
	}
	rawKey, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil || len(rawKey) != 32 {
		return nil, ErrInvalidPasskeyKey
	}
	block, err := aes.NewCipher(rawKey)
	if err != nil {
		return nil, ErrInvalidPasskeyKey
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrInvalidPasskeyKey
	}
	return &PasskeyCipher{aead: aead}, nil
}

// Encrypt seals a non-empty Daraja passkey using a fresh random GCM nonce.
func (c *PasskeyCipher) Encrypt(plaintext string) (string, error) {
	if c == nil || c.aead == nil {
		return "", ErrInvalidPasskeyKey
	}
	trimmed := strings.TrimSpace(plaintext)
	if trimmed == "" {
		return "", errors.New("billing: passkey plaintext is required")
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", errors.New("billing: failed to generate passkey nonce")
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(trimmed), nil)
	return passkeyCipherVersionPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt authenticates and decrypts a versioned AES-256-GCM passkey ciphertext.
// Errors never include the ciphertext or plaintext.
func (c *PasskeyCipher) Decrypt(ciphertext string) (string, error) {
	if c == nil || c.aead == nil {
		return "", ErrPasskeyDecryptFailed
	}
	trimmed := strings.TrimSpace(ciphertext)
	if !strings.HasPrefix(trimmed, passkeyCipherVersionPrefix) {
		return "", ErrPasskeyDecryptFailed
	}
	encoded := strings.TrimPrefix(trimmed, passkeyCipherVersionPrefix)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", ErrPasskeyDecryptFailed
	}
	nonceSize := c.aead.NonceSize()
	if len(raw) <= nonceSize {
		return "", ErrPasskeyDecryptFailed
	}
	nonce := raw[:nonceSize]
	sealed := raw[nonceSize:]
	plaintext, err := c.aead.Open(nil, nonce, sealed, nil)
	if err != nil {
		return "", ErrPasskeyDecryptFailed
	}
	result := strings.TrimSpace(string(plaintext))
	if result == "" {
		return "", ErrPasskeyDecryptFailed
	}
	return result, nil
}
