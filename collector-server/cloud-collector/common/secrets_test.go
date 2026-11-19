package common

import (
	"testing"

	"nudgebee/collector/cloud/config"

	"github.com/stretchr/testify/assert"
)

func TestEncrypt(t *testing.T) {
	// Set a dummy encryption key for testing
	oldKey := config.Config.NudgebeeEncryptionKey
	config.Config.NudgebeeEncryptionKey = "6368616e676520746869732070617373"

	defer func() {
		// Restore the original key after the test
		config.Config.NudgebeeEncryptionKey = oldKey
	}()

	data, err := Encrypt(`abc`)
	assert.Nil(t, err) // Expect no error
	assert.NotEmpty(t, data)

	data2, err := Decrypt(data)
	assert.Nil(t, err) // Expect no error
	assert.Equal(t, `abc`, data2)
}

func TestDecryptEmptyString(t *testing.T) {
	// Set a dummy encryption key for testing
	oldKey := config.Config.NudgebeeEncryptionKey
	config.Config.NudgebeeEncryptionKey = "6368616e676520746869732070617373"

	defer func() {
		config.Config.NudgebeeEncryptionKey = oldKey
	}()

	// Test empty string
	_, err := Decrypt("")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "empty")
}

func TestDecryptInvalidHex(t *testing.T) {
	// Set a dummy encryption key for testing
	oldKey := config.Config.NudgebeeEncryptionKey
	config.Config.NudgebeeEncryptionKey = "6368616e676520746869732070617373"

	defer func() {
		config.Config.NudgebeeEncryptionKey = oldKey
	}()

	// Test invalid hex string
	_, err := Decrypt("not-valid-hex")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "hex")
}

func TestDecryptTooShort(t *testing.T) {
	// Set a dummy encryption key for testing
	oldKey := config.Config.NudgebeeEncryptionKey
	config.Config.NudgebeeEncryptionKey = "6368616e676520746869732070617373"

	defer func() {
		config.Config.NudgebeeEncryptionKey = oldKey
	}()

	// Test data shorter than 12 bytes (24 hex chars)
	// "abcdef" is only 3 bytes when decoded
	_, err := Decrypt("abcdef")
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "too short")
}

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
		assert.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func TestDecryptWithoutPreviousRejectsOldCiphertext(t *testing.T) {
	setRotationKeys(t, rotationKeyB, "")
	_, err := Decrypt(rotationCTA)
	assert.Error(t, err)
}

func TestEncryptUsesOnlyPrimaryKey(t *testing.T) {
	setRotationKeys(t, rotationKeyB, rotationKeyA)
	enc, err := Encrypt("rotated")
	assert.NoError(t, err)
	got, err := Decrypt(enc)
	assert.NoError(t, err)
	assert.Equal(t, "rotated", got)

	setRotationKeys(t, rotationKeyA, "")
	_, err = Decrypt(enc)
	assert.Error(t, err, "Encrypt must use only the primary key")
}

func TestCheckEncryptionKeys(t *testing.T) {
	setRotationKeys(t, rotationKeyB, rotationKeyA)
	assert.NoError(t, CheckEncryptionKeys())
	for _, bad := range []string{"zz", rotationKeyA[:62], rotationKeyA + "11", "g" + rotationKeyA[1:]} {
		setRotationKeys(t, rotationKeyB, bad)
		assert.Error(t, CheckEncryptionKeys(), "PREVIOUS=%q", bad)
	}
	assert.Equal(t, "02d449a3", keyFingerprint(rotationKeyA))
}
