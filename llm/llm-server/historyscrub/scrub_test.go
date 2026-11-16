package historyscrub

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
)

// Fixture values are made up; they only have to match the tool-output rules.
const (
	envSecret       = "DB_PASSWORD=s3cr3tValue9"
	envSecretMasked = "DB_PASSWORD=[REDACTED:secret-assignment]"
)

// fakeStore keeps tables in memory, ordered by id like the real keyset query.
type fakeStore struct {
	tables   map[string][]row
	types    map[string]map[string]string
	progress map[string]fakeProgress
	// writeBetween changes a row's value after it is read, as the app would.
	writeBetween map[string]string
}

type fakeProgress struct {
	last  string
	done  bool
	stats Stats
}

func newFakeStore() *fakeStore {
	return &fakeStore{tables: map[string][]row{}, types: map[string]map[string]string{}, progress: map[string]fakeProgress{}}
}

func (f *fakeStore) Columns(_ context.Context, table string, want []string) (map[string]string, error) {
	out := map[string]string{}
	for _, c := range want {
		if t, ok := f.types[table][c]; ok {
			out[c] = t
		}
	}
	return out, nil
}

func (f *fakeStore) Progress(_ context.Context, name string) (string, bool, Stats, error) {
	p := f.progress[name]
	return p.last, p.done, p.stats, nil
}

func (f *fakeStore) SaveProgress(_ context.Context, name, lastID string, done bool, stats Stats) error {
	p := f.progress[name]
	if lastID > p.last {
		p.last = lastID
	}
	p.done = p.done || done
	p.stats = stats
	f.progress[name] = p
	return nil
}

func (f *fakeStore) Batch(_ context.Context, t target, columns []string, after string, limit int, _ int64) ([]row, error) {
	rows := f.tables[t.table]
	sort.Slice(rows, func(i, j int) bool { return rows[i].id < rows[j].id })
	var out []row
	for _, r := range rows {
		if r.id > after && len(out) < limit {
			out = append(out, row{id: r.id, scope: r.scope, status: r.status, stale: r.stale, kind: r.kind, values: copyValues(r.values)})
		}
	}
	return out, nil
}

func (f *fakeStore) Update(_ context.Context, t target, id string, changes []change, _ map[string]string) (bool, error) {
	for i, r := range f.tables[t.table] {
		if r.id != id {
			continue
		}
		if v, ok := f.writeBetween[id]; ok {
			r.values["response"] = v
		}
		for _, c := range changes {
			if r.values[c.column] != c.old {
				return false, nil
			}
		}
		for _, c := range changes {
			r.values[c.column] = c.new
		}
		f.tables[t.table][i] = r
		return true, nil
	}
	return false, nil
}

func copyValues(v map[string]string) map[string]string {
	out := make(map[string]string, len(v))
	for k, s := range v {
		out[k] = s
	}
	return out
}

func toolCallsStore(rows ...row) *fakeStore {
	f := newFakeStore()
	f.types["llm_conversation_tool_calls"] = map[string]string{"response": "text", "parameters": "text", "metadata": "jsonb", "updated_at": "timestamp without time zone"}
	f.tables["llm_conversation_tool_calls"] = rows
	return f
}

// runAll runs one tick with no deadline. The fake holds only the tables a test
// sets up, so the others are absent and the tick reports unfinished.
func runAll(t *testing.T, st store, mode string) {
	t.Helper()
	_, err := runTick(context.Background(), st, mode, 0)
	require.NoError(t, err)
}

