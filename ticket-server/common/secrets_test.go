package common

import "testing"

// testAESKey is a 32-byte (AES-256) key encoded as 64 hex chars.
const testAESKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func withEncryptionKey(t *testing.T, key string) {
	t.Helper()
	original := Config.NudgebeeEncryptionKey
	Config.NudgebeeEncryptionKey = key
	t.Cleanup(func() { Config.NudgebeeEncryptionKey = original })
}

func TestEncode(t *testing.T) {
	// SHA-1 of "hello" is a well-known fixed digest.
	const want = "aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d"
	if got := Encode("hello"); got != want {
		t.Errorf("Encode(\"hello\") = %q, want %q", got, want)
	}
	// Encode is deterministic — calling it twice on the same input yields the
	// same digest. Assigning to locals first avoids staticcheck SA4000
	// (identical expressions on both sides of '!=').
	first := Encode("x")
	second := Encode("x")
	if first != second {
		t.Error("Encode is not deterministic for the same input")
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	withEncryptionKey(t, testAESKey)

	for _, msg := range []string{"", "hello world", "p@ssw0rd-with-symbols!#$"} {
		enc, err := Encrypt(msg)
		if err != nil {
			t.Fatalf("Encrypt(%q) error: %v", msg, err)
		}
		dec, err := Decrypt(enc)
		if err != nil {
			t.Fatalf("Decrypt() error for %q: %v", msg, err)
		}
		if dec != msg {
			t.Errorf("round-trip mismatch: got %q, want %q", dec, msg)
		}
	}
}

func TestDecryptStripsEncPrefix(t *testing.T) {
	withEncryptionKey(t, testAESKey)

	enc, err := Encrypt("payload")
	if err != nil {
		t.Fatalf("Encrypt error: %v", err)
	}
	dec, err := Decrypt("enc:" + enc)
	if err != nil {
		t.Fatalf("Decrypt with enc: prefix error: %v", err)
	}
	if dec != "payload" {
		t.Errorf("got %q, want %q", dec, "payload")
	}
}

func TestEncryptProducesDistinctCiphertexts(t *testing.T) {
	withEncryptionKey(t, testAESKey)

	a, err := Encrypt("same")
	if err != nil {
		t.Fatalf("Encrypt error: %v", err)
	}
	b, err := Encrypt("same")
	if err != nil {
		t.Fatalf("Encrypt error: %v", err)
	}
	if a == b {
		t.Error("expected distinct ciphertexts for repeated encryption (random nonce)")
	}
}

func TestDecryptTooShort(t *testing.T) {
	withEncryptionKey(t, testAESKey)

	// 10 bytes (20 hex chars) — below the 12-byte IV + 16-byte tag minimum.
	if _, err := Decrypt("00112233445566778899"); err == nil {
		t.Error("expected error for too-short ciphertext, got nil")
	}
}

// Golden vectors shared by every NUDGEBEE_ENCRYPTION_KEY helper's tests.
const (
	rotationKeyA = "1111111111111111111111111111111111111111111111111111111111111111"
	rotationKeyB = "2222222222222222222222222222222222222222222222222222222222222222"
	rotationCTA  = "a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f"
	rotationCTB  = "b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd"
)

func withRotationKeys(t *testing.T, key, previous string) {
	t.Helper()
	withEncryptionKey(t, key)
	original := Config.NudgebeeEncryptionKeyPrevious
	Config.NudgebeeEncryptionKeyPrevious = previous
	t.Cleanup(func() { Config.NudgebeeEncryptionKeyPrevious = original })
}

func TestDecryptTriesPreviousKey(t *testing.T) {
	withRotationKeys(t, rotationKeyB, rotationKeyA)
	for ct, want := range map[string]string{
		rotationCTA: "rotation-vector-old", rotationCTB: "rotation-vector-new", "enc:" + rotationCTA: "rotation-vector-old",
	} {
		got, err := Decrypt(ct)
		if err != nil || got != want {
			t.Fatalf("Decrypt(%s…) = %q, %v; want %q", ct[:8], got, err, want)
		}
	}
}

func TestDecryptWithoutPreviousRejectsOldCiphertext(t *testing.T) {
	withRotationKeys(t, rotationKeyB, "")
	if got, err := Decrypt(rotationCTA); err == nil {
		t.Fatalf("Decrypt(CT_A) under KEY_B alone = %q, want an error", got)
	}
}

func TestEncryptUsesOnlyPrimaryKey(t *testing.T) {
	withRotationKeys(t, rotationKeyB, rotationKeyA)
	enc, err := Encrypt("rotated")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if got, err := Decrypt(enc); err != nil || got != "rotated" {
		t.Fatalf("round trip = %q, %v", got, err)
	}
	withRotationKeys(t, rotationKeyA, "")
	if got, err := Decrypt(enc); err == nil {
		t.Fatalf("ciphertext decrypted under KEY_A alone (%q); Encrypt must use only the primary key", got)
	}
}

func TestCheckEncryptionKeys(t *testing.T) {
	withRotationKeys(t, rotationKeyB, rotationKeyA)
	if err := CheckEncryptionKeys(); err != nil {
		t.Fatalf("valid keys: %v", err)
	}
	for _, bad := range []string{"zz", rotationKeyA[:62], rotationKeyA + "11", "g" + rotationKeyA[1:]} {
		withRotationKeys(t, rotationKeyB, bad)
		if err := CheckEncryptionKeys(); err == nil {
			t.Fatalf("PREVIOUS=%q accepted, want an error", bad)
		}
	}
	if got := keyFingerprint(rotationKeyA); got != "02d449a3" {
		t.Fatalf("keyFingerprint(KEY_A) = %q", got)
	}
}
