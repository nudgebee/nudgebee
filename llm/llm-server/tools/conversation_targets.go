package tools

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"nudgebee/llm/common"
	"nudgebee/llm/config"

	"github.com/google/uuid"
	lru "github.com/hashicorp/golang-lru/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Kinds of target a conversation can use (llm_conversation_targets.kind).
const (
	ConversationTargetAccount     = "account"
	ConversationTargetIntegration = "integration"
)

// How a target was reached (llm_conversation_targets.via).
const (
	ConversationTargetViaConversation = "conversation"
	ConversationTargetViaTool         = "tool"
	ConversationTargetViaWorkspace    = "workspace"
	// ConversationTargetViaSelected is a target the user picked when starting
	// the conversation. Using it later changes the row to the way it was used.
	ConversationTargetViaSelected = "selected"
)

// recordedConversationTargets remembers rows already written, so repeated
// calls to the same target cost no query.
var recordedConversationTargets, _ = lru.New[string, struct{}](16384)

// RecordConversationTarget records that a conversation used an account or an
// integration, whether the call then succeeded or not. Who may read a
// conversation is decided from these rows, so callers must not hand a result
// back when it returns an error. Ids that are not uuids are nothing a query
// could record and return nil.
func RecordConversationTarget(conversationID, kind, targetID, via string) error {
	if uuid.Validate(conversationID) != nil || uuid.Validate(targetID) != nil {
		return nil
	}
	key := conversationID + "|" + kind + "|" + targetID
	if recordedConversationTargets.Contains(key) {
		return nil
	}
	if err := insertConversationTarget(conversationID, kind, targetID, via); err != nil {
		slog.Error("conversation targets: unable to record target", "error", err,
			"conversation_id", conversationID, "kind", kind, "target_id", targetID, "via", via)
		countConversationTargetFailure(via)
		return err
	}
	// A selected row must still be changed by its first use, so it isn't remembered.
	if via != ConversationTargetViaSelected {
		recordedConversationTargets.Add(key, struct{}{})
	}
	return nil
}

// insertConversationTarget is replaced in tests, which have no database.
var insertConversationTarget = func(conversationID, kind, targetID, via string) error {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return fmt.Errorf("conversation targets: %w", err)
	}
	_, err = dbms.Db.Exec(`INSERT INTO llm_conversation_targets (conversation_id, kind, target_id, via)
		VALUES ($1::uuid, $2, $3::uuid, $4)
		ON CONFLICT (conversation_id, kind, target_id) DO UPDATE SET via = EXCLUDED.via, first_used_at = now()
		WHERE llm_conversation_targets.via = 'selected' AND EXCLUDED.via <> 'selected'`, conversationID, kind, targetID, via)
	return err
}

var (
	conversationTargetFailuresOnce sync.Once
	conversationTargetFailures     metric.Int64Counter
)

func countConversationTargetFailure(via string) {
	conversationTargetFailuresOnce.Do(func() {
		var err error
		conversationTargetFailures, err = otel.Meter(config.SERVICE_NAME).Int64Counter(
			"nb_llm_conversation_target_record_failures_total",
			metric.WithDescription("Targets a conversation used that could not be recorded, by how they were reached"),
		)
		if err != nil {
			slog.Error("conversation targets: failed to create failure counter", "error", err)
		}
	})
	if conversationTargetFailures == nil {
		return
	}
	conversationTargetFailures.Add(context.Background(), 1, metric.WithAttributes(attribute.String("via", via)))
}