func TestApplyMasksStoredToolOutputAndRecordsCounts(t *testing.T) {
	st := toolCallsStore(
		row{id: "00000000-0000-0000-0000-000000000001", scope: "acct-1", status: "success", values: map[string]string{
			"response": "env:\n" + envSecret + "\nPATH=/bin", "parameters": `{"command":"kubectl exec p -- env"}`}},
		row{id: "00000000-0000-0000-0000-000000000002", scope: "acct-1", status: "success", values: map[string]string{
			"response": "pod/web Running", "parameters": `{"command":"kubectl get pods"}`}},
	)
	runAll(t, st, ModeApply)

	assert.Equal(t, "env:\n"+envSecretMasked+"\nPATH=/bin", st.tables["llm_conversation_tool_calls"][0].values["response"])
	assert.Equal(t, "pod/web Running", st.tables["llm_conversation_tool_calls"][1].values["response"])
	p := st.progress[runName(ModeApply, "llm_conversation_tool_calls")]
	assert.True(t, p.done)
	assert.Equal(t, int64(2), p.stats.RowsRead)
	assert.Equal(t, int64(1), p.stats.RowsChanged)
	assert.Equal(t, map[string]int64{"secret-assignment": 1}, p.stats.ByRule)
	assert.Equal(t, map[string]int64{"acct-1": 1}, p.stats.ByScope)
	assert.NotContains(t, p.stats.Note+strings.Join(mapKeys(p.stats.ByColumn), ","), "s3cr3t", "stats never hold a value")
}

func TestDryRunCountsButWritesNothing(t *testing.T) {
	st := toolCallsStore(row{id: "00000000-0000-0000-0000-000000000001", scope: "acct-1", status: "success",
		values: map[string]string{"response": envSecret}})
	runAll(t, st, ModeDryRun)

	assert.Equal(t, envSecret, st.tables["llm_conversation_tool_calls"][0].values["response"])
	assert.Equal(t, int64(1), st.progress[runName(ModeDryRun, "llm_conversation_tool_calls")].stats.RowsChanged)
	assert.False(t, st.progress[runName(ModeApply, "llm_conversation_tool_calls")].done, "a dry run never marks the real pass done")
}

func TestSecondRunChangesNothing(t *testing.T) {
	st := toolCallsStore(row{id: "00000000-0000-0000-0000-000000000001", status: "success",
		values: map[string]string{"response": envSecret}})
	runAll(t, st, ModeApply)
	st.progress = map[string]fakeProgress{} // as if the progress rows were lost
	runAll(t, st, ModeApply)
	assert.Equal(t, int64(0), st.progress[runName(ModeApply, "llm_conversation_tool_calls")].stats.RowsChanged)
}

func TestSecretReadOutputIsReplacedWhole(t *testing.T) {
	for _, cmd := range []string{
		`kubectl get secret db-creds -n prod -o yaml`,
		`kubectl get -n prod secrets -ojson | jq '.items[].data'`,
		`kubectl get secret x -o json | jq '.data | map_values(@base64d)'`,
		`echo c2VjcmV0 | base64 -d`,
		`helm get values my-release -n prod`,
		`kubectl get -o yaml secret db-creds`,
	} {
		st := toolCallsStore(row{id: "00000000-0000-0000-0000-000000000001", status: "success",
			values: map[string]string{"response": "data:\n  config.json: eyJhdXRocyI6e319", "parameters": cmd}})
		runAll(t, st, ModeApply)
		assert.Equal(t, secretReadReplacement, st.tables["llm_conversation_tool_calls"][0].values["response"], cmd)
	}
	for _, cmd := range []string{`kubectl get secrets -n prod`, `kubectl describe secret x`, `kubectl get pods -o yaml`} {
		assert.False(t, secretReadCommand.MatchString(cmd), cmd)
	}
}

