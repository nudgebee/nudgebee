package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/events"
	"nudgebee/llm/security"
)

// playbookWorkerDB is an isolated schema with what the fold worker reads and writes, on the disposable database
// REMEDIATION_RUN_TEST_DB_URL names (no migrations needed).
func playbookWorkerDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("REMEDIATION_RUN_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set REMEDIATION_RUN_TEST_DB_URL to a disposable PostgreSQL database")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := "playbook_worker_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sqlx.Connect("postgres", u.String())
	require.NoError(t, err)
	db.SetMaxOpenConns(10)
	t.Cleanup(func() { _ = db.Close(); _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = admin.Close() })
	_, err = db.Exec(`CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, tenant uuid NOT NULL);
		CREATE TABLE events (id uuid PRIMARY KEY, cloud_account_id uuid NOT NULL, tenant uuid, fingerprint text, aggregation_key text,
			labels jsonb, created_at timestamp NOT NULL DEFAULT now(), finding_type text);
		CREATE TABLE event_log_analysis (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), event_id uuid NOT NULL, event_fingerprint text,
			analysis text, summary text, status text NOT NULL DEFAULT 'COMPLETED', status_reason text, cloud_account_id uuid,
			event_aggregation_key text, analysis_type varchar NOT NULL, recorded_at timestamp NOT NULL DEFAULT now(), updated_at timestamp DEFAULT now());
		CREATE TABLE llm_knowledgebases (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), tenant_id uuid NOT NULL, account_id uuid NOT NULL,
			name varchar(255) NOT NULL, description text, data text NOT NULL, data_format varchar(50) NOT NULL, data_filename varchar(255) NOT NULL,
			status varchar(50) NOT NULL DEFAULT 'active', kb_type varchar(50) NOT NULL DEFAULT 'manual', enabled boolean NOT NULL DEFAULT true,
			visibility varchar(32) NOT NULL DEFAULT 'account', updated_at timestamp NOT NULL DEFAULT now(),
			CONSTRAINT kb_name_account_unique UNIQUE (account_id, name));
		CREATE TABLE llm_conversation_messages (id uuid PRIMARY KEY, account_id uuid, message text, response text);
		CREATE TABLE llm_conversation_tool_calls (id uuid PRIMARY KEY, message_id uuid, account_id varchar, tool_name varchar, status text,
			parameters text, response text, created_at timestamp NOT NULL DEFAULT now())`)
	require.NoError(t, err)
	return db
}

type playbookWorld struct {
	t       *testing.T
	db      *sqlx.DB
	account string
	ref     events.PlaybookKeyRef
}

func newPlaybookWorld(t *testing.T) *playbookWorld {
	db := playbookWorkerDB(t)
	w := &playbookWorld{t: t, db: db, account: uuid.NewString()}
	w.ref = events.PlaybookKeyRef{AccountId: w.account, Key: "datasourceerror"}
	_, err := db.Exec(`INSERT INTO cloud_accounts VALUES ($1, $2)`, w.account, uuid.NewString())
	require.NoError(t, err)
	return w
}

// run adds an event whose investigation cites one successful kubectl call, and queues its fold. report may name
// the run so a fake writer can tell runs apart.
func (w *playbookWorld) run(report string) (eventID, callID string) {
	eventID, msgID, callID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err := w.db.Exec(`INSERT INTO events (id, cloud_account_id, tenant, fingerprint, aggregation_key, labels)
		SELECT $1, $2, ca.tenant, 'fp', 'DatasourceError', '{"alertname":"DatasourceError"}' FROM cloud_accounts ca WHERE ca.id = $2`, eventID, w.account)
	require.NoError(w.t, err)
	_, err = w.db.Exec(`INSERT INTO llm_conversation_messages VALUES ($1, $2, 'investigate', $3)`, msgID, w.account,
		report+" — vmsingle was OOMKilled [Kubectl - E1](#task-"+callID+")")
	require.NoError(w.t, err)
	_, err = w.db.Exec(`INSERT INTO llm_conversation_tool_calls (id, message_id, account_id, tool_name, status, parameters, response)
		VALUES ($1, $2, $3, 'kubectl_execute', 'success', '{"command":"kubectl get pod -n victoria"}', 'OOMKilled')`, callID, msgID, w.account)
	require.NoError(w.t, err)
	_, err = events.EnqueuePlaybookFold(context.Background(), w.db, w.account, eventID, events.PlaybookFold{
		Source: events.FoldSourceRun, SourceId: msgID, Key: w.ref.Key, Workload: "victoria/vmsingle", Arm: playbookArm(eventID)})
	require.NoError(w.t, err)
	return eventID, callID
}

