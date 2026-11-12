package ticket

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nudgebee/runbook/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func serveTicketServer(t *testing.T, token string) *http.Header {
	t.Helper()
	captured := &http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*captured = r.Header.Clone()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	origURL, origToken := config.Config.TicketServerEndpoint, config.Config.ServiceApiServerToken
	config.Config.TicketServerEndpoint, config.Config.ServiceApiServerToken = srv.URL, token
	t.Cleanup(func() {
		config.Config.TicketServerEndpoint, config.Config.ServiceApiServerToken = origURL, origToken
	})
	return captured
}

// ticket-server is moving to reject callers without the service token.
func TestTicketServerCallsSendTheServiceToken(t *testing.T) {
	headers := serveTicketServer(t, "test-token")
	resp, err := ticketServerPost("/tickets/rpc/assign", map[string]string{"x-tenant-id": "t1"}, map[string]any{})
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, "test-token", headers.Get("X-ACTION-TOKEN"))
	assert.Equal(t, "t1", headers.Get("x-tenant-id"))
}

func TestTicketServerCallsOmitAnUnsetServiceToken(t *testing.T) {
	headers := serveTicketServer(t, "")
	resp, err := ticketServerPost("/tickets/rpc/assign", map[string]string{}, map[string]any{})
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Empty(t, headers.Values("X-ACTION-TOKEN"))
}

// A ticket-server call built anywhere but ticketServerPost would go out without
// the token, and fail once ticket-server enforces it. The cron triggers that
// call ticket-server carry the token in cron_triggers.yaml instead.
func TestTicketServerIsCalledOnlyThroughItsHelper(t *testing.T) {
	var uses []string
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != root && (d.Name() == "vendor" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasPrefix(filepath.ToSlash(path), "../../config/") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for range strings.Count(string(src), "Config.TicketServerEndpoint") {
			uses = append(uses, filepath.ToSlash(path))
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"../../services/ticket/service.go"}, uses, "call ticket-server through ticketServerPost")
}
