package cache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"time"

	"nudgebee/tickets-server/common"
)

// replicaBroadcastChannel is the Redis pub/sub channel every pod of
// services-server, llm-server and rag-server listens on (#40807).
// ticket-server only publishes to it. Design: the 2026-10 replica broadcast
// entries in docs/architecture-decisions.md.
const replicaBroadcastChannel = "nb_replica_broadcast"

// ChangeIntegration has the same value as services-server's and llm-server's
// ChangeIntegration; its keys are account ids.
const ChangeIntegration = "integration_changed"

// replicaMessage is the wire format; the one sample of it is
// docs/fixtures/replica_message.json.
type replicaMessage struct {
	Type   string   `json:"type"`
	Keys   []string `json:"keys,omitempty"`
	Sender string   `json:"sender"`
}

// replicaPublishTimeout bounds one publish, made inline by the caller.
const replicaPublishTimeout = 500 * time.Millisecond

// replicaSender names this process: "ticket-server/<pod>#<random>". The random
// part keeps it unique even when pods share a hostname.
var replicaSender = sync.OnceValue(func() string {
	host, _ := os.Hostname()
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	return common.SERVICE_NAME + "/" + host + "#" + hex.EncodeToString(suffix)
})

func encodeReplicaMessage(changeType string, keys []string) ([]byte, error) {
	return json.Marshal(replicaMessage{Type: changeType, Keys: keys, Sender: replicaSender()})
}

// PublishReplicaBroadcast tells every pod of every listening service that
// keys of changeType changed. Call it after the write has committed.
// Best-effort: a failure is logged and never returned. When the cache
// provider is not redis there is no broadcast and other services see the
// change at their caches' expiry.
func PublishReplicaBroadcast(ctx context.Context, changeType string, keys ...string) {
	if len(keys) == 0 {
		return
	}
	if common.Config.CacheProvider != "redis" {
		return
	}
	initManager() // sync.Once: redisClient is safe to read after it returns
	client := redisClient
	if client == nil {
		slog.WarnContext(ctx, "replica broadcast: redis client unavailable", "type", changeType)
		return
	}
	payload, err := encodeReplicaMessage(changeType, keys)
	if err != nil {
		slog.WarnContext(ctx, "replica broadcast: failed to encode message", "type", changeType, "error", err)
		return
	}
	// Detached from the request so a client disconnect after the write does
	// not drop the message; bounded so a hung Redis cannot hold the caller.
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replicaPublishTimeout)
	defer cancel()
	if err := client.Publish(pubCtx, replicaBroadcastChannel, payload).Err(); err != nil {
		slog.WarnContext(ctx, "replica broadcast: failed to publish (best-effort)", "type", changeType, "keys", len(keys), "error", err)
		return
	}
	slog.InfoContext(ctx, "replica broadcast: published", "type", changeType, "keys", len(keys))
}
