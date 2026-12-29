package common

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"nudgebee/collector/cloud/config"
)

func Encrypt(message string) (string, error) {
	key, err := hex.DecodeString(config.Config.NudgebeeEncryptionKey)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	aesgcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, aesgcm.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	prefix := nonce

	ciphertext := aesgcm.Seal(prefix, nonce, []byte(message), nil)
	s := hex.EncodeToString(ciphertext)
	return s, err
}

// Decrypt opens a hex(nonce‖ct‖tag) value with NUDGEBEE_ENCRYPTION_KEY, then
// with NUDGEBEE_ENCRYPTION_KEY_PREVIOUS when that is set, so stored values stay
// readable while the key is rotated. The format carries no key id; GCM
// authenticates, so trying each key is safe.
func Decrypt(encrypted string) (string, error) {
	// Handle empty or whitespace-only strings
	if len(encrypted) == 0 {
		return "", fmt.Errorf("encrypted string is empty")
	}

	data, err := hex.DecodeString(encrypted)
	if err != nil {
		return "", fmt.Errorf("failed to decode hex string: %w", err)
	}

	// Validate minimum length for IV (12 bytes for GCM nonce)
	if len(data) < 12 {
		return "", fmt.Errorf("encrypted data too short: expected at least 12 bytes, got %d bytes", len(data))
	}

	iv, ciphertext := data[:12], data[12:]

	plaintext, err := openWithKey(config.Config.NudgebeeEncryptionKey, iv, ciphertext)
	if err == nil || config.Config.NudgebeeEncryptionKeyPrevious == "" {
		return plaintext, err
	}
	if plaintext, prevErr := openWithKey(config.Config.NudgebeeEncryptionKeyPrevious, iv, ciphertext); prevErr == nil {
		return plaintext, nil
	}
	return "", err
}

func openWithKey(hexKey string, iv, ciphertext []byte) (string, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	aesgcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	plaintext, err := aesgcm.Open(nil, iv, ciphertext, nil)
	if err != nil {
		return "", err
	}

	return string(plaintext), nil
}

// CheckEncryptionKeys fails when NUDGEBEE_ENCRYPTION_KEY_PREVIOUS is set but is
// not 64 hex chars, and logs the fingerprints of the configured keys (never the
// keys). Call it once at startup.
func CheckEncryptionKeys() error {
	previous := config.Config.NudgebeeEncryptionKeyPrevious
	if previous != "" {
		if b, err := hex.DecodeString(previous); err != nil || len(b) != 32 {
			return errors.New("NUDGEBEE_ENCRYPTION_KEY_PREVIOUS must be 64 hex chars (32 bytes)")
		}
	}
	attrs := []any{"encryption_key_fp", keyFingerprint(config.Config.NudgebeeEncryptionKey)}
	if previous != "" {
		attrs = append(attrs, "encryption_key_previous_fp", keyFingerprint(previous))
	}
	slog.Info("encryption keys loaded", attrs...)
	return nil
}

// keyFingerprint is the first 8 hex chars of sha256 over the decoded key bytes.
func keyFingerprint(hexKey string) string {
	if hexKey == "" {
		return "unset"
	}
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return fmt.Sprintf("invalid(len=%d)", len(hexKey))
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:8]
}

func Encode(message string) string {
	hash := sha1.New()
	hash.Write([]byte(message))
	return hex.EncodeToString(hash.Sum(nil))
}
