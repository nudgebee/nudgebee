package events

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// playbookDB is an isolated schema with the columns and indexes the playbook statements use, on the disposable
// database REMEDIATION_RUN_TEST_DB_URL names (no migrations needed).
func playbookDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("REMEDIATION_RUN_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set REMEDIATION_RUN_TEST_DB_URL to a disposable PostgreSQL database")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := "playbook_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sqlx.Connect("postgres", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(); _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = admin.Close() })
	_, err = db.Exec(`CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, tenant uuid NOT NULL);
		CREATE TABLE events (id uuid PRIMARY KEY, cloud_account_id uuid NOT NULL, fingerprint text, aggregation_key text);
		CREATE TABLE event_log_analysis (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), event_id uuid NOT NULL, event_fingerprint text,
			analysis text, summary text, status text NOT NULL DEFAULT 'COMPLETED', status_reason text, cloud_account_id uuid,
			event_aggregation_key text, analysis_type varchar NOT NULL, recorded_at timestamp NOT NULL DEFAULT now(), updated_at timestamp DEFAULT now());
		CREATE INDEX idx_event_log_analysis_playbook_fold_queue ON event_log_analysis (cloud_account_id,
			(CASE WHEN analysis_type = 'playbook_fold' THEN (analysis::jsonb) ->> 'key' END),
			(CASE WHEN analysis_type = 'playbook_fold' THEN (analysis::jsonb) ->> 'state' END)) WHERE analysis_type = 'playbook_fold';
		CREATE INDEX idx_event_log_analysis_playbook_fold_source ON event_log_analysis
			((CASE WHEN analysis_type = 'playbook_fold' THEN (analysis::jsonb) ->> 'source_id' END)) WHERE analysis_type = 'playbook_fold';
		CREATE TABLE llm_knowledgebases (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), tenant_id uuid NOT NULL, account_id uuid NOT NULL,
			name varchar(255) NOT NULL, description text, data text NOT NULL, data_format varchar(50) NOT NULL, data_filename varchar(255) NOT NULL,
			status varchar(50) NOT NULL DEFAULT 'active', kb_type varchar(50) NOT NULL DEFAULT 'manual', enabled boolean NOT NULL DEFAULT true,
			visibility varchar(32) NOT NULL DEFAULT 'account', updated_at timestamp NOT NULL DEFAULT now(),
			CONSTRAINT kb_type_check CHECK (kb_type IN ('manual', 'integration', 'alert_playbook')),
			CONSTRAINT kb_name_account_unique UNIQUE (account_id, name))`)
	require.NoError(t, err)
	return db
}

func playbookFixture(t *testing.T, db *sqlx.DB) (account string, newEvent func() string) {
	t.Helper()
	account = uuid.NewString()
	_, err := db.Exec(`INSERT INTO cloud_accounts VALUES ($1, $2)`, account, uuid.NewString())
	require.NoError(t, err)
	return account, func() string {
		ev := uuid.NewString()
		_, err := db.Exec(`INSERT INTO events VALUES ($1, $2, 'fp-1', 'DatasourceError')`, ev, account)
		require.NoError(t, err)
		// a row of another analysis type whose analysis is plain text: no playbook statement may cast it
		_, err = db.Exec(`INSERT INTO event_log_analysis (event_id, analysis, cloud_account_id, analysis_type, status)
			VALUES ($1, '## Summary: not json', $2, 'investigation', 'IN_PROGRESS')`, ev, account)
		require.NoError(t, err)
		return ev
	}
}