func (w *playbookWorld) states() map[string]int {
	var rows []string
	require.NoError(w.t, w.db.Select(&rows, `SELECT (analysis::jsonb) ->> 'state' FROM event_log_analysis WHERE analysis_type = 'playbook_fold'`))
	out := map[string]int{}
	for _, s := range rows {
		out[s]++
	}
	return out
}

func (w *playbookWorld) doc() *playbookDoc {
	row, err := events.GetPlaybookDoc(context.Background(), w.db, w.account, w.ref.Key)
	require.NoError(w.t, err)
	require.NotNil(w.t, row)
	d, err := decodePlaybookDoc(row.Data)
	require.NoError(w.t, err)
	return d
}

func testWorkerContext() *security.RequestContext {
	return security.NewRequestContext(context.Background(), nil, slog.Default(), nil, nil)
}

// confirmEveryRun is a writer that confirms one cause per run with the run's own cited call.
func confirmEveryRun(input string) writerOutput {
	var in struct {
		Playbook struct {
			Findings []writerInputFinding `json:"findings"`
		} `json:"current_playbook"`
		Runs []writerInputRun `json:"runs"`
	}
	_ = json.Unmarshal([]byte(input), &in)
	id := "new-1"
	if len(in.Playbook.Findings) > 0 {
		id = in.Playbook.Findings[0].Id
	}
	out := writerOutput{}
	for _, r := range in.Runs {
		for _, c := range r.Calls {
			if c.Cited {
				out.Findings = append(out.Findings, writerFinding{Run: r.Run, Id: id, Scope: "workload", Kind: "standing",
					Cause: "vmsingle OOMKilled at its 10Gi limit", Status: "confirmed", CitedTaskIds: []string{c.Id}})
			}
		}
	}
	return out
}

func stubWriter(t *testing.T, fn func(input string) (writerOutput, error)) {
	prev, prevFlag := callPlaybookWriter, isAlertPlaybookEnabled
	callPlaybookWriter = func(_ *security.RequestContext, _, input string) (writerOutput, error) { return fn(input) }
	isAlertPlaybookEnabled = func(string) bool { return true }
	t.Cleanup(func() { callPlaybookWriter, isAlertPlaybookEnabled = prev, prevFlag })
}

// Ten runs of one alert, folded by two workers at once (a leader handover): every run is folded exactly once, the
// counter equals the number of events, and the playbook's history matches its version.
func TestPlaybookFoldsTwoWorkers(t *testing.T) {
	w := newPlaybookWorld(t)
	for i := 0; i < 10; i++ {
		w.run(fmt.Sprintf("run %d", i))
	}
	var calls atomic.Int32
	stubWriter(t, func(input string) (writerOutput, error) {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		return confirmEveryRun(input), nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; round < 10; round++ {
				foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, map[string]int{"done": 10}, w.states())
	doc := w.doc()
	require.Len(t, doc.Findings, 1)
	assert.Equal(t, 10, doc.Findings[0].confirmed(), "one confirmation per event, none lost or doubled")
	var snapshots int
	require.NoError(t, w.db.Get(&snapshots, `SELECT count(DISTINCT (analysis::jsonb) ->> 'doc_version_after') FROM event_log_analysis WHERE analysis_type = 'playbook_fold'`))
	assert.Equal(t, doc.Version, snapshots)
	assert.LessOrEqual(t, int(calls.Load()), 10)
}

// A worker whose claim is taken over while its writer call runs writes nothing; the run is folded once, by the
// worker that took it over.
func TestPlaybookFoldLostClaimWritesNothing(t *testing.T) {
	w := newPlaybookWorld(t)
	w.run("only run")
	release := make(chan struct{})
	var first atomic.Bool
	stubWriter(t, func(input string) (writerOutput, error) {
		if first.CompareAndSwap(false, true) {
			<-release // the slow first worker
		}
		return confirmEveryRun(input), nil
	})
	done := make(chan struct{})
	go func() { foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref); close(done) }()
	require.Eventually(t, func() bool { return w.states()["claimed"] == 1 }, 5*time.Second, 20*time.Millisecond)
	_, err := w.db.Exec(`UPDATE event_log_analysis SET analysis = ((analysis::jsonb) || jsonb_build_object('claimed_at', now() - interval '1 hour'))::text
		WHERE analysis_type = 'playbook_fold'`)
	require.NoError(t, err)
	foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref) // the second worker takes the row over and folds it
	close(release)
	<-done
	assert.Equal(t, map[string]int{"done": 1}, w.states())
	doc := w.doc()
	assert.Equal(t, 1, doc.Version)
	assert.Equal(t, 1, doc.Findings[0].confirmed())
}

