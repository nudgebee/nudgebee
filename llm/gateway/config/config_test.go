package config

import "testing"

func TestCheckEncryptionKeys(t *testing.T) {
	keyA := "1111111111111111111111111111111111111111111111111111111111111111"
	prevKey, prevPrevious := Config.NudgebeeEncryptionKey, Config.NudgebeeEncryptionKeyPrevious
	t.Cleanup(func() { Config.NudgebeeEncryptionKey, Config.NudgebeeEncryptionKeyPrevious = prevKey, prevPrevious })

	Config.NudgebeeEncryptionKey = "2222222222222222222222222222222222222222222222222222222222222222"
	Config.NudgebeeEncryptionKeyPrevious = keyA
	if err := CheckEncryptionKeys(); err != nil {
		t.Fatalf("valid keys: %v", err)
	}
	for _, bad := range []string{"zz", keyA[:62], keyA + "11", "g" + keyA[1:]} {
		Config.NudgebeeEncryptionKeyPrevious = bad
		if err := CheckEncryptionKeys(); err == nil {
			t.Fatalf("PREVIOUS=%q accepted, want an error", bad)
		}
	}
	if got := keyFingerprint(keyA); got != "02d449a3" {
		t.Fatalf("keyFingerprint(KEY_A) = %q", got)
	}
}
