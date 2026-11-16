// Package historyscrub masks credentials in AI chat history stored before tool
// output was masked (#43660). Tool output was saved as it came back until
// 2026-10-13, and some writers stored raw output after that; an attacker read
// these rows in the 2026-11-05 incident.
//
// It is a data backfill (docs/data-backfills.md): a leader job walks each table
// below by primary key in small batches, applies egressfilter.RedactSecrets
// (the tool-output rules, without per-tenant settings) to the listed columns,
// and records progress and counts in data_backfill_runs, one row per table. A
// finished table is never scanned again. Every install runs it on upgrade.
//
// llm_server_history_scrub_mode picks what it does: "apply" (the default)
// first finishes the dry run, then rewrites; "dry_run" only counts what would
// change and writes nothing to the scanned tables; "off" stops it. The two
// modes keep separate progress rows, so a finished dry run does not mark the
// real pass done.
package historyscrub

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security/egressfilter"
)

const (
	ModeOff    = "off"
	ModeDryRun = "dry_run"
	ModeApply  = "apply"

	// runVersion names the progress rows. Bump it to scan everything again,
	// e.g. after the tool-output rules gain a format they missed.
	runVersion = "chat_history_scrub_v2"
	jobName    = "chat_history_scrub"
	// staleAfter is how long an unfinished row must be untouched before its
	// held columns are masked. Runs that crashed or were abandoned keep an
	// unfinished status for good (on dev, 99.9% of unfinished rows were over a
	// day old); a week leaves time to answer a paused question.
	staleAfter  = 7 * 24 * time.Hour
	jobInterval = time.Minute
	// tickTimeout bounds one tick under the interval, so a slow batch cannot
	// hold the leader job; the next tick resumes from the saved cursor.
	tickTimeout = 50 * time.Second
	// batchSize is small because a row can hold megabytes (a full prompt in
	// llm_conversation_token_usage, an uncapped tool output).
	batchSize = 50
	// batchBytes caps the stored size of one batch (the 50 rows are cut short
	// when larger), so a batch of multi-MB rows cannot push the pod past its
	// memory limit. At least one row is always taken.
	batchBytes = 8 << 20
	// pausePerMB paces the reads: after each batch the job waits this long per
	// MB of text it read, about 5 MB/s, so a run of small rows is not slowed by
	// a fixed pause and a run of large ones cannot read faster than that.
	pausePerMB = 200 * time.Millisecond
	// minBatchPause is the least wait after a batch, so a run of tiny rows
	// (short tool arguments) is still paced: with ~35 ms per batch query it
	// holds a pass to about 600 rows a second.
	minBatchPause = 50 * time.Millisecond
	startID       = "00000000-0000-0000-0000-000000000000"

	// ruleSecretReadOutput counts outputs replaced whole (secretReadCommand).
	ruleSecretReadOutput = "secret-read-output"
	// secretReadReplacement replaces the whole output of a command that read
	// Kubernetes Secrets or decoded base64. The rules mask values by name or
	// shape; base64 Secret data and decoded values under ordinary key names
	// match neither.
	secretReadReplacement = "[REDACTED:" + ruleSecretReadOutput + "] Output removed: the command read Kubernetes Secrets or decoded base64 (#43660)."
)

// target is one table and the columns that hold tool output or text derived
// from it. scope is the column counted per account or tenant in the stats.
type target struct {
	table string
	// pass names a second pass over a table already scanned, so it gets its
	// own progress row; empty for the table's first pass.
	pass    string
	columns []string
	scope   string
	// toolCalls turns on the rules only llm_conversation_tool_calls needs:
	// whole-output replacement for secret reads, and an updated_at bump so an
	// open conversation view fetches the masked row.
	toolCalls bool
	// held columns are left alone while the row's status is in unfinished:
	// the app may still run from them (an approved write from a tool call's
	// parameters, a resumed agent from its saved state and task). A row
	// untouched for staleAfter is masked anyway: it never finished.
	held       map[string]bool
	unfinished map[string]bool
	// stateColumns are never rewritten on a row whose kindColumn value is in
	// stateKinds: such a row keeps machine state there (JSON a writer reads
	// back), not text from a tool or a model.
	kindColumn   string
	stateKinds   map[string]bool
	stateColumns map[string]bool
}

