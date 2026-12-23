package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"strings"
)

const encPrefix = "enc:v1:"

// EncryptAtRest encrypts plaintext using AES-256-GCM derived from secretKey.
// If secretKey is empty, returns plaintext unchanged.
func EncryptAtRest(plaintext, secretKey string) (string, error) {
	if plaintext == "" || secretKey == "" {
		return plaintext, nil
	}
	if strings.HasPrefix(plaintext, encPrefix) {
		return plaintext, nil
	}
	key := sha256.Sum256([]byte(secretKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(ct), nil
}

// DecryptAtRest decrypts values encrypted by EncryptAtRest.
// Unencrypted legacy values are returned unchanged.
func DecryptAtRest(stored, secretKey string) (string, error) {
	if !strings.HasPrefix(stored, encPrefix) {
		return stored, nil
	}
	if secretKey == "" {
		return "", errors.New("LITEPAY_SECRET_KEY is required to decrypt stored credentials")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return "", err
	}
	key := sha256.Sum256([]byte(secretKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns {
		return "", errors.New("invalid encrypted payload")
	}
	pt, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}
