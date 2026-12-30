package common

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"nudgebee/runbook/config"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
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

// Decrypt opens a value sealed by Encrypt. It tries NudgebeeEncryptionKey
// first, then NudgebeeEncryptionKeyPrevious when that is set, so values written
// under either key stay readable while the key is rotated. The format carries
// no key id; AES-GCM authenticates, so a wrong key fails instead of returning
// garbage, which makes trying each key safe.
func Decrypt(encrypted string) (string, error) {
	data, err := hex.DecodeString(encrypted)
	if err != nil {
		return "", err
	}
	if len(data) < gcmNonceSize {
		return "", errors.New("ciphertext shorter than nonce")
	}

	plaintext, err := decryptWithKey(config.Config.NudgebeeEncryptionKey, data)
	if err == nil {
		return plaintext, nil
	}
	if previous := config.Config.NudgebeeEncryptionKeyPrevious; previous != "" {
		if plaintext, prevErr := decryptWithKey(previous, data); prevErr == nil {
			return plaintext, nil
		}
	}
	return "", err
}

const gcmNonceSize = 12

func decryptWithKey(hexKey string, data []byte) (string, error) {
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

	iv, ciphertext := data[:gcmNonceSize], data[gcmNonceSize:]
	plaintext, err := aesgcm.Open(nil, iv, ciphertext, nil)
	if err != nil {
		return "", err
	}

	return string(plaintext), nil
}

// KeyFingerprint identifies a hex-encoded key without revealing it: the first 8
// hex characters of sha256 over the decoded key bytes. Empty for an empty or
// non-hex key. This is the only form in which a key may appear in logs.
func KeyFingerprint(hexKey string) string {
	if hexKey == "" {
		return ""
	}
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:8]
}

// LogEncryptionKeyFingerprints logs which keys this process encrypts and
// decrypts with, so a rotation can confirm every pod picked up the new config.
func LogEncryptionKeyFingerprints() {
	slog.Info("encryption keys loaded",
		"encryption_key_fp", KeyFingerprint(config.Config.NudgebeeEncryptionKey),
		"encryption_key_previous_fp", KeyFingerprint(config.Config.NudgebeeEncryptionKeyPrevious))
}

func Encode(message string) string {
	hash := sha1.New()
	hash.Write([]byte(message))
	return hex.EncodeToString(hash.Sum(nil))
}

func GenerateUUID() string {
	uuid, _ := uuid.NewRandom()
	return uuid.String()
}

func GenerateRandomHexString(n int) string {
	bytes := make([]byte, 36)
	_, _ = rand.Read(bytes)
	return hex.EncodeToString(bytes)
}

func HashKey(key string) (string, error) {
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(key), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hashedPassword), nil
}

func ValidateHashKey(password, hashedPassword string) error {
	err := bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password))
	if err != nil {
		return errors.New("invalid password")
	}
	return nil
}
