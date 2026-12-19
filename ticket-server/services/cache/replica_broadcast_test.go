package cache

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The wire format is shared with every other service on nb_replica_broadcast
// (#40807). docs/fixtures/replica_message.json is the one copy of it.
func TestReplicaMessage_MatchesSharedFixture(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/fixtures/replica_message.json")
	require.NoError(t, err)
	var decoded replicaMessage
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, replicaMessage{
		Type:   "example_changed",
		Keys:   []string{"00000000-0000-0000-0000-000000000001"},
		Sender: "services-server/pod-a",
	}, decoded)
	encoded, err := json.Marshal(decoded)
	require.NoError(t, err)
	assert.JSONEq(t, string(raw), string(encoded))
}

func TestEncodeReplicaMessage_IntegrationChanged(t *testing.T) {
	payload, err := encodeReplicaMessage(ChangeIntegration, []string{"acc-1", "acc-2"})
	require.NoError(t, err)
	var got replicaMessage
	require.NoError(t, json.Unmarshal(payload, &got))
	assert.Equal(t, "integration_changed", got.Type)
	assert.Equal(t, []string{"acc-1", "acc-2"}, got.Keys)
	assert.True(t, strings.HasPrefix(got.Sender, "ticket-server/"), got.Sender)
	assert.Contains(t, got.Sender, "#")
}
