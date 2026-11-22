package db

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"nudgebee/relay-server/pkg/utils"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const atRestTestKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

// encryptLikeAPIServer is api-server's common.Encrypt: AES-GCM, nonce prefix, hex.
func encryptLikeAPIServer(t *testing.T, msg string) string {
	t.Helper()
	key, _ := hex.DecodeString(atRestTestKey)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	nonce := make([]byte, gcm.NonceSize())
	return hex.EncodeToString(gcm.Seal(nonce, nonce, []byte(msg), nil))
}

// With sealing off in api-server (v1), the relay opens the at-rest
// credentials and pushes them over TLS, as it does for Prometheus; a sealed
// entry for the account still wins.
func TestForagerAuthDatasource_AtRestCredentials(t *testing.T) {
	enc := encryptLikeAPIServer(t, `{"bearer_token":"tk_123"}`)
	raw := `{"config":{"base_url":"https://tempo.internal"},"creds":"` + enc + `"}`

	ds, ok := foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", raw, keyDecrypter(atRestTestKey))
	require.True(t, ok)
	assert.Equal(t, map[string]string{"bearer_token": "tk_123"}, ds.Credentials)
	assert.Empty(t, ds.CredentialsEnc)

	_, ok = foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", raw, keyDecrypter("ff"+atRestTestKey[2:]))
	assert.False(t, ok, "undecryptable credentials are left out, not pushed empty")

	sealed := `{"config":{"base_url":"https://t"},"accounts":{"acc-1":{"blob":"YmxvYg==","key_id":"k1"}},"creds":"` + enc + `"}`
	ds, ok = foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", sealed, keyDecrypter(atRestTestKey))
	require.True(t, ok)
	assert.Equal(t, "YmxvYg==", ds.CredentialsEnc)
	assert.Empty(t, ds.Credentials)
}

// The relay's builder matches api-server's: a datasource the forager adds no
// auth to has no stored credentials and is pushed as it is; one that needs
// credentials it lacks is left out.
func TestForagerAuthDatasource_NoAuthIsPushed(t *testing.T) {
	raw := `{"config":{"base_url":"http://tempo.monitoring:3200","datasource_type":"grafana_tempo"}}`
	ds, ok := foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1", raw, keyDecrypter(atRestTestKey))
	require.True(t, ok)
	assert.Equal(t, "http://tempo.monitoring:3200", ds.Config["base_url"])
	assert.Empty(t, ds.Credentials)

	_, ok = foragerAuthDatasource("int-1", "grafana_tempo", "tempo", "acc-1",
		`{"config":{"base_url":"https://t","auth_type":"bearer"}}`, keyDecrypter(atRestTestKey))
	assert.False(t, ok)
}

func keyDecrypter(key string) func(string) (string, error) {
	return func(v string) (string, error) { return utils.Decrypt([]string{key}, v) }
}