func TestParametersOfUnfinishedCallsAreLeftAlone(t *testing.T) {
	cmd := `{"command":"psql postgres://app:s3cr3tValue9@db:5432/app"}`
	st := toolCallsStore(
		row{id: "00000000-0000-0000-0000-000000000001", status: "in_progress", values: map[string]string{"parameters": cmd}},
		row{id: "00000000-0000-0000-0000-000000000002", status: "fail", values: map[string]string{"parameters": cmd}},
		row{id: "00000000-0000-0000-0000-000000000003", status: "in_progress", stale: true, values: map[string]string{"parameters": cmd}},
	)
	runAll(t, st, ModeApply)
	assert.Equal(t, cmd, st.tables["llm_conversation_tool_calls"][0].values["parameters"])
	assert.NotContains(t, st.tables["llm_conversation_tool_calls"][1].values["parameters"], "s3cr3tValue9", "a failed call is finished")
	assert.NotContains(t, st.tables["llm_conversation_tool_calls"][2].values["parameters"], "s3cr3tValue9", "an abandoned call never finishes")
	stats := st.progress[runName(ModeApply, "llm_conversation_tool_calls")].stats
	assert.Equal(t, int64(1), stats.RowsHeld)
	assert.Equal(t, int64(1), stats.RowsStale)
}

func TestRowWrittenBetweenReadAndUpdateIsNotOverwritten(t *testing.T) {
	id := "00000000-0000-0000-0000-000000000001"
	st := toolCallsStore(row{id: id, status: "success", values: map[string]string{"response": envSecret}})
	st.writeBetween = map[string]string{id: "rewritten by the app"}
	runAll(t, st, ModeApply)
	assert.Equal(t, "rewritten by the app", st.tables["llm_conversation_tool_calls"][0].values["response"])
	assert.Equal(t, int64(1), st.progress[runName(ModeApply, "llm_conversation_tool_calls")].stats.RowsSkippedConcurrent)
}

func TestRefusedUpdateDoesNotStallThePass(t *testing.T) {
	st := toolCallsStore(
		row{id: "00000000-0000-0000-0000-000000000001", status: "success", values: map[string]string{"response": envSecret}},
		row{id: "00000000-0000-0000-0000-000000000002", status: "success", values: map[string]string{"response": envSecret}},
	)
	refusing := &refusingStore{fakeStore: st, refuse: "00000000-0000-0000-0000-000000000001"}
	runAll(t, refusing, ModeApply)
	assert.Equal(t, envSecretMasked, st.tables["llm_conversation_tool_calls"][1].values["response"])
	p := st.progress[runName(ModeApply, "llm_conversation_tool_calls")]
	assert.True(t, p.done)
	assert.Equal(t, int64(1), p.stats.RowsFailed)
}

type refusingStore struct {
	*fakeStore
	refuse string
}

func (r *refusingStore) Update(ctx context.Context, t target, id string, changes []change, types map[string]string) (bool, error) {
	if id == r.refuse {
		return false, errors.New("value too long for type character varying(255)")
	}
	return r.fakeStore.Update(ctx, t, id, changes, types)
}

func TestSecretReadReplacementStaysValidJSON(t *testing.T) {
	r := row{id: "1", status: "success", values: map[string]string{"response": `{"data":{"k":"djE="}}`, "parameters": "kubectl get secret x -o json"}}
	changes, _ := rewriteRow(targets[0], r, map[string]string{"response": "jsonb", "parameters": "text"})
	require.Len(t, changes, 1)
	assert.True(t, json.Valid([]byte(changes[0].new)))
}

// A table its migration has not created yet is checked again later, not
// marked done, and does not hold up the tables after it.
func TestMissingTableIsRetriedLater(t *testing.T) {
	st := newFakeStore()
	state, err := runTick(context.Background(), st, ModeApply, 0)
	require.NoError(t, err)
	assert.Equal(t, passAbsent, state)
	assert.False(t, st.progress[runName(ModeApply, "llm_conversation_tool_calls")].done)
	assert.False(t, st.progress[runName(ModeApply, "llm_memory_patterns")].done)

	st.types["llm_memory_patterns"] = map[string]string{"description": "text"}
	st.tables["llm_memory_patterns"] = []row{{id: "00000000-0000-0000-0000-000000000001", values: map[string]string{"description": envSecret}}}
	runAll(t, st, ModeApply)
	assert.Equal(t, envSecretMasked, st.tables["llm_memory_patterns"][0].values["description"])
	assert.True(t, st.progress[runName(ModeApply, "llm_memory_patterns")].done)
}

