# Data backfills

A backfill rewrites rows that already exist. Use a plain SQL migration when the change needs no application code and fits in one transaction. Otherwise write a background backfill in the service that owns the logic, and record its progress in `data_backfill_runs`. Examples: the rule is Go code (redaction, encryption), or the table is too large for one transaction (Atlas runs each migration file in one, see [CLAUDE.md](../CLAUDE.md#database-migrations--rpc-actions)).

Reference implementation: `collector-server/cloud-collector/account/meta_redaction_backfill.go` (`runBackfillPhase`, `sqlMetaBackfillStore`).

## The recipe

1. **Run it in the service, not by hand.** Start it in a background goroutine at boot, or as a leader job where the service has one (`common.NewLeaderIntervalJob` in llm-server). The reference runs on every replica; steps 3 and 5 keep that correct. On-prem installs then get it on upgrade with no operator step. Operator-run endpoints and one-off k8s Jobs don't reach them.
2. **Reuse the live write path's function.** Call the same redaction/encryption the service uses for new rows. Don't copy the rules.
3. **Record progress in `data_backfill_runs`** (created by V1053; `name` primary key, `last_id`, `completed_at`, `updated_at`; V1119 added `stats`).
   - `name` is `<what>_v<N>`, e.g. `cloud_meta_redaction_v1`. One row per pass; a backfill over several tables has one pass per table.
   - Save `last_id` (the keyset cursor, the primary key as text) after every batch. A restart or a new leader resumes from it.
   - Set `completed_at` when a batch comes back empty. A pass with `completed_at` set is skipped on every later boot: one primary-key lookup, no scan.
   - Upsert with `last_id = greatest(old, new)` and `completed_at = coalesce(old, new)`, so two replicas racing never move the cursor back or clear a finished pass.
   - `last_id` is `text`, so `greatest()` compares as text. That matches the paging order for uuid keys, which are fixed-width lowercase hex. For integer keys it does not ('9' > '10'): zero-pad the cursor, or cast both sides in `greatest()`.
4. **Small batches, short statements.** Keyset pagination (`WHERE id > $cursor ORDER BY id LIMIT 200`), a short pause between batches, and one autocommit `UPDATE` per changed row. No long transaction, no table lock. Check the batch query with `EXPLAIN` on dev: it must walk the primary key (`Index Scan`). Selecting `id::text` without an alias names an output column `id`, so `ORDER BY id` sorts by that text and turns every batch into a full scan and sort.
5. **Never overwrite a newer write.** Guard each update with the value you read: `UPDATE … SET col = $new WHERE id = $id AND col = $old`. A row the app changed in between is left alone.
6. **Make it idempotent.** Processing a row twice must give the same result, so a lost or reset cursor only costs a re-read.
7. **Wait for the schema.** The table may be created by an api-server migration that deploys after your service. Retry with backoff instead of failing (`RunMetaRedactionBackfill`).
8. **Log counts, never values.** One line per pass when it finishes, with rows read and rows changed. Save the same counts in `stats` (JSON), so support can read them on installs whose logs we can't see.
9. **Destructive rewrite? Ship a dry run first** (example: `llm/llm-server/historyscrub`). Add a mode setting (`off` / `dry_run` / `apply`). A dry run records its progress under `<name>_dryrun`, so it never marks the real pass done.

## Operating it

- **Status:** `SELECT name, last_id, completed_at, updated_at FROM data_backfill_runs ORDER BY updated_at DESC;`. A pass with no `completed_at` is still running or stuck; `updated_at` shows when it last moved.
- **Run it again** (e.g. after the rules change): bump the version in the name (`_v2`). Don't edit or delete rows by hand on shared environments.
- **What one pass misses:** a pass reads each row once, in key order. A row written badly after the cursor passed it (by a pod still on the old code during a rolling deploy), a row the app rewrote between read and update, or a row the backfill held back because the app may still use it, is fixed only by a later version of the pass. Ship the write-path fix in an earlier release than the backfill that relies on it.
- **Remove the code** only once every install has run it: every environment we run, including single-tenant deployments, shows `completed_at`, and the oldest version on-prem installs upgrade from is newer than the release that added it. A completed pass costs one lookup per boot, so leaving it in is cheap. Removing it early means a late upgrader is never fixed. Open the removal issue when the backfill ships, with that condition rather than a date. Keep the table rows; they are the record that it ran.

## Other shapes already in the repo

- **Stateless pass on every boot** (`api-server/services/integrations/core/secret_backfill.go`): fine when a full scan is cheap (a few thousand config rows). Needs no progress row.
- **Leader job that finds pending rows by a partial index** (`llm/llm-server/budget/account_backfill.go`, V993): fits when "still to do" is a column predicate (`col IS NULL`) and old pods keep writing such rows during a rollout. The index replaces the cursor.
