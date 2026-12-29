package common

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"nudgebee/runbook/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Golden vectors shared with the other services' rotation tests.
const (
	goldenKeyA = "1111111111111111111111111111111111111111111111111111111111111111"
	goldenKeyB = "2222222222222222222222222222222222222222222222222222222222222222"
	goldenCTA  = "a1a1a1a1a1a1a1a1a1a1a1a16fa5f4e19c470579a69deba0456236d652def77a138a07a7984c87f615231ed0c7554f"
	goldenCTB  = "b2b2b2b2b2b2b2b2b2b2b2b2da4708344b05defb161487a18eb4015de6db6fc25f5092f6268385f283c0c8e665fcdd"
)

func withKeys(t *testing.T, key, previous string) {
	t.Helper()
	prevKey, prevPrevious := config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious
	t.Cleanup(func() {
		config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = prevKey, prevPrevious
	})
	config.Config.NudgebeeEncryptionKey, config.Config.NudgebeeEncryptionKeyPrevious = key, previous
}

func TestDecrypt_KeyAndPreviousBothDecrypt(t *testing.T) {
	withKeys(t, goldenKeyB, goldenKeyA)

	got, err := Decrypt(goldenCTB)
	require.NoError(t, err)
	assert.Equal(t, "rotation-vector-new", got)

	got, err = Decrypt(goldenCTA)
	require.NoError(t, err)
	assert.Equal(t, "rotation-vector-old", got)
}

func TestDecrypt_WithoutPreviousOldCiphertextFails(t *testing.T) {
	withKeys(t, goldenKeyB, "")

	_, err := Decrypt(goldenCTA)
	assert.Error(t, err)

	got, err := Decrypt(goldenCTB)
	require.NoError(t, err)
	assert.Equal(t, "rotation-vector-new", got)
}

func TestEncrypt_UsesKeyOnlyAndRoundTrips(t *testing.T) {
	withKeys(t, goldenKeyB, goldenKeyA)

	ct, err := Encrypt("hello")
	require.NoError(t, err)
	got, err := Decrypt(ct)
	require.NoError(t, err)
	assert.Equal(t, "hello", got)

	// Sealed under KEY (B), not PREVIOUS (A): readable with B alone.
	withKeys(t, goldenKeyB, "")
	got, err = Decrypt(ct)
	require.NoError(t, err)
	assert.Equal(t, "hello", got)
}

func TestDecrypt_ShortCiphertextErrors(t *testing.T) {
	withKeys(t, goldenKeyB, "")
	_, err := Decrypt("abcd")
	assert.Error(t, err)
}

func TestKeyFingerprint(t *testing.T) {
	key, _ := hex.DecodeString(goldenKeyA)
	sum := sha256.Sum256(key)
	assert.Equal(t, hex.EncodeToString(sum[:])[:8], KeyFingerprint(goldenKeyA))
	assert.Len(t, KeyFingerprint(goldenKeyA), 8)
	assert.Empty(t, KeyFingerprint(""))
	assert.Empty(t, KeyFingerprint("not-hex"))
}