// One run that breaks the writer does not fail the other four: they are folded one at a time, and the bad one waits
// for a retry.
func TestPlaybookFoldPoisonRunIsIsolated(t *testing.T) {
	w := newPlaybookWorld(t)
	for i := 0; i < 4; i++ {
		w.run(fmt.Sprintf("good run %d", i))
	}
	w.run("POISON run")
	stubWriter(t, func(input string) (writerOutput, error) {
		if strings.Contains(input, "POISON") {
			return writerOutput{}, errPlaybookWriterOutput
		}
		return confirmEveryRun(input), nil
	})
	foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref)
	assert.Equal(t, map[string]int{"done": 4, "queued": 1}, w.states())
	var attempts int
	require.NoError(t, w.db.Get(&attempts, `SELECT ((analysis::jsonb) ->> 'attempts')::int FROM event_log_analysis
		WHERE analysis_type = 'playbook_fold' AND (analysis::jsonb) ->> 'state' = 'queued'`))
	assert.Equal(t, 1, attempts)
	keys, err := events.DuePlaybookKeys(context.Background(), w.db, 10)
	require.NoError(t, err)
	assert.Empty(t, keys, "the bad run waits before its next attempt")
}

// A run whose report cites nothing it collected teaches nothing and is skipped.
func TestPlaybookFoldSkipsRunWithoutEvidence(t *testing.T) {
	w := newPlaybookWorld(t)
	eventID, msgID := uuid.NewString(), uuid.NewString()
	_, err := w.db.Exec(`INSERT INTO events (id, cloud_account_id, aggregation_key) VALUES ($1, $2, 'DatasourceError')`, eventID, w.account)
	require.NoError(t, err)
	_, err = w.db.Exec(`INSERT INTO llm_conversation_messages VALUES ($1, $2, 'investigate', 'Same as last time.')`, msgID, w.account)
	require.NoError(t, err)
	_, err = events.EnqueuePlaybookFold(context.Background(), w.db, w.account, eventID, events.PlaybookFold{Source: events.FoldSourceRun, SourceId: msgID, Key: w.ref.Key})
	require.NoError(t, err)
	stubWriter(t, func(string) (writerOutput, error) { t.Fatal("the writer must not run"); return writerOutput{}, nil })
	foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref)
	assert.Equal(t, map[string]int{"skipped": 1}, w.states())
}

// A writer call that outlives the key's time still counts as an attempt: the run is not put back as if untouched,
// so a run that is always too slow ends as failed instead of being retried forever.
func TestPlaybookFoldWriterTimeoutCountsAnAttempt(t *testing.T) {
	w := newPlaybookWorld(t)
	w.run("slow run")
	stubWriter(t, func(input string) (writerOutput, error) {
		time.Sleep(300 * time.Millisecond)
		return writerOutput{}, context.DeadlineExceeded
	})
	bg, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	prevMin := playbookRoundMinTime
	t.Cleanup(func() { playbookRoundMinTime = prevMin })
	playbookRoundMinTime = 0
	foldPlaybookKeyWith(security.NewRequestContext(bg, nil, slog.Default(), nil, nil), w.db, w.ref)
	assert.Equal(t, map[string]int{"queued": 1}, w.states())
	var attempts int
	require.NoError(t, w.db.Get(&attempts, `SELECT ((analysis::jsonb) ->> 'attempts')::int FROM event_log_analysis WHERE analysis_type = 'playbook_fold'`))
	assert.Equal(t, 1, attempts)
}

