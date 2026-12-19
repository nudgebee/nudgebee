package observability

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync/atomic"
	"testing"

	"nudgebee/services/integrations/orionclient"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #44106. Every query sent to an Orion server is checked for credential reads
// (orionclient.refuseCredentialReads). That check must never trip on what the
// query builders produce, or every Orion chart fails. Each statement is sent to a
// stand-in server; a refused one would never arrive.
func TestOrionBuildersPassTheCredentialCheck(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	cfg := orionclient.Config{BaseURL: srv.URL}

	statements := map[string]string{}
	for k, q := range buildOrionVMQueries(RequestMetadata{VMInstance: "1"}, orionVMKeyList()) {
		statements["vm/"+k] = q
	}
	for k, q := range buildOrionVMFleetQueries(orionVMFleetKeyList()) {
		statements["fleet/"+k] = q
	}
	for _, p := range orionNodeProbes(RequestMetadata{VMIP: "10.0.0.1", VMHostname: "db-01"}) {
		statements["probe/"+p.Using] = p.Query
	}
	keys := make([]string, 0, len(statements))
	for k := range statements {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		_, err := cfg.Query(context.Background(), statements[k], nil)
		require.NoError(t, err, "%s was refused by the credential check:\n%s", k, statements[k])
	}
	assert.Equal(t, int32(len(statements)), atomic.LoadInt32(&hits), "every built statement reached the server")
}
