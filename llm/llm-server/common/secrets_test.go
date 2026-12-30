package common

import (
	"testing"

	"nudgebee/llm/config"
)

// Golden vectors shared by every NUDGEBEE_ENCRYPTION_KEY helper's tests.
const (
	rotationKeyA = "1111111111111111111111111111111111111111111111111111111111111111"
	rotationKeyB = "2222222222222222222222222222222222222222222222222222222222222222"
	rotationCTA  = "a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f"
	rotationCTB  = "b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd"
)

func setRotationKeys(t *testing.T, key, previous string) {
	t.Helper()
	prevKey, prevPrevious := config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious
	config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = key, previous
	t.Cleanup(func() {
		config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = prevKey, prevPrevious
	})
}

func TestDecryptTriesPreviousKey(t *testing.T) {
	setRotationKeys(t, rotationKeyB, rotationKeyA)
	for ct, want := range map[string]string{rotationCTA: "rotation-vector-old", rotationCTB: "rotation-vector-new"} {
		got, err := Decrypt(ct)
		if err != nil || got != want {
			t.Fatalf("Decrypt(%s…) = %q, %v; want %q", ct[:8], got, err, want)
		}
	}
}

func TestDecryptWithoutPreviousRejectsOldCiphertext(t *testing.T) {
	setRotationKeys(t, rotationKeyB, "")
	if got, err := Decrypt(rotationCTA); err == nil {
		t.Fatalf("Decrypt(CT_A) under KEY_B alone = %q, want an error", got)
	}
}

func TestCheckEncryptionKeys(t *testing.T) {
	setRotationKeys(t, rotationKeyB, rotationKeyA)
	if err := CheckEncryptionKeys(); err != nil {
		t.Fatalf("valid keys: %v", err)
	}
	for _, bad := range []string{"zz", rotationKeyA[:62], rotationKeyA + "11", "g" + rotationKeyA[1:]} {
		setRotationKeys(t, rotationKeyB, bad)
		if err := CheckEncryptionKeys(); err == nil {
			t.Fatalf("PREVIOUS=%q accepted, want an error", bad)
		}
	}
}

func TestKeyFingerprint(t *testing.T) {
	if got := keyFingerprint(rotationKeyA); got != "02d449a3" {
		t.Fatalf("keyFingerprint(KEY_A) = %q", got)
	}
}