func TestPlaybookFoldQueue(t *testing.T) {
	db := playbookDB(t)
	ctx := context.Background()
	account, newEvent := playbookFixture(t, db)
	ref := PlaybookKeyRef{AccountId: account, Key: PlaybookKey(" DatasourceError ")}
	assert.Equal(t, "datasourceerror", ref.Key)

	ev := newEvent()
	queued, err := EnqueuePlaybookFold(ctx, db, account, ev, PlaybookFold{Source: FoldSourceRun, SourceId: "msg-1", Key: ref.Key, Workload: "ns/a", Arm: "inject"})
	require.NoError(t, err)
	assert.True(t, queued)
	queued, err = EnqueuePlaybookFold(ctx, db, account, ev, PlaybookFold{Source: FoldSourceRun, SourceId: "msg-1", Key: ref.Key})
	require.NoError(t, err)
	assert.False(t, queued, "one fold per source")

	// fold rows are never IN_PROGRESS or FAILED, whatever their state
	var inProgress int
	require.NoError(t, db.Get(&inProgress, `SELECT count(*) FROM event_log_analysis WHERE analysis_type = 'playbook_fold' AND status <> 'COMPLETED'`))
	assert.Zero(t, inProgress)

	keys, err := DuePlaybookKeys(ctx, db, 10)
	require.NoError(t, err)
	require.Equal(t, []PlaybookKeyRef{ref}, keys)

	folds, token, err := ClaimPlaybookFolds(ctx, db, ref, 5)
	require.NoError(t, err)
	require.Len(t, folds, 1)
	assert.Equal(t, ev, folds[0].EventId)
	assert.Equal(t, "ns/a", folds[0].Workload)
	again, _, err := ClaimPlaybookFolds(ctx, db, ref, 5)
	require.NoError(t, err)
	assert.Empty(t, again, "a claimed row is not taken again before its lease ends")

	held, err := FinishPlaybookFold(ctx, db, folds[0].Id, "someone-else", map[string]any{"state": FoldDone}, nil)
	require.NoError(t, err)
	assert.False(t, held, "only the holder of the claim can end it")

	// a failed source can be queued again
	summary := `{"version":1}`
	held, err = FinishPlaybookFold(ctx, db, folds[0].Id, token, map[string]any{"state": FoldFailed, "reason": "model error"}, &summary)
	require.NoError(t, err)
	assert.True(t, held)
	queued, err = EnqueuePlaybookFold(ctx, db, account, ev, PlaybookFold{Source: FoldSourceRun, SourceId: "msg-1", Key: ref.Key})
	require.NoError(t, err)
	assert.True(t, queued)

	// a worker that died: its claim is taken over after the lease
	folds, token, err = ClaimPlaybookFolds(ctx, db, ref, 5)
	require.NoError(t, err)
	require.Len(t, folds, 1)
	_, err = db.Exec(`UPDATE event_log_analysis SET analysis = ((analysis::jsonb) || jsonb_build_object('claimed_at', now() - interval '1 hour'))::text
		WHERE id = $1`, folds[0].Id)
	require.NoError(t, err)
	taken, token2, err := ClaimPlaybookFolds(ctx, db, ref, 5)
	require.NoError(t, err)
	require.Len(t, taken, 1)
	held, err = FinishPlaybookFold(ctx, db, folds[0].Id, token, map[string]any{"state": FoldDone}, nil)
	require.NoError(t, err)
	assert.False(t, held, "the old holder lost the row")
	held, err = FinishPlaybookFold(ctx, db, folds[0].Id, token2, map[string]any{"state": FoldDone, "counted": []string{"f1:confirm"}}, nil)
	require.NoError(t, err)
	assert.True(t, held)

	counted, err := CountedForEvents(ctx, db, ref, []string{ev})
	require.NoError(t, err)
	assert.True(t, counted[ev]["f1:confirm"])

	// release with a retry wait: not due until the wait ends
	ev2 := newEvent()
	_, err = EnqueuePlaybookFold(ctx, db, account, ev2, PlaybookFold{Source: FoldSourceChat, SourceId: "msg-2", Key: ref.Key})
	require.NoError(t, err)
	folds, token, err = ClaimPlaybookFolds(ctx, db, ref, 5)
	require.NoError(t, err)
	require.Len(t, folds, 1)
	require.NoError(t, ReleasePlaybookFolds(ctx, db, []string{folds[0].Id}, token, map[string]any{"attempts": 1, "next_attempt_at": time.Now().Add(time.Hour).UTC()}))
	keys, err = DuePlaybookKeys(ctx, db, 10)
	require.NoError(t, err)
	assert.Empty(t, keys)
}