// An account that turned playbooks off after runs were queued: the queued runs end without a writer call.
func TestPlaybookFoldSkipsWhenTheFlagIsOff(t *testing.T) {
	w := newPlaybookWorld(t)
	w.run("run")
	stubWriter(t, func(string) (writerOutput, error) { t.Fatal("the writer must not run"); return writerOutput{}, nil })
	isAlertPlaybookEnabled = func(string) bool { return false }
	foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref)
	assert.Equal(t, map[string]int{"skipped": 1}, w.states())
}

// Only a call that read the environment confirms a cause: one that read a file in the workspace (here the alert's
// own evidence) does not, even when the report cites it.
func TestPlaybookFoldConfirmsOnlyWithLiveCalls(t *testing.T) {
	w := newPlaybookWorld(t)
	eventID, live := w.run("run")
	var msgID string
	require.NoError(t, w.db.Get(&msgID, `SELECT id::text FROM llm_conversation_messages LIMIT 1`))
	fileRead := uuid.NewString()
	_, err := w.db.Exec(`INSERT INTO llm_conversation_tool_calls (id, message_id, account_id, tool_name, status, parameters, response)
		VALUES ($1, $2, $3, 'shell_execute', 'success', '{"command":"jq .pod_data event_evidence.json"}', 'OOMKilled')`, fileRead, msgID, w.account)
	require.NoError(t, err)
	_, err = w.db.Exec(`UPDATE llm_conversation_messages SET response = response || ' [Shell - E2](#task-' || $1 || ')' WHERE id = $2`, fileRead, msgID)
	require.NoError(t, err)
	stubWriter(t, func(string) (writerOutput, error) {
		return writerOutput{Findings: []writerFinding{
			{Run: 0, Id: "new-1", Scope: "workload", Kind: "standing", Cause: "from the alert payload", Status: "confirmed", CitedTaskIds: []string{fileRead}},
			{Run: 0, Id: "new-2", Scope: "workload", Kind: "standing", Cause: "from a live call", Status: "confirmed", CitedTaskIds: []string{live}},
		}}, nil
	})
	foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref)
	doc := w.doc()
	require.Len(t, doc.Findings, 2)
	assert.Equal(t, playbookStatusNotRechecked, doc.Findings[0].LastStatus, "a workspace file read is not live evidence")
	assert.Equal(t, playbookStatusConfirmed, doc.Findings[1].LastStatus)
	_ = eventID
}

// The writer ran but its result can never be stored (here a NUL character, which the queue's JSON column refuses):
// the run goes back with an attempt counted and a wait, not to the writer again on the next tick.
func TestPlaybookFoldFailureAfterTheWriterCountsAnAttempt(t *testing.T) {
	w := newPlaybookWorld(t)
	w.run("run")
	stubWriter(t, func(input string) (writerOutput, error) {
		out := confirmEveryRun(input)
		out.Findings[0].Cause = "vmsingle\x00OOMKilled"
		return out, nil
	})
	foldPlaybookKeyWith(testWorkerContext(), w.db, w.ref)
	assert.Equal(t, map[string]int{"queued": 1}, w.states())
	var attempts int
	var next *string
	require.NoError(t, w.db.QueryRow(`SELECT ((analysis::jsonb) ->> 'attempts')::int, (analysis::jsonb) ->> 'next_attempt_at' FROM event_log_analysis WHERE analysis_type = 'playbook_fold'`).Scan(&attempts, &next))
	assert.Equal(t, 1, attempts)
	require.NotNil(t, next, "it waits before the next try")
}
