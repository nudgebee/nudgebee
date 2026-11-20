package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"nudgebee/llm/budget"
	"nudgebee/llm/common"
	"nudgebee/llm/events"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
)

// The fold worker is a leader job: it takes the alerts with queued folds, and for each one merges up to
// playbookBatchMax runs into its playbook with one writer call. Only one writer call per alert is in flight at a
// time on the leader; the playbook's version and each row's claim token make a write by a second worker (leader
// handover) fail instead of double counting.

const (
	playbookFoldInterval   = time.Minute
	playbookKeysPerTick    = 20
	playbookBatchMax       = 5
	playbookRoundsPerKey   = 4
	playbookMaxAttempts    = 3
	playbookDBTimeout      = 20 * time.Second
	playbookSourceCallRows = 300
)

// playbookRoundMinTime is the least time a round needs (claim, read, a writer call): a round is not started with less
// left before the key's deadline. A var so tests can change it.
var playbookRoundMinTime = 90 * time.Second

// playbookKeyDeadline bounds the work on one alert per tick. A var so tests can shorten it.
var playbookKeyDeadline = 4 * time.Minute

// playbookBookkeepingContext is a fresh, short context for queue and playbook writes. They must land even when the
// key's deadline ran out during the writer call, or a fold would stay claimed with no attempt counted.
func playbookBookkeepingContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), playbookDBTimeout)
}

// playbookRetryAfter is the wait before attempt n+1 of a fold whose writer call failed (budget, model error).
var playbookRetryAfter = []time.Duration{5 * time.Minute, 30 * time.Minute, 2 * time.Hour}