func TestPlaybookFoldBacklogAndStale(t *testing.T) {
	db := playbookDB(t)
	ctx := context.Background()
	account, newEvent := playbookFixture(t, db)
	key := "datasourceerror"
	ev := newEvent()
	for i := 0; i < FoldMaxQueuedPerKey; i++ {
		_, err := EnqueuePlaybookFold(ctx, db, account, ev, PlaybookFold{Source: FoldSourceRun, SourceId: uuid.NewString(), Key: key})
		require.NoError(t, err)
	}
	queued, err := EnqueuePlaybookFold(ctx, db, account, ev, PlaybookFold{Source: FoldSourceRun, SourceId: "over", Key: key})
	require.NoError(t, err)
	assert.False(t, queued)
	var state string
	require.NoError(t, db.Get(&state, `SELECT (analysis::jsonb) ->> 'reason' FROM event_log_analysis WHERE analysis_type = 'playbook_fold' AND (analysis::jsonb) ->> 'source_id' = 'over'`))
	assert.Equal(t, "backlog", state)

	_, err = db.Exec(`UPDATE event_log_analysis SET recorded_at = now() - interval '2 days' WHERE analysis_type = 'playbook_fold'`)
	require.NoError(t, err)
	n, err := SkipStalePlaybookFolds(ctx, db)
	require.NoError(t, err)
	assert.EqualValues(t, FoldMaxQueuedPerKey, n)
}

// Several workers enqueue the same source at once: one row.
func TestPlaybookFoldEnqueueIsAtomic(t *testing.T) {
	db := playbookDB(t)
	ctx := context.Background()
	account, newEvent := playbookFixture(t, db)
	ev := newEvent()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = EnqueuePlaybookFold(ctx, db, account, ev, PlaybookFold{Source: FoldSourceRun, SourceId: "same", Key: "k"})
		}()
	}
	wg.Wait()
	var n int
	require.NoError(t, db.Get(&n, `SELECT count(*) FROM event_log_analysis WHERE analysis_type = 'playbook_fold'`))
	assert.Equal(t, 1, n)
}

func TestPlaybookDocWrite(t *testing.T) {
	db := playbookDB(t)
	ctx := context.Background()
	account, _ := playbookFixture(t, db)
	key := "datasourceerror"

	doc, err := GetPlaybookDoc(ctx, db, account, key)
	require.NoError(t, err)
	assert.Nil(t, doc)

	v1, _ := json.Marshal(map[string]any{"version": 1, "key": key})
	ok, err := WritePlaybookDoc(ctx, db, account, key, 0, v1)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = WritePlaybookDoc(ctx, db, account, key, 0, v1)
	require.NoError(t, err)
	assert.False(t, ok, "a second first write loses")

	v2, _ := json.Marshal(map[string]any{"version": 2, "key": key})
	ok, err = WritePlaybookDoc(ctx, db, account, key, 5, v2)
	require.NoError(t, err)
	assert.False(t, ok, "a writer holding an old version loses")
	ok, err = WritePlaybookDoc(ctx, db, account, key, 1, v2)
	require.NoError(t, err)
	assert.True(t, ok)

	doc, err = GetPlaybookDoc(ctx, db, account, key)
	require.NoError(t, err)
	require.NotNil(t, doc)
	assert.Equal(t, 2, doc.Version)

	var kbType, name string
	var enabled bool
	require.NoError(t, db.QueryRow(`SELECT kb_type, name, enabled FROM llm_knowledgebases`).Scan(&kbType, &name, &enabled))
	assert.Equal(t, KBTypeAlertPlaybook, kbType)
	assert.Equal(t, "_alert_playbook/datasourceerror", name)
	assert.False(t, enabled)

	long := strings.Repeat("k", 400)
	assert.LessOrEqual(t, len(PlaybookName(long)), 255)
	assert.NotEqual(t, PlaybookName(long), PlaybookName(long+"x"))
}

func TestPlaybookNameNeverSplitsACharacter(t *testing.T) {
	key := strings.Repeat("a", 199) + "é" + strings.Repeat("b", 50)
	name := PlaybookName(key)
	assert.True(t, utf8.ValidString(name))
	assert.LessOrEqual(t, len(name), 255)
	assert.NotEqual(t, name, PlaybookName(key+"c"))
}
