package common

import (
	"testing"

	"nudgebee/services/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncryptDescrypt(t *testing.T) {
	// Encrypt/Decrypt is pure crypto; set a fixed valid AES-256 key so the
	// round-trip is self-contained instead of panicking when the key is unset.
	orig := config.Config.NudgebeeEncryptionKey
	config.Config.NudgebeeEncryptionKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	defer func() { config.Config.NudgebeeEncryptionKey = orig }()

	t.Run("TestTimeDecoding", func(t *testing.T) {
		data := "mysupersecretkey"
		encrypted, err := Encrypt(data)

		assert.Nil(t, err)

		decrypted, err := Decrypt(encrypted)

		assert.Nil(t, err)
		assert.Equal(t, data, decrypted)
	})
}

func TestHashPassword(t *testing.T) {
	t.Run("TestTimeDecoding", func(t *testing.T) {
		data := "mysupersecretkey"
		hashedPassword, err := HashPassword(data)

		assert.Nil(t, err)

		err = ValidateHashPassword(data, hashedPassword)
		assert.Nil(t, err)
	})
}

// Golden vectors for the key-rotation contract shared by every encryption
// helper: hex(nonce12 || ciphertext || tag16), AES-256-GCM, no AAD.
const (
	rotationKeyA = "1111111111111111111111111111111111111111111111111111111111111111"
	rotationKeyB = "2222222222222222222222222222222222222222222222222222222222222222"
	rotationCTA  = "a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f"
	rotationCTB  = "b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd"
	rotationPTA  = "rotation-vector-old"
	rotationPTB  = "rotation-vector-new"
)

func withKeys(t *testing.T, key, previous string) {
	t.Helper()
	origKey, origPrev := config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious
	config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = key, previous
	t.Cleanup(func() {
		config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = origKey, origPrev
	})
}

func TestDecryptKeyRotation(t *testing.T) {
	cases := []struct {
		name, key, previous, ciphertext string
		wantPlain                       string
		wantSlot                        KeySlot
	}{
		{"primary only, its own ciphertext", rotationKeyA, "", rotationCTA, rotationPTA, KeySlotPrimary},
		{"phase B: new key primary opens new ciphertext", rotationKeyB, rotationKeyA, rotationCTB, rotationPTB, KeySlotPrimary},
		{"phase B: previous key opens old ciphertext", rotationKeyB, rotationKeyA, rotationCTA, rotationPTA, KeySlotPrevious},
		{"phase A: primary opens old ciphertext", rotationKeyA, rotationKeyB, rotationCTA, rotationPTA, KeySlotPrimary},
		{"phase A: previous key opens new ciphertext", rotationKeyA, rotationKeyB, rotationCTB, rotationPTB, KeySlotPrevious},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withKeys(t, tc.key, tc.previous)

			plain, slot, err := DecryptWithSlot(tc.ciphertext)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPlain, plain)
			assert.Equal(t, tc.wantSlot, slot)

			plain, err = Decrypt(tc.ciphertext)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPlain, plain)
		})
	}

	t.Run("without previous, the other key's ciphertext fails", func(t *testing.T) {
		withKeys(t, rotationKeyB, "")

		plain, slot, err := DecryptWithSlot(rotationCTA)
		require.Error(t, err)
		assert.Empty(t, plain)
		assert.Equal(t, KeySlotNone, slot)
	})

	t.Run("a value neither key opens fails", func(t *testing.T) {
		withKeys(t, rotationKeyA, rotationKeyA)

		_, slot, err := DecryptWithSlot(rotationCTB)
		require.Error(t, err)
		assert.Equal(t, KeySlotNone, slot)
	})

	t.Run("plaintext and short hex fail cleanly", func(t *testing.T) {
		withKeys(t, rotationKeyB, rotationKeyA)

		for _, v := range []string{"sk-plain-api-key", "deadbeef", ""} {
			_, slot, err := DecryptWithSlot(v)
			assert.Error(t, err, v)
			assert.Equal(t, KeySlotNone, slot, v)
		}
	})
}

func TestEncryptUsesPrimaryKeyOnly(t *testing.T) {
	withKeys(t, rotationKeyB, rotationKeyA)
	sealed, err := Encrypt("fresh-secret")
	require.NoError(t, err)

	withKeys(t, rotationKeyB, "")
	plain, err := Decrypt(sealed)
	require.NoError(t, err)
	assert.Equal(t, "fresh-secret", plain)

	withKeys(t, rotationKeyA, "")
	_, err = Decrypt(sealed)
	assert.Error(t, err, "the previous key must never be used to encrypt")
}