// targets are scanned in order, raw tool output first. Columns or tables an
// install does not have are skipped.
var targets = []target{
	{table: "llm_conversation_tool_calls", columns: []string{"response", "parameters", "params_sql", "thought", "metadata"}, scope: "account_id", toolCalls: true,
		held: set("parameters"), unfinished: set("in_progress", "waiting", "waiting_for_client")},
	{table: "llm_conversation_agent", columns: agentColumns, scope: "account_id",
		held: set(agentColumns...), unfinished: agentUnfinished},
	{table: "llm_conversation_messages", columns: []string{"message", "response", "compact_response"}, scope: "account_id"},
	{table: "llm_conversation_agent_critiques", columns: []string{"input", "critiqued_content", "feedback", "audit_metadata"}, scope: "account_id"},
	{table: "llm_conversation_token_usage", columns: []string{"prompt_messages", "response_content"}, scope: "account_id"},
	{table: "llm_watch_tasks", columns: []string{"last_poll_result", "final_result"}, scope: "account_id"},
	{table: "llm_conversations", columns: []string{"context"}, scope: "account_id"},
	// A playbook_fold row's analysis is the JSON state of a queued playbook
	// update; masking could leave it unreadable to the queue.
	{table: "event_log_analysis", columns: []string{"analysis", "summary"},
		kindColumn: "analysis_type", stateKinds: set("playbook_fold"), stateColumns: set("analysis")},
	{table: "llm_conversation_memory", columns: []string{"content"}, scope: "account_id"},
	{table: "llm_memory_collective", columns: []string{"subject", "body"}, scope: "tenant_id"},
	{table: "llm_memory_decisions", columns: []string{"subject", "context", "outcome", "rationale"}, scope: "tenant_id"},
	{table: "llm_memory_patterns", columns: []string{"subject", "description", "metadata"}, scope: "tenant_id"},
	// Columns the first passes missed, scanned in passes of their own so an
	// install that finished the first passes reads only these columns again.
	// query_context carries earlier steps' tool output into a sub-agent; it is
	// not held on running agents because nothing reads it back from the row.
	// messages.metadata holds the egressfilter audit, which records the raw
	// matched values on a tenant with EGRESSFILTER_REVEAL_VALUES on.
	{table: "llm_conversation_agent", pass: "query_context", columns: []string{"query_context"}, scope: "account_id"},
	{table: "llm_conversation_messages", pass: "metadata", columns: []string{"metadata"}, scope: "account_id"},
}

var agentColumns = []string{"response", "agent_step_response", "state", "query", "thought", "response_summary"}

var agentUnfinished = set("in_progress", "waiting", "needs_user_input", "waiting_for_client_tool")

// key names the target's progress row: the table, plus the pass when it has one.
func (t target) key() string {
	if t.pass == "" {
		return t.table
	}
	return t.table + "." + t.pass
}

func set(values ...string) map[string]bool {
	m := make(map[string]bool, len(values))
	for _, v := range values {
		m[v] = true
	}
	return m
}

// secretReadCommand matches a command whose output holds secret values the
// rules cannot see: Kubernetes Secrets printed with their data, base64
// decoding, and Helm release values or manifests.
var secretReadCommand = regexp.MustCompile(`(?i)\bget\b[^|;&]*\bsecrets?\b[^|;&]*` + outputFlag + `|\bget\b[^|;&]*` + outputFlag + `[^|;&]*\bsecrets?\b|@base64d|\bbase64\s+(?:-d|-D|--decode)\b|\bhelm\s+get\s+(?:values|manifest|all)\b`)

const outputFlag = `(?:-o|--output)[\s=]*(?:yaml|json|jsonpath|go-template|custom-columns)`

var placeholder = regexp.MustCompile(`\[REDACTED:([A-Za-z0-9_-]+)\]`)

