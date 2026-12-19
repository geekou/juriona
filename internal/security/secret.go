package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
)

func Seal(masterKey, plaintext string) ([]byte, error) {
	if masterKey == "" {
		return nil, fmt.Errorf("encryption key is not configured")
	}
	block, err := aes.NewCipher(deriveKey(masterKey))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, []byte(plaintext), nil), nil
}

func Open(masterKey string, ciphertext []byte) (string, error) {
	if masterKey == "" {
		return "", fmt.Errorf("encryption key is not configured")
	}
	block, err := aes.NewCipher(deriveKey(masterKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return "", fmt.Errorf("encrypted value is truncated")
	}
	plaintext, err := gcm.Open(nil, ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():], nil)
	if err != nil {
		return "", fmt.Errorf("decrypt credential: %w", err)
	}
	return string(plaintext), nil
}

func deriveKey(masterKey string) []byte { sum := sha256.Sum256([]byte(masterKey)); return sum[:] }
