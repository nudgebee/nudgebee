package triage

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	tsTenant  = "1b0c6f0e-0000-4000-8000-000000000001"
	tsAccount = "1b0c6f0e-0000-4000-8000-0000000000a1"
	tsOther   = "1b0c6f0e-0000-4000-8000-0000000000a2"
	tsUser    = "1b0c6f0e-0000-4000-8000-0000000000d1"
)

func tsContext(t *testing.T) *security.RequestContext {
	t.Helper()
	raw, err := common.MarshalJson(map[string]any{"TenantId": tsTenant, "UserId": tsUser, "AccountIds": []string{tsAccount}, "Roles": []string{"tenant_admin"}})
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, common.UnmarshalJson(raw, &sc))
	return security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
}

// The server refuses what the UI hides: a change needing confirmation, and a revert of
// something not applied.
func TestTuningSuggestionGuards(t *testing.T) {
	rc := tsContext(t)
	_, err := ApplyTuningSuggestion(rc, &TuningSuggestion{ID: "s", Status: TuningStatusSuggested, RequiresConfirm: true}, false, false)
	assert.ErrorIs(t, err, ErrConfirmRequired)
	_, err = ApplyTuningSuggestion(rc, &TuningSuggestion{ID: "s", Status: TuningStatusSuggested}, false, true)
	assert.ErrorIs(t, err, ErrSuggestionState)
}

// Against Postgres: a suggestion is stored once and an applied one is never rewritten;
// two applies at once run the mechanism once. Named _DB for the real-Postgres CI job.
func TestTuningSuggestion_DB(t *testing.T) {
	db := muteTestDB(t)
	up, err := filepath.Glob("../../migrations/migrations/app/*_alert_tuning_suggestions.up.sql")
	require.NoError(t, err)
	require.Len(t, up, 1)
	sql, err := os.ReadFile(up[0])
	require.NoError(t, err)
	_, err = db.Exec(strings.ReplaceAll(string(sql), "public.", "")) // this suite runs in its own schema
	require.NoError(t, err)
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) { return &database.DatabaseManager{Db: db}, nil })
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })
	ctx := context.Background()

	t.Run("stored once; applied rows keep what was applied", func(t *testing.T) {
		s := &TuningSuggestion{TenantID: tsTenant, AccountID: tsAccount, Origin: OriginFPFeedback, OriginRef: "ev-1",
			Kind: TuningKindMute, Target: "CPUHigh", Title: "Mute", Proposal: json.RawMessage(`{"duration_hours":168}`)}
		first, err := upsertTuningSuggestion(ctx, db, s)
		require.NoError(t, err)
		s.Proposal = json.RawMessage(`{"duration_hours":24}`)
		second, err := upsertTuningSuggestion(ctx, db, s)
		require.NoError(t, err)
		assert.Equal(t, first.ID, second.ID)
		assert.JSONEq(t, `{"duration_hours":24}`, string(second.Proposal))
		_, err = db.Exec(`UPDATE alert_tuning_suggestions SET status = 'applied' WHERE id = $1`, first.ID)
		require.NoError(t, err)
		s.Proposal = json.RawMessage(`{"duration_hours":0}`)
		third, err := upsertTuningSuggestion(ctx, db, s)
		require.NoError(t, err)
		assert.JSONEq(t, `{"duration_hours":24}`, string(third.Proposal))
	})

	// The claim decides who runs, so test it from fixed row states rather than a goroutine
	// race (a fast-failing first run would release the claim before the second arrives).
	t.Run("a held claim refuses a second run; a stale one is retried only by the same operation", func(t *testing.T) {
		s, err := upsertTuningSuggestion(ctx, db, &TuningSuggestion{TenantID: tsTenant, AccountID: tsAccount, Origin: OriginFPFeedback,
			OriginRef: "ev-2", Kind: TuningKindMute, Target: "x", Title: "Mute x", Proposal: json.RawMessage(`{"event_id":"missing"}`)})
		require.NoError(t, err)
		set := func(status, age string) {
			_, err := db.Exec(`UPDATE alert_tuning_suggestions SET status = $2, updated_at = NOW() - $3::interval WHERE id = $1`, s.ID, status, age)
			require.NoError(t, err)
		}
		run := func(revert bool) error {
			s.Status = TuningStatusSuggested
			if revert {
				s.Status = TuningStatusApplied
			}
			_, err := ApplyTuningSuggestion(tsContext(t), s, false, revert)
			return err
		}

		set(TuningStatusApplying, "0s") // a double click: the first apply still holds the row
		assert.ErrorIs(t, run(false), ErrSuggestionState)
		set(TuningStatusApplying, "1h") // a crashed apply is never picked up by a revert
		assert.ErrorIs(t, run(true), ErrSuggestionState)
		set(TuningStatusReverting, "1h") // nor a crashed revert by an apply
		assert.ErrorIs(t, run(false), ErrSuggestionState)
		set(TuningStatusApplying, "1h") // but a crashed apply is retried as an apply
		err = run(false)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrSuggestionState, "claim taken; the mechanism ran and failed on the missing event")
	})
}
