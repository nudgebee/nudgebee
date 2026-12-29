package common

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"nudgebee/services/config"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

// KeySlot says which configured key opened a ciphertext.
type KeySlot int

const (
	// KeySlotNone: no configured key opened it.
	KeySlotNone KeySlot = iota
	// KeySlotPrimary: NUDGEBEE_ENCRYPTION_KEY opened it.
	KeySlotPrimary
	// KeySlotPrevious: only NUDGEBEE_ENCRYPTION_KEY_PREVIOUS opened it.
	KeySlotPrevious
)

// gcmForKey builds the AES-GCM AEAD for a hex-encoded key.
func gcmForKey(hexKey string) (cipher.AEAD, error) {
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Encrypt seals message under NUDGEBEE_ENCRYPTION_KEY and returns
// hex(nonce12 || ciphertext || tag16). NUDGEBEE_ENCRYPTION_KEY_PREVIOUS is never
// used to encrypt.
func Encrypt(message string) (string, error) {
	aesgcm, err := gcmForKey(config.Config.NudgebeeEncryptionKey)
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

// Decrypt opens a value written by Encrypt. It tries NUDGEBEE_ENCRYPTION_KEY
// first, then NUDGEBEE_ENCRYPTION_KEY_PREVIOUS when that is set, so a key
// rotation never leaves a row unreadable.
func Decrypt(encrypted string) (string, error) {
	plaintext, _, err := DecryptWithSlot(encrypted)
	return plaintext, err
}

// DecryptWithSlot is Decrypt that also reports which key opened the value.
// AES-GCM authenticates, so a wrong key fails cleanly rather than returning
// garbage, which is what makes trying each key safe for a format with no key id.
// On failure the error is the primary key's, and the slot is KeySlotNone.
func DecryptWithSlot(encrypted string) (string, KeySlot, error) {
	data, err := hex.DecodeString(encrypted)
	if err != nil {
		return "", KeySlotNone, err
	}

	// AES-GCM ciphertext is IV (12 bytes) + ciphertext + auth tag (16 bytes).
	if len(data) < 28 {
		return "", KeySlotNone, errors.New("invalid encrypted value: too short")
	}

	iv, ciphertext := data[:12], data[12:]

	plaintext, err := openWithKey(config.Config.NudgebeeEncryptionKey, iv, ciphertext)
	if err == nil {
		return string(plaintext), KeySlotPrimary, nil
	}
	previous := config.Config.NudgebeeEncryptionKeyPrevious
	if previous == "" {
		return "", KeySlotNone, err
	}
	plaintext, prevErr := openWithKey(previous, iv, ciphertext)
	if prevErr != nil {
		return "", KeySlotNone, err
	}
	return string(plaintext), KeySlotPrevious, nil
}

func openWithKey(hexKey string, iv, ciphertext []byte) ([]byte, error) {
	aesgcm, err := gcmForKey(hexKey)
	if err != nil {
		return nil, err
	}
	return aesgcm.Open(nil, iv, ciphertext, nil)
}

// HashTextFast uses sha256 for hashing strings, its fast, but dont use for passwords
func HashTextFast(message string) string {
	hash := sha256.New()
	hash.Write([]byte(message))
	return hex.EncodeToString(hash.Sum(nil))
}

// GenerateUUID generates a random UUID
func GenerateUUID() string {
	uuid, _ := uuid.NewRandom()
	return uuid.String()
}

// GenerateRandomHexString generates n bytes random string
func GenerateRandomHexString(n int) (string, error) {
	bytes := make([]byte, n)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// HashPassword uses bcrypt to hash given key, use it for oneway encryption of passwords or similar secret text
func HashPassword(key string) (string, error) {
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(key), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hashedPassword), nil
}

// ValidateHashPassword compares password && hased password
func ValidateHashPassword(password, hashedPassword string) error {
	err := bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password))
	if err != nil {
		return errors.New("invalid password")
	}
	return nil
}