// A resumable agent keeps its saved state and task until it finishes.
func TestUnfinishedAgentRowIsHeld(t *testing.T) {
	st := newFakeStore()
	st.types["llm_conversation_agent"] = map[string]string{"state": "text", "response": "text"}
	st.tables["llm_conversation_agent"] = []row{
		{id: "00000000-0000-0000-0000-000000000001", status: "waiting", values: map[string]string{"state": envSecret, "response": envSecret}},
		{id: "00000000-0000-0000-0000-000000000002", status: "success", values: map[string]string{"state": envSecret}},
	}
	runAll(t, st, ModeApply)
	assert.Equal(t, envSecret, st.tables["llm_conversation_agent"][0].values["state"])
	assert.Equal(t, envSecret, st.tables["llm_conversation_agent"][0].values["response"])
	assert.Equal(t, envSecretMasked, st.tables["llm_conversation_agent"][1].values["state"])
	assert.Equal(t, int64(1), st.progress[runName(ModeApply, "llm_conversation_agent")].stats.RowsHeld)
}

// A playbook_fold row keeps a queued playbook update's state as JSON in
// analysis; the queue reads it back, so the scrub leaves it alone. The row's
// summary and every other row's analysis are masked as usual.
func TestPlaybookFoldStateIsNotRewritten(t *testing.T) {
	state := `{"state":"done","key":"podcrashlooping","note":"` + envSecret + `"}`
	st := newFakeStore()
	st.types["event_log_analysis"] = map[string]string{"analysis": "text", "summary": "text"}
	st.tables["event_log_analysis"] = []row{
		{id: "00000000-0000-0000-0000-000000000001", kind: "playbook_fold", values: map[string]string{"analysis": state, "summary": envSecret}},
		{id: "00000000-0000-0000-0000-000000000002", kind: "investigation", values: map[string]string{"analysis": envSecret}},
	}
	runAll(t, st, ModeApply)
	rows := st.tables["event_log_analysis"]
	assert.Equal(t, state, rows[0].values["analysis"])
	assert.Equal(t, envSecretMasked, rows[0].values["summary"])
	assert.Equal(t, envSecretMasked, rows[1].values["analysis"])
}

// The real store reads each row's analysis_type, which is what marks a
// playbook_fold row.
func TestStoreReadsTheAnalysisTypeOfEventAnalysisRows(t *testing.T) {
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	st := &sqlStore{dbms: &common.DatabaseManager{Db: sqlx.NewDb(raw, "postgres")}}
	var elaTarget target
	for _, tg := range targets {
		if tg.table == "event_log_analysis" {
			elaTarget = tg
		}
	}
	require.Equal(t, "event_log_analysis", elaTarget.table)

	mock.ExpectQuery(`SELECT id::text AS row_id, \(COALESCE`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "size"}).AddRow("00000000-0000-0000-0000-000000000001", 10))
	mock.ExpectQuery(`SELECT id::text AS row_id, '', '', false, COALESCE\("analysis_type"::text, ''\), "analysis"::text FROM public."event_log_analysis"`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "scope", "status", "stale", "kind", "analysis"}).
			AddRow("00000000-0000-0000-0000-000000000001", "", "", false, "playbook_fold", `{"state":"queued"}`))

	rows, err := st.Batch(context.Background(), elaTarget, []string{"analysis"}, startID, 10, 1<<20)

	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "playbook_fold", rows[0].kind)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A tick whose deadline passes mid-batch keeps the rows it finished: the
