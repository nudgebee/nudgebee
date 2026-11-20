package observability

import (
	"testing"

	"nudgebee/services/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// FetchLogRequest.Timeout is json:"-": only the server sets it. Before the decoder
// honoured json:"-", a logs_query body {"-": 3.6e12} set a one-hour Timeout, which
// the Loki relay path passes on as the relay call's timeout with one attempt.
func TestFetchLogRequestTimeoutIsNotSetFromTheRequest(t *testing.T) {
	var req FetchLogRequest
	require.NoError(t, common.UnmarshalMapToStruct(map[string]any{"query": "{app=\"web\"}", "-": 3.6e12}, &req))
	assert.Zero(t, req.Timeout)
}