// Stats is what one pass did, saved in data_backfill_runs.stats. Counts only;
// never a value.
type Stats struct {
	RowsRead    int64 `json:"rows_read"`
	RowsChanged int64 `json:"rows_changed"`
	// RowsSkippedConcurrent counts rows the app rewrote between read and update.
	RowsSkippedConcurrent int64 `json:"rows_skipped_concurrent,omitempty"`
	// RowsFailed counts rows whose update the database refused; they keep
	// their value and the pass goes on (the error is logged with the row id).
	RowsFailed int64 `json:"rows_failed,omitempty"`
	// ValuesSkippedInvalidJSON counts JSON values whose masked text would not
	// parse, left as they were.
	ValuesSkippedInvalidJSON int64 `json:"values_skipped_invalid_json,omitempty"`
	// RowsHeld counts unfinished rows whose held columns were left alone; a
	// later run version picks them up once they finish.
	RowsHeld int64 `json:"rows_held,omitempty"`
	// RowsStale counts unfinished rows untouched for staleAfter, masked whole.
	RowsStale int64            `json:"rows_stale,omitempty"`
	ByColumn  map[string]int64 `json:"by_column,omitempty"`
	ByRule    map[string]int64 `json:"by_rule,omitempty"`
	// ByScope counts changed rows per account (or tenant) id.
	ByScope map[string]int64 `json:"by_scope,omitempty"`
	Note    string           `json:"note,omitempty"`
}

func (s *Stats) add(o Stats) {
	s.RowsRead += o.RowsRead
	s.RowsChanged += o.RowsChanged
	s.RowsSkippedConcurrent += o.RowsSkippedConcurrent
	s.RowsFailed += o.RowsFailed
	s.RowsHeld += o.RowsHeld
	s.RowsStale += o.RowsStale
	s.ValuesSkippedInvalidJSON += o.ValuesSkippedInvalidJSON
	s.ByColumn = addCounts(s.ByColumn, o.ByColumn)
	s.ByRule = addCounts(s.ByRule, o.ByRule)
	s.ByScope = addCounts(s.ByScope, o.ByScope)
}

func addCounts(dst, src map[string]int64) map[string]int64 {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]int64, len(src))
	}
	for k, v := range src {
		dst[k] += v
	}
	return dst
}

// row is one row read for a pass. values holds the target columns that exist;
// a NULL column is absent.
type row struct {
	id     string
	scope  string
	status string
	// stale is set when the row was last updated (or, never updated, created)
	// more than staleAfter ago.
	stale bool
	// kind is the target's kindColumn value; empty when it has none.
	kind   string
	values map[string]string
}

// change is one column to rewrite, guarded by the value that was read.
type change struct {
	column string
	old    string
	new    string
}

type store interface {
	// Columns returns the data type of each of want that table has; empty when
	// the table does not exist.
	Columns(ctx context.Context, table string, want []string) (map[string]string, error)
	Progress(ctx context.Context, name string) (lastID string, done bool, stats Stats, err error)
	SaveProgress(ctx context.Context, name, lastID string, done bool, stats Stats) error
	Batch(ctx context.Context, t target, columns []string, after string, limit int, maxBytes int64) ([]row, error)
	// Update rewrites the changes and reports false when a guarded value no
	// longer matches (the row was written in between).
	Update(ctx context.Context, t target, id string, changes []change, types map[string]string) (bool, error)
}

// allDone is set once every pass of the configured mode has finished, so later
// ticks of this process skip the progress lookups.
var allDone atomic.Value // string: the mode that finished

// Register schedules the scrub on the elected leader. A process that may not
// lead (a laptop pointed at a shared database) skips it.
func Register() error {
	if !config.IsSchedulerLeaderEligible() {
		return nil
	}
	return common.NewLeaderIntervalJob(jobName, func() error {
		mode := config.Config.LlmServerHistoryScrubMode
		if mode != ModeDryRun && mode != ModeApply {
			return nil
		}
		// An install that turned tool-output masking off keeps its history as is.
		if !config.Config.LlmServerEgressFilterEnabled || !config.Config.LlmServerEgressFilterSecretsEnabled ||
			!config.Config.LlmServerEgressFilterToolOutputRedactEnabled {
			return nil
		}
		if done, _ := allDone.Load().(string); done == mode {
			return nil
		}
		dbManager, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			slog.Error("historyscrub: database unavailable", "error", err)
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), tickTimeout)
		defer cancel()
		state, err := tick(ctx, &sqlStore{dbms: dbManager}, mode, pausePerMB)
		if err != nil && ctx.Err() == nil {
			// Typically data_backfill_runs.stats is not migrated yet; the next tick retries.
			slog.Warn("historyscrub: tick failed", "mode", mode, "error", err)
		}
		if state == passDone {
			allDone.Store(mode)
		}
		return nil
	}, jobInterval)
}

func runName(mode, table string) string {
	if mode == ModeDryRun {
		return runVersion + "_dryrun:" + table
	}
	return runVersion + ":" + table
}

// passState is where one table's pass stands after a tick.
type passState int