// cursor moves past them and their counts are saved.
func TestDeadlineMidBatchKeepsFinishedRows(t *testing.T) {
	st := toolCallsStore(
		row{id: "00000000-0000-0000-0000-000000000001", status: "success", values: map[string]string{"response": envSecret}},
		row{id: "00000000-0000-0000-0000-000000000002", status: "success", values: map[string]string{"response": envSecret}},
	)
	ctx, cancel := context.WithCancel(context.Background())
	cancelling := &cancelAfterUpdate{fakeStore: st, cancel: cancel}
	state, err := runTick(ctx, cancelling, ModeApply, 0)
	require.NoError(t, err)
	assert.Equal(t, passPending, state)
	p := st.progress[runName(ModeApply, "llm_conversation_tool_calls")]
	assert.Equal(t, "00000000-0000-0000-0000-000000000001", p.last)
	assert.Equal(t, int64(1), p.stats.RowsChanged)
	assert.Equal(t, envSecret, st.tables["llm_conversation_tool_calls"][1].values["response"], "the next tick does the rest")
}

// Apply records the dry run first, so the counts of what it changes exist on
// every install, including one that skipped the dry-run release.
func TestApplyRunsTheDryRunFirst(t *testing.T) {
	st := toolCallsStore(row{id: "00000000-0000-0000-0000-000000000001", status: "success", values: map[string]string{"response": envSecret}})
	_, err := tick(context.Background(), st, ModeApply, 0)
	require.NoError(t, err)
	assert.True(t, st.progress[runName(ModeDryRun, "llm_conversation_tool_calls")].done)
	assert.Equal(t, int64(1), st.progress[runName(ModeDryRun, "llm_conversation_tool_calls")].stats.RowsChanged)
	assert.Equal(t, envSecretMasked, st.tables["llm_conversation_tool_calls"][0].values["response"])
}

func TestPauseScalesWithTextRead(t *testing.T) {
	half := strings.Repeat("x", 1<<19)
	rows := []row{{values: map[string]string{"response": half}}, {values: map[string]string{"response": half, "thought": ""}}}
	assert.Equal(t, 200*time.Millisecond, pauseFor(rows, 200*time.Millisecond))
	assert.Equal(t, time.Duration(0), pauseFor(rows, 0))
	assert.Equal(t, minBatchPause, pauseFor(nil, 200*time.Millisecond), "tiny batches still wait")
	assert.Equal(t, minBatchPause, pauseFor([]row{{values: map[string]string{"parameters": "{}"}}}, 200*time.Millisecond))
}

// The batch queries must not select an output column named "id": ORDER BY id
// would then sort by its text and Postgres would scan and sort the rest of the
// table for every batch (seen on dev: parallel seq scan, 3.4 s per batch on
// llm_conversation_token_usage, instead of a 30 ms primary-key walk).
func TestBatchQueriesWalkThePrimaryKey(t *testing.T) {
	tc := targets[0]
	sizes := sizesSQL(tc, []string{"response", "metadata"})
	assert.Equal(t, `SELECT id::text AS row_id, (COALESCE(pg_column_size("response"), 0) + COALESCE(pg_column_size("metadata"), 0))::bigint FROM public."llm_conversation_tool_calls" WHERE id > $1::uuid AND ("response" IS NOT NULL OR "metadata" IS NOT NULL) ORDER BY id LIMIT $2`, sizes)
	rows := rowsSQL(tc, []string{"response"})
	assert.Equal(t, `SELECT id::text AS row_id, COALESCE("account_id"::text, ''), COALESCE(status::text, ''), COALESCE(COALESCE(updated_at, created_at) < now() - interval '168 hours', false), '', "response"::text FROM public."llm_conversation_tool_calls" WHERE id > $1::uuid AND id <= $2::uuid AND ("response" IS NOT NULL) ORDER BY id`, rows)
}

func TestAnyNotNull(t *testing.T) {
	assert.Equal(t, `("prompt_messages" IS NOT NULL OR "response_content" IS NOT NULL)`, anyNotNull([]string{"prompt_messages", "response_content"}))
}

func TestTakeWithinBytes(t *testing.T) {
	assert.Equal(t, 0, takeWithinBytes(nil, 10))
	assert.Equal(t, 1, takeWithinBytes([]int64{50, 1}, 10), "an oversized first row is still taken alone")
	assert.Equal(t, 2, takeWithinBytes([]int64{4, 6, 1}, 10))
	assert.Equal(t, 3, takeWithinBytes([]int64{1, 1, 1}, 10))
}

