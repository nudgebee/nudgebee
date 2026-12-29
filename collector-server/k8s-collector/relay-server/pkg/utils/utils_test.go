package utils

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"testing"
)

// Golden vectors shared by every NUDGEBEE_ENCRYPTION_KEY helper's tests.
const (
	rotationKeyA = "1111111111111111111111111111111111111111111111111111111111111111"
	rotationKeyB = "2222222222222222222222222222222222222222222222222222222222222222"
	rotationCTA  = "a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f"
	rotationCTB  = "b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd"
)

func TestDecryptTriesPreviousKey(t *testing.T) {
	keys := []string{rotationKeyB, rotationKeyA}
	for ct, want := range map[string]string{rotationCTA: "rotation-vector-old", rotationCTB: "rotation-vector-new"} {
		got, err := Decrypt(keys, ct)
		if err != nil || got != want {
			t.Fatalf("Decrypt(%s…) = %q, %v; want %q", ct[:8], got, err, want)
		}
	}
}

func TestDecryptWithoutPreviousRejectsOldCiphertext(t *testing.T) {
	if got, err := Decrypt([]string{rotationKeyB, ""}, rotationCTA); err == nil {
		t.Fatalf("Decrypt(CT_A) under KEY_B alone = %q, want an error", got)
	}
	if _, err := Decrypt([]string{"", ""}, rotationCTA); err == nil {
		t.Fatal("Decrypt with no key configured succeeded")
	}
}

// relay-server has no Encrypt; seal with KEY_B the way the other services do
// and check the value opens under [B, A] and not under A alone.
func TestDecryptRoundTripsPrimaryKeyCiphertext(t *testing.T) {
	key, _ := hex.DecodeString(rotationKeyB)
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	ct := hex.EncodeToString(gcm.Seal(nonce, nonce, []byte("rotated"), nil))

	if got, err := Decrypt([]string{rotationKeyB, rotationKeyA}, ct); err != nil || got != "rotated" {
		t.Fatalf("round trip = %q, %v", got, err)
	}
	if _, err := Decrypt([]string{rotationKeyA}, ct); err == nil {
		t.Fatal("KEY_B ciphertext decrypted under KEY_A alone")
	}
}