const (
	passDone passState = iota
	// passPending: the tick ran out of time; the next tick resumes here.
	passPending
	// passAbsent: the table is not there yet (its migration may deploy after
	// this server); the tick moves on and a later one checks again.
	passAbsent
)

// tick runs one tick of mode. apply first finishes the dry run, so every
// install records what it is about to change before anything is rewritten,
// including one that upgrades straight to a release where apply is the default.
func tick(ctx context.Context, st store, mode string, pacing time.Duration) (passState, error) {
	if mode == ModeApply {
		if state, err := runTick(ctx, st, ModeDryRun, pacing); err != nil || state == passPending {
			return passPending, err
		}
	}
	return runTick(ctx, st, mode, pacing)
}

// runTick advances the passes of mode in order until ctx ends. It returns
// passPending when a pass stopped early, passAbsent when every present table
// is done but some are not created yet, and passDone when all are done.
func runTick(ctx context.Context, st store, mode string, pacing time.Duration) (passState, error) {
	result := passDone
	for _, t := range targets {
		state, err := runPass(ctx, st, mode, t, pacing)
		if err != nil {
			return passPending, err
		}
		switch state {
		case passPending:
			return passPending, nil
		case passAbsent:
			result = passAbsent
		}
	}
	return result, nil
}

// saveTimeout bounds the progress save made after the tick's own deadline
// passed, so work done in a slow batch is not lost.
const saveTimeout = 5 * time.Second

// runPass walks one table from its saved cursor.
// pacing is the wait per MB of text read (pausePerMB); 0 does not wait.
func runPass(ctx context.Context, st store, mode string, t target, pacing time.Duration) (passState, error) {
	name := runName(mode, t.key())
	last, done, stats, err := st.Progress(ctx, name)
	if err != nil {
		return passPending, fmt.Errorf("historyscrub: read progress of %s: %w", name, err)
	}
	if done {
		return passDone, nil
	}
	want := append(append([]string{}, t.columns...), "updated_at")
	types, err := st.Columns(ctx, t.table, want)
	if err != nil {
		return passPending, fmt.Errorf("historyscrub: columns of %s: %w", t.table, err)
	}
	var columns []string
	for _, c := range t.columns {
		if _, ok := types[c]; ok {
			columns = append(columns, c)
		}
	}
	if len(columns) == 0 {
		return passAbsent, nil
	}
	if last == "" {
		last = startID
	}
	for {
		if ctx.Err() != nil {
			return passPending, nil
		}
		rows, err := st.Batch(ctx, t, columns, last, batchSize, batchBytes)
		if err != nil {
			if ctx.Err() != nil {
				return passPending, nil
			}
			return passPending, fmt.Errorf("historyscrub: %s batch after %s: %w", t.table, last, err)
		}
		if len(rows) == 0 {
			if err := st.SaveProgress(ctx, name, last, true, stats); err != nil {
				return passPending, fmt.Errorf("historyscrub: save progress of %s: %w", name, err)
			}
			logPass(mode, t.key(), stats)
			return passDone, nil
		}
		batch, processed := scrubBatch(ctx, st, mode, t, rows, types)
		stats.add(batch)
		if processed > 0 {
			last = rows[processed-1].id
		}
		// Saved even when the tick's deadline passed mid-batch, so rows already
		// rewritten are not lost from the counts and the cursor still moves.
		saveCtx, cancel := ctx, context.CancelFunc(func() {})
		if ctx.Err() != nil {
			saveCtx, cancel = context.WithTimeout(context.Background(), saveTimeout)
		}
		err = st.SaveProgress(saveCtx, name, last, false, stats)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return passPending, nil
			}
			return passPending, fmt.Errorf("historyscrub: save progress of %s: %w", name, err)
		}
		if processed < len(rows) {
			return passPending, nil
		}
		if pause := pauseFor(rows, pacing); pause > 0 {
			select {
			case <-ctx.Done():
				return passPending, nil
			case <-time.After(pause):
			}
		}
	}
}

// pauseFor is how long to wait after reading rows: pacing per MB of their
// text, and at least minBatchPause. Pacing 0 (tests) does not wait.
func pauseFor(rows []row, pacing time.Duration) time.Duration {
	if pacing <= 0 {
		return 0
	}
	var n int
	for _, r := range rows {
		for _, v := range r.values {
			n += len(v)
		}
	}
	return max(time.Duration(float64(pacing)*float64(n)/(1<<20)), minBatchPause)
}