// cancelAfterUpdate ends the tick's context right after the first update, as
// a deadline passing mid-batch would.
type cancelAfterUpdate struct {
	*fakeStore
	cancel context.CancelFunc
}

func (c *cancelAfterUpdate) Update(ctx context.Context, t target, id string, changes []change, types map[string]string) (bool, error) {
	ok, err := c.fakeStore.Update(ctx, t, id, changes, types)
	c.cancel()
	return ok, err
}

func TestUpdateSQLGuardsEveryChangedColumn(t *testing.T) {
	query, args := updateSQL(targets[0], "id-1",
		[]change{{column: "response", old: "a", new: "b"}, {column: "metadata", old: "{}", new: `{"x":1}`}},
		map[string]string{"response": "text", "metadata": "jsonb", "updated_at": "timestamp"})
	assert.Equal(t, `UPDATE public."llm_conversation_tool_calls" SET "response" = $2::text, "metadata" = $4::jsonb, updated_at = now() WHERE id = $1::uuid AND "response"::text = $3 AND "metadata"::text = $5`, query)
	assert.Equal(t, []any{"id-1", "b", "a", `{"x":1}`, "{}"}, args)
}

func mapKeys(m map[string]int64) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A later pass over a table whose first pass is done reads only its own
// columns, and records progress under its own row.
func TestLaterPassScansOnlyItsColumns(t *testing.T) {
	st := newFakeStore()
	st.types["llm_conversation_agent"] = map[string]string{"state": "text", "query_context": "text", "updated_at": "timestamp without time zone"}
	st.tables["llm_conversation_agent"] = []row{
		{id: "00000000-0000-0000-0000-000000000001", status: "success", values: map[string]string{"state": envSecret, "query_context": envSecret}},
		{id: "00000000-0000-0000-0000-000000000002", status: "waiting", values: map[string]string{"query_context": envSecret}},
	}
	st.progress[runName(ModeApply, "llm_conversation_agent")] = fakeProgress{last: "ffffffff-ffff-ffff-ffff-ffffffffffff", done: true}

	runAll(t, st, ModeApply)
	rows := st.tables["llm_conversation_agent"]
	assert.Equal(t, envSecret, rows[0].values["state"], "the finished first pass is not run again")
	assert.Equal(t, envSecretMasked, rows[0].values["query_context"])
	assert.Equal(t, envSecretMasked, rows[1].values["query_context"], "nothing reads it back, so a running agent's is masked too")
	p := st.progress[runName(ModeApply, "llm_conversation_agent.query_context")]
	assert.True(t, p.done)
	assert.Equal(t, int64(2), p.stats.RowsChanged)
}

// The egressfilter audit in messages.metadata can hold raw matched values; the
// masked JSON still parses.
func TestMessageMetadataPassMasksAuditValues(t *testing.T) {
	token := "ghp_" + strings.Repeat("a1B2", 9)
	st := newFakeStore()
	st.types["llm_conversation_messages"] = map[string]string{"metadata": "jsonb", "updated_at": "timestamp without time zone"}
	st.tables["llm_conversation_messages"] = []row{
		{id: "00000000-0000-0000-0000-000000000001", scope: "acct-1", values: map[string]string{
			"metadata": `{"egressfilter":{"hits":[{"rule":"github-pat","value":"` + token + `"}]},"live_status":{}}`}},
	}
	runAll(t, st, ModeApply)
	got := st.tables["llm_conversation_messages"][0].values["metadata"]
	assert.NotContains(t, got, token)
	assert.Contains(t, got, "[REDACTED:")
	assert.True(t, json.Valid([]byte(got)))
	assert.True(t, st.progress[runName(ModeApply, "llm_conversation_messages.metadata")].done)
}