var playbookTaskCitation = regexp.MustCompile(`#task-([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)

// playbookNonDataTools are calls that carry nothing about how to get data in the environment.
var playbookNonDataTools = map[string]bool{
	"update_notebook_v2": true, "react_critique": true, "submit_analysis": true, "load_skills": true, "search_skills": true,
	"get_remediation_plan": true, "propose_fix": true, "file_view": true, "file_find": true, "rg": true, "git": true,
	"repo_clone": true, "get_event_by_id": true,
}

// workspaceTextTools only read or reshape text that is already in the workspace; they reach nothing in the environment.
var workspaceTextTools = map[string]bool{
	"cat": true, "jq": true, "grep": true, "egrep": true, "head": true, "tail": true, "ls": true, "sed": true, "awk": true,
	"wc": true, "less": true, "more": true, "find": true, "echo": true, "printf": true, "sort": true, "uniq": true,
	"cut": true, "tr": true,
}

// shellCommandSeparators splits a shell script into the commands it runs.
var shellCommandSeparators = regexp.MustCompile(`\n|;|&&|\|\||\|`)

// workspaceFileRead reports a shell call that only reads files the pipeline or an earlier call saved in the workspace:
// every command it runs is a text tool. A script that prints a header with echo and then runs kubectl reads the
// environment, so it is live evidence.
func workspaceFileRead(params string) bool {
	var p struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(params), &p); err != nil || strings.TrimSpace(p.Command) == "" {
		return false
	}
	ran := false
	for _, part := range shellCommandSeparators.Split(p.Command, -1) {
		fields := strings.Fields(part)
		if len(fields) == 0 {
			continue
		}
		ran = true
		if !workspaceTextTools[strings.TrimPrefix(fields[0], "(")] {
			return false
		}
	}
	return ran
}

// RegisterAlertPlaybookFolds starts the leader job that merges finished investigations and chat follow-ups into
// their alerts' playbooks.
func RegisterAlertPlaybookFolds() error {
	return common.NewLeaderIntervalJob("alert_playbook_folds", runPlaybookFolds, playbookFoldInterval)
}

func runPlaybookFolds() error {
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return fmt.Errorf("alert_playbook_folds: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), playbookDBTimeout)
	defer cancel()
	if n, err := events.SkipStalePlaybookFolds(ctx, dbManager.Db); err != nil {
		slog.Warn("alert playbook: unable to drop stale folds", "error", err)
	} else if n > 0 {
		slog.Info("alert playbook: dropped stale folds", "count", n)
	}
	queueVoteFolds(ctx, dbManager.Db)
	keys, err := events.DuePlaybookKeys(ctx, dbManager.Db, playbookKeysPerTick)
	if err != nil {
		return fmt.Errorf("alert_playbook_folds: %w", err)
	}
	for _, ref := range keys {
		foldPlaybookKey(dbManager.Db, ref)
	}
	return nil
}

// playbookWorkerContext is the context the writer runs under for an account: NudgeBee on that account alone.
func playbookWorkerContext(accountID string, deadline time.Duration) (*security.RequestContext, context.CancelFunc, error) {
	tenant, err := security.GetTenantIdFromAccountId(accountID)
	if err != nil || tenant == "" {
		return nil, nil, fmt.Errorf("tenant of account %s: %v", accountID, err)
	}
	base := security.NewRequestContextForTenantAccountAdmin(tenant, security.GetSystemUserId(), []string{accountID})
	bg, cancel := context.WithTimeout(context.Background(), deadline)
	return security.NewRequestContext(bg, base.GetSecurityContext(), slog.Default(), base.GetTracer(), nil), cancel, nil
}

// foldPlaybookKey merges the alert's due folds, a batch at a time, within playbookKeyDeadline.
func foldPlaybookKey(db *sqlx.DB, ref events.PlaybookKeyRef) {
	ctx, cancel, err := playbookWorkerContext(ref.AccountId, playbookKeyDeadline)
	if err != nil {
		slog.Warn("alert playbook: no context for account", "error", err, "account_id", ref.AccountId)
		return
	}
	defer cancel()
	// The writer is part of investigating the alert, so it spends the investigation budget. Over the budget the
	// folds stay queued and are merged once there is budget again.
	tenant := ctx.GetSecurityContext().GetTenantId()
	if exceeded, reason := budget.CheckBudgetLimitsForReply(tenant, ref.AccountId, budget.ModuleInvestigation, ctx.GetLogger()); exceeded {
		ctx.GetLogger().Info("alert playbook: investigation budget reached, folds left queued", "reason", reason,
			"account_id", ref.AccountId, "key", ref.Key)
		return
	}
	foldPlaybookKeyWith(llmruntime.WithUsageLink(ctx, llmruntime.UsageLink{TenantID: tenant, SessionID: playbookSessionID(ref.Key)}), db, ref)
}

// playbookSessionID is the session the writer's calls are charged under; its event- prefix puts them in the
// investigation budget (budget.ModuleForSession).
func playbookSessionID(key string) string {
	return events.SessionIdPrefixEvent + "playbook-" + key
}

// foldPlaybookKeyWith merges the alert's due folds under ctx, a batch at a time.
func foldPlaybookKeyWith(ctx *security.RequestContext, db *sqlx.DB, ref events.PlaybookKeyRef) {
	for round := 0; round < playbookRoundsPerKey; round++ {
		if deadline, ok := ctx.GetContext().Deadline(); ok && time.Until(deadline) < playbookRoundMinTime {
			return
		}
		folds, token, err := events.ClaimPlaybookFolds(ctx.GetContext(), db, ref, playbookBatchMax)
		if err != nil {
			ctx.GetLogger().Warn("alert playbook: claim failed", "error", err, "key", ref.Key)
			return
		}
		if len(folds) == 0 {
			return
		}
		if !foldBatch(ctx, db, ref, folds, token) {
			return
		}
	}
}

// foldBatch merges one claimed batch and reports whether the alert should be looked at again this tick.
func foldBatch(ctx *security.RequestContext, db *sqlx.DB, ref events.PlaybookKeyRef, folds []events.PlaybookFold, token string) bool {
	// The account may have turned playbooks off since these were queued: end them without a writer call.
	if !isAlertPlaybookEnabled(ref.AccountId) {
		for _, f := range folds {
			finishFoldAlone(ctx, db, f, token, map[string]any{"state": events.FoldSkipped, "reason": "alert playbooks are off for the account", "finished_at": time.Now().UTC()})
		}
		return false
	}
	items, skipped, unread := loadFoldItems(ctx, db, folds)
	for _, s := range skipped {
		finishFoldAlone(ctx, db, s.fold, token, map[string]any{"state": events.FoldSkipped, "reason": s.reason, "finished_at": time.Now().UTC()})
	}
	for _, u := range unread {
		backoffFold(ctx, db, foldItem{Fold: u.fold}, token, fmt.Errorf("source not read: %s", u.reason))
	}
	if len(items) == 0 {
		return true
	}
	row, err := events.GetPlaybookDoc(ctx.GetContext(), db, ref.AccountId, ref.Key)
	if err != nil {
		ctx.GetLogger().Warn("alert playbook: unable to read playbook", "error", err, "key", ref.Key)
		releaseFolds(ctx, db, items, token, nil)
		return false
	}
	doc := &playbookDoc{Key: ref.Key}
	expected := 0
	if row != nil {
		if doc, err = decodePlaybookDoc(row.Data); err != nil {
			ctx.GetLogger().Error("alert playbook: stored playbook is not readable; leaving it as is", "error", err, "key", ref.Key)
			releaseFolds(ctx, db, items, token, nil)
			return false
		}
		expected = row.Version
	}
	batch, overflow := sizePlaybookBatch(doc, items)
	releaseFolds(ctx, db, overflow, token, nil)
	if err := foldInto(ctx, db, ref, doc, expected, batch, token); err != nil {
		if len(batch) > 1 && errors.Is(err, errPlaybookWriterCall) {
			// One bad run must not fail the others: try them one at a time before counting an attempt on any.
			for _, it := range batch {
				if ctx.GetContext().Err() != nil {
					// The key's time ran out (often during the batch call itself): count the attempt, do not just
					// put the run back, or a run that is always too slow is retried forever.
					backoffFold(ctx, db, it, token, fmt.Errorf("%w: %v", errPlaybookWriterCall, ctx.GetContext().Err()))
					continue
				}
				rctx, rcancel := playbookBookkeepingContext()
				row, rerr := events.GetPlaybookDoc(rctx, db, ref.AccountId, ref.Key)
				rcancel()
				if rerr == nil {
					single, ver := &playbookDoc{Key: ref.Key}, 0
					if row != nil {
						if d, derr := decodePlaybookDoc(row.Data); derr == nil {
							single, ver = d, row.Version
						}
					}
					if ferr := foldInto(ctx, db, ref, single, ver, []foldItem{it}, token); ferr != nil {
						retryFolds(ctx, db, []foldItem{it}, token, ferr)
					}
				} else {
					releaseFolds(ctx, db, []foldItem{it}, token, nil)
				}
			}
			return true
		}
		if errors.Is(err, errPlaybookWriterCall) {
			for _, it := range batch {
				backoffFold(ctx, db, it, token, err)
			}
			return true
		}
		ctx.GetLogger().Info("alert playbook: fold not written, runs back in the queue", "reason", err, "key", ref.Key)
		retryFolds(ctx, db, batch, token, err)
		return false
	}
	return true
}

var (
	errPlaybookWriterCall = errors.New("writer call failed")
	errPlaybookConflict   = errors.New("another writer changed the playbook first")
)

// foldInto runs the writer on batch, applies its output to doc under the rules and stores the playbook and every
// fold row in one transaction — only while the playbook is still at expected and every row is still held under
// token.
func foldInto(ctx *security.RequestContext, db *sqlx.DB, ref events.PlaybookKeyRef, doc *playbookDoc, expected int, batch []foldItem, token string) error {
	input, err := buildWriterInput(doc, batch)
	if err != nil {
		return err
	}
	out, err := callPlaybookWriter(ctx, ref.AccountId, input)
	if err != nil {
		return fmt.Errorf("%w: %v", errPlaybookWriterCall, err)
	}
	dbCtx, cancel := playbookBookkeepingContext()
	defer cancel()
	eventIDs := make([]string, 0, len(batch))
	for _, it := range batch {
		eventIDs = append(eventIDs, it.EventId)
	}
	counted, err := events.CountedForEvents(dbCtx, db, ref, eventIDs)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	res := applyWriterOutput(doc, batch, out, counted, now)
	doc.Key, doc.Version, doc.UpdatedAt = ref.Key, expected+1, now
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	tx, err := db.BeginTxx(dbCtx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ok, err := events.WritePlaybookDoc(dbCtx, tx, ref.AccountId, ref.Key, expected, data)
	if err != nil {
		return err
	}
	if !ok {
		return errPlaybookConflict
	}
	snapshot := string(data)
	for i, it := range batch {
		patch := map[string]any{
			"state": events.FoldDone, "finished_at": now, "doc_version_after": doc.Version,
			"writer_output": writerOutputFor(out, i), "applied_ops": changesFor(res.Changes, i),
			"counted": res.Counted[i], "attempts": it.Fold.Attempts,
		}
		if i == 0 && len(res.Evicted) > 0 {
			patch["evicted"] = res.Evicted
		}
		held, err := events.FinishPlaybookFold(dbCtx, tx, it.Fold.Id, token, patch, &snapshot)
		if err != nil {
			return err
		}
		if !held {
			return errPlaybookConflict
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	common.MetricsEventAnalysisOperationsTotal("alert_playbook_fold", "done", ref.AccountId)
	ctx.GetLogger().Info("alert playbook: folded", "key", ref.Key, "runs", len(batch), "version", doc.Version,
		"changes", len(res.Changes), "evicted", len(res.Evicted))
	return nil
}

// writerOutputFor is the part of the writer's reply about run i, as stored on its fold row.
func writerOutputFor(out writerOutput, i int) writerOutput {
	part := writerOutput{}
	if i == out.DefinitionRun {
		part.Definition, part.DefinitionRun, part.DefinitionSourceCall = out.Definition, out.DefinitionRun, out.DefinitionSourceCall
	}
	for _, op := range out.DataGuideOps {
		if op.Run == i {
			part.DataGuideOps = append(part.DataGuideOps, op)
		}
	}
	for _, op := range out.CheckOps {
		if op.Run == i {
			part.CheckOps = append(part.CheckOps, op)
		}
	}
	for _, f := range out.Findings {
		if f.Run == i {
			part.Findings = append(part.Findings, f)
		}
	}
	return part
}

func changesFor(changes []appliedChange, i int) []appliedChange {
	var out []appliedChange
	for _, c := range changes {
		if c.Run == i {
			out = append(out, c)
		}
	}
	return out
}

// sizePlaybookBatch keeps the oldest runs whose writer input fits playbookWriterInputBudget with the playbook; a
// single run over the budget is cut further (fewer calls, shorter text) rather than dropped.
func sizePlaybookBatch(doc *playbookDoc, items []foldItem) ([]foldItem, []foldItem) {
	base, _ := json.Marshal(writerPlaybookView(doc, batchWorkloads(items)))
	used := len(base) + 200
	var batch []foldItem
	for i, it := range items {
		size := writerRunSize(it)
		if len(batch) == 0 && used+size > playbookWriterInputBudget {
			it = shrinkFoldItem(it, playbookWriterInputBudget-used)
			size = writerRunSize(it)
		}
		if len(batch) > 0 && used+size > playbookWriterInputBudget {
			return batch, items[i:]
		}
		batch = append(batch, it)
		used += size
	}
	return batch, nil
}

// shrinkFoldItem cuts an item down toward budget bytes: uncited calls first, then the text. It works on copies of the
// item's call sets, so the caller's item is never changed.
func shrinkFoldItem(it foldItem, budget int) foldItem {
	it.AllCalls, it.OwnCalls = copyCallSet(it.AllCalls), copyCallSet(it.OwnCalls)
	for writerRunSize(it) > budget && len(it.Calls) > 0 {
		drop := -1
		for i := len(it.Calls) - 1; i >= 0; i-- {
			if !it.Calls[i].Cited {
				drop = i
				break
			}
		}
		if drop < 0 {
			drop = len(it.Calls) - 1
		}
		delete(it.AllCalls, it.Calls[drop].Id)
		delete(it.OwnCalls, it.Calls[drop].Id)
		it.Calls = append(it.Calls[:drop:drop], it.Calls[drop+1:]...)
	}
	for writerRunSize(it) > budget && len(it.Text) > 1000 {
		it.Text = truncateRunesTo(it.Text, len([]rune(it.Text))*3/4)
	}
	return it
}

func copyCallSet(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func releaseFolds(ctx *security.RequestContext, db *sqlx.DB, items []foldItem, token string, patch map[string]any) {
	if len(items) == 0 {
		return
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.Fold.Id)
	}
	bctx, cancel := playbookBookkeepingContext()
	defer cancel()
	if err := events.ReleasePlaybookFolds(bctx, db, ids, token, patch); err != nil {
		ctx.GetLogger().Warn("alert playbook: unable to put folds back in the queue", "error", err)
	}
}

// backoffFold puts a fold whose writer call failed back in the queue with a wait, or ends it as failed after
// playbookMaxAttempts (its status stays COMPLETED; a later source of the same kind is unaffected).
func backoffFold(ctx *security.RequestContext, db *sqlx.DB, it foldItem, token string, cause error) {
	attempts := it.Fold.Attempts + 1
	if attempts >= playbookMaxAttempts {
		finishFoldAlone(ctx, db, it.Fold, token, map[string]any{"state": events.FoldFailed, "reason": truncateRunesTo(cause.Error(), 300),
			"attempts": attempts, "finished_at": time.Now().UTC()})
		common.MetricsEventAnalysisOperationsTotal("alert_playbook_fold", "failed", it.Fold.AccountId)
		return
	}
	next := time.Now().UTC().Add(playbookRetryAfter[attempts-1])
	releaseFolds(ctx, db, []foldItem{it}, token, map[string]any{"attempts": attempts, "next_attempt_at": next, "reason": truncateRunesTo(cause.Error(), 300)})
}

// retryFolds puts runs whose writer reply did not land back in the queue. Another writer changing the playbook first
// means that writer made progress, so they are taken again at once; any other failure (a failed read or write after
// the writer call) counts an attempt, so a result that can never be stored is not sent to the writer every minute.
func retryFolds(ctx *security.RequestContext, db *sqlx.DB, items []foldItem, token string, cause error) {
	if errors.Is(cause, errPlaybookConflict) {
		releaseFolds(ctx, db, items, token, nil)
		return
	}
	for _, it := range items {
		backoffFold(ctx, db, it, token, cause)
	}
}

func finishFoldAlone(ctx *security.RequestContext, db *sqlx.DB, f events.PlaybookFold, token string, patch map[string]any) {
	bctx, cancel := playbookBookkeepingContext()
	defer cancel()
	if _, err := events.FinishPlaybookFold(bctx, db, f.Id, token, patch, nil); err != nil {
		ctx.GetLogger().Warn("alert playbook: unable to end fold", "error", err, "fold_id", f.Id)
	}
}

type skippedFold struct {
	fold   events.PlaybookFold
	reason string
}

// loadFoldItems reads what each fold's source said and did. A source that is gone is skipped, and so is an
// investigation whose report cites no data call of its own (it learned nothing to keep); a source that could not be
// read (a timeout, a database error) is returned as unread, to be tried again.
func loadFoldItems(ctx *security.RequestContext, db *sqlx.DB, folds []events.PlaybookFold) ([]foldItem, []skippedFold, []skippedFold) {
	var items []foldItem
	var skipped, unread []skippedFold
	for _, f := range folds {
		it, reason, err := loadFoldItem(ctx, db, f)
		if err != nil {
			ctx.GetLogger().Warn("alert playbook: unable to read fold source", "error", err, "fold_id", f.Id)
			unread = append(unread, skippedFold{f, truncateRunesTo(err.Error(), 200)})
			continue
		}
		if reason != "" {
			skipped = append(skipped, skippedFold{f, reason})
			continue
		}
		items = append(items, it)
	}
	return items, skipped, unread
}

func loadFoldItem(ctx *security.RequestContext, db *sqlx.DB, f events.PlaybookFold) (foldItem, string, error) {
	rctx, cancel := context.WithTimeout(ctx.GetContext(), playbookDBTimeout)
	defer cancel()
	it := foldItem{Fold: f, EventId: f.EventId, Workload: normalizePlaybookWorkload(f.Workload), Arm: f.Arm, Source: f.Source, OwnCalls: map[string]bool{}, AllCalls: map[string]bool{}}
	if f.Source == events.FoldSourceVote {
		return loadVoteFoldItem(rctx, db, it)
	}
	var msg struct {
		Message  string `db:"message"`
		Response string `db:"response"`
	}
	err := db.GetContext(rctx, &msg, `SELECT COALESCE(message, '') AS message, COALESCE(response, '') AS response
		 FROM llm_conversation_messages WHERE id = $1::uuid AND account_id = $2::uuid`, f.SourceId, f.AccountId)
	if errors.Is(err, sql.ErrNoRows) {
		return it, "source message gone", nil
	}
	if err != nil {
		return it, "", err
	}
	var ev struct {
		Labels    string    `db:"labels"`
		CreatedAt time.Time `db:"created_at"`
	}
	if err := db.GetContext(rctx, &ev, `SELECT COALESCE(labels::text, '{}') AS labels, created_at FROM events
		 WHERE id = $1::uuid AND cloud_account_id = $2::uuid`, f.EventId, f.AccountId); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return it, "", err
	}
	it.FiredAt, it.Labels = ev.CreatedAt, playbookLabels(ev.Labels)
	text := msg.Response
	if f.Source == events.FoldSourceChat {
		it.UserMessage = truncateRunesTo(egressfilter.RedactSecrets(msg.Message), playbookChatMessageChars)
		it.Text = truncateRunesTo(egressfilter.RedactSecrets(text), playbookChatAnswerChars)
	} else {
		it.Text = truncateRunesTo(egressfilter.RedactSecrets(text), playbookReportChars)
	}
	if strings.TrimSpace(text) == "" && it.UserMessage == "" {
		return it, "source has no text", nil
	}
	cited := map[string]bool{}
	for _, m := range playbookTaskCitation.FindAllStringSubmatch(text, -1) {
		cited[strings.ToLower(m[1])] = true
	}
	var calls []struct {
		Id       string `db:"id"`
		Tool     string `db:"tool_name"`
		Status   string `db:"status"`
		Params   string `db:"parameters"`
		Response string `db:"response"`
	}
	if err := db.SelectContext(rctx, &calls, `SELECT id::text AS id, COALESCE(tool_name, '') AS tool_name, COALESCE(status, '') AS status,
		 COALESCE(LEFT(parameters, 8000), '') AS parameters, COALESCE(LEFT(response, 8000), '') AS response
		 FROM llm_conversation_tool_calls WHERE message_id = $1::uuid AND account_id = $2
		 ORDER BY created_at LIMIT $3`, f.SourceId, f.AccountId, playbookSourceCallRows); err != nil {
		return it, "", err
	}
	type ranked struct {
		order int
		call  foldCall
		live  bool
	}
	var picked []ranked
	liveEvidence := false
	for i, c := range calls {
		isCited := cited[strings.ToLower(c.Id)]
		if playbookNonDataTools[c.Tool] && !isCited {
			continue
		}
		responseChars := playbookCallResponseChars
		if isCited {
			responseChars = playbookCitedCallResponseChars
		}
		fc := foldCall{Id: c.Id, Tool: c.Tool, Status: c.Status, Cited: isCited,
			Params:   truncateRunesTo(redactCallText(c.Params), playbookCallParamChars),
			Response: truncateRunesTo(redactCallText(c.Response), responseChars)}
		// Live evidence is a call that read the environment: not the alert's own payload, not a file in the workspace.
		live := isCited && c.Status == "success" && !playbookNonDataTools[c.Tool] && !workspaceFileRead(c.Params)
		picked = append(picked, ranked{i, fc, live})
		if live {
			liveEvidence = true
		}
	}
	if f.Source != events.FoldSourceChat && !liveEvidence {
		return it, "no_evidence: the report cites no data call of its own", nil
	}
	// Keep cited calls, then failed ones, then the rest, up to the cap; give them to the writer in run order.
	sort.SliceStable(picked, func(a, b int) bool {
		rank := func(r ranked) int {
			switch {
			case r.call.Cited:
				return 0
			case r.call.Status != "success":
				return 1
			}
			return 2
		}
		return rank(picked[a]) < rank(picked[b])
	})
	if len(picked) > playbookMaxCallsPerItem {
		picked = picked[:playbookMaxCallsPerItem]
	}
	sort.SliceStable(picked, func(a, b int) bool { return picked[a].order < picked[b].order })
	for _, p := range picked {
		it.Calls = append(it.Calls, p.call)
		it.AllCalls[callKey(p.call.Id)] = true
		if p.live {
			it.OwnCalls[callKey(p.call.Id)] = true
		}
	}
	return it, "", nil
}

// partialPrivateKey is a private key whose end was cut off by a length limit, which RedactSecrets cannot recognise.
var partialPrivateKey = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*`)

// redactCallText redacts secrets in a call's stored text before it is cut to the writer's length.
func redactCallText(s string) string {
	return partialPrivateKey.ReplaceAllString(egressfilter.RedactSecrets(s), "[REDACTED PRIVATE KEY]")
}

// playbookLabels is the event's labels as the writer is given them: string values cut short, the whole capped.
func playbookLabels(raw string) map[string]any {
	var labels map[string]any
	if err := json.Unmarshal([]byte(raw), &labels); err != nil {
		return nil
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]any{}
	used := 0
	for _, k := range keys {
		v := labels[k]
		s, isString := v.(string)
		if !isString {
			b, _ := json.Marshal(v)
			s = string(b)
		}
		s = truncateRunesTo(egressfilter.RedactSecrets(s), playbookLabelValueMaxChars)
		if used+len(k)+len(s) > playbookLabelsChars {
			break
		}
		out[k] = s
		used += len(k) + len(s)
	}
	return out
}
