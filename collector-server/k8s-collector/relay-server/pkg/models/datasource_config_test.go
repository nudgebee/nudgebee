package models

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// api-server sends the sealed credentials in both the push and the pre-save
// test; the relay re-marshals what it decoded to the forager, so a field this
// struct lacks is dropped without an error.
func TestDatasourceConfig_KeepsSealedCredentials(t *testing.T) {
	in := `{"account_id":"acc","datasources":[{"id":"ds","type":"es","proxy_type":"http-proxy","config":{"base_url":"https://es:9200"},` +
		`"credential_source":"cloud_push","credentials_enc":"c2VhbGVk","enc_key_id":"659226647892f6c0"}]}`

	var push ProxyConfigPushRequest
	require.NoError(t, json.Unmarshal([]byte(in), &push))
	out, err := json.Marshal(DatasourceConfigPush{Datasources: push.Datasources})
	require.NoError(t, err)
	assert.Contains(t, string(out), `"credentials_enc":"c2VhbGVk"`)
	assert.Contains(t, string(out), `"enc_key_id":"659226647892f6c0"`)

	var test TestDatasourceConfigRequest
	require.NoError(t, json.Unmarshal([]byte(`{"account_id":"acc","datasource":{"id":"","credentials_enc":"c2VhbGVk","enc_key_id":"k"}}`), &test))
	assert.Equal(t, "c2VhbGVk", test.Datasource.CredentialsEnc)
	assert.Equal(t, "k", test.Datasource.EncKeyID)
}