// scrubBatch rewrites rows in order until ctx ends, and returns the counts and
// how many rows it finished.
func scrubBatch(ctx context.Context, st store, mode string, t target, rows []row, types map[string]string) (Stats, int) {
	var batch Stats
	for i, r := range rows {
		if ctx.Err() != nil {
			return batch, i
		}
		changes, rs := rewriteRow(t, r, types)
		batch.add(rs)
		batch.RowsRead++
		if len(changes) == 0 {
			continue
		}
		if mode == ModeApply {
			// A row whose masking outlasted the tick still gets its update, so a
			// slow row is never retried forever.
			updateCtx, cancel := ctx, context.CancelFunc(func() {})
			if ctx.Err() != nil {
				updateCtx, cancel = context.WithTimeout(context.Background(), saveTimeout)
			}
			ok, err := st.Update(updateCtx, t, r.id, changes, types)
			cancel()
			if err != nil {
				if updateCtx.Err() != nil {
					// Not counted as read: the next tick reads it again.
					batch.RowsRead--
					return batch, i
				}
				// One row the database refuses must not stall every table after it.
				slog.Warn("historyscrub: row not updated", "table", t.key(), "id", r.id, "error", err)
				batch.RowsFailed++
				continue
			}
			if !ok {
				batch.RowsSkippedConcurrent++
				continue
			}
		}
		batch.RowsChanged++
		for _, c := range changes {
			batch.ByColumn = addCounts(batch.ByColumn, map[string]int64{c.column: 1})
			batch.ByRule = addCounts(batch.ByRule, ruleCounts(c.old, c.new))
		}
		if r.scope != "" {
			batch.ByScope = addCounts(batch.ByScope, map[string]int64{r.scope: 1})
		}
	}
	return batch, len(rows)
}

func logPass(mode, table string, s Stats) {
	slog.Info("historyscrub: pass done", "mode", mode, "table", table,
		"rows_read", s.RowsRead, "rows_changed", s.RowsChanged,
		"rows_skipped_concurrent", s.RowsSkippedConcurrent, "rows_failed", s.RowsFailed, "rows_held", s.RowsHeld,
		"rows_stale", s.RowsStale,
		"values_skipped_invalid_json", s.ValuesSkippedInvalidJSON,
		"by_column", s.ByColumn, "by_rule", s.ByRule, "accounts", len(s.ByScope))
}

// rewriteRow returns the columns of r that masking changes, and the stats that
// are per value rather than per row.
func rewriteRow(t target, r row, types map[string]string) ([]change, Stats) {
	var changes []change
	var stats Stats
	secretRead := t.toolCalls && secretReadCommand.MatchString(r.values["parameters"])
	unfinished := t.unfinished[strings.ToLower(r.status)]
	switch {
	case unfinished && r.stale:
		stats.RowsStale++
		unfinished = false
	case unfinished:
		stats.RowsHeld++
	}
	stateRow := t.stateKinds[r.kind]
	for _, c := range t.columns {
		old, ok := r.values[c]
		if !ok || old == "" {
			continue
		}
		if unfinished && t.held[c] {
			continue
		}
		if stateRow && t.stateColumns[c] {
			continue
		}
		var masked string
		if secretRead && c == "response" {
			masked = secretReadReplacement
			if isJSONType(types[c]) {
				b, _ := json.Marshal(secretReadReplacement)
				masked = string(b)
			}
		} else {
			masked = egressfilter.RedactSecrets(old)
		}
		if masked == old {
			continue
		}
		if isJSONType(types[c]) && !json.Valid([]byte(masked)) {
			stats.ValuesSkippedInvalidJSON++
			continue
		}
		changes = append(changes, change{column: c, old: old, new: masked})
	}
	return changes, stats
}

func isJSONType(dataType string) bool { return dataType == "jsonb" || dataType == "json" }

// ruleCounts is the number of placeholders per rule that new has beyond old.
func ruleCounts(old, new string) map[string]int64 {
	counts := map[string]int64{}
	for _, m := range placeholder.FindAllStringSubmatch(new, -1) {
		counts[m[1]]++
	}
	for _, m := range placeholder.FindAllStringSubmatch(old, -1) {
		counts[m[1]]--
	}
	maps.DeleteFunc(counts, func(_ string, n int64) bool { return n <= 0 })
	return counts
}
