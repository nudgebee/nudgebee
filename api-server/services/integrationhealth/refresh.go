package integrationhealth

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// refreshInterval is how often the queue is drained, so an agent change shows in
// integrations.health within about this long.
const refreshInterval = 15 * time.Second

// refreshBatch caps the accounts one tick recomputes.
const refreshBatch = 200

// RunRefreshLoop drains the refresh queue every refreshInterval until ctx is
// done. It runs on every background-jobs pod: an account is recomputed under a
// transaction-scoped advisory lock, so two pods never work on the same account
// at once and a pod that finds it taken leaves it for the next tick.
func RunRefreshLoop(ctx context.Context, db *sqlx.DB) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	slog.Info("integration health: refresh loop started", "interval", refreshInterval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := RefreshQueued(ctx, db, refreshBatch); err != nil {
				slog.Warn("integration health: refresh failed", "refreshed", n, "error", err)
			} else if n > 0 {
				slog.Debug("integration health: refreshed accounts", "count", n)
			}
		}
	}
}

type queued struct {
	AccountId string    `db:"account_id"`
	QueuedAt  time.Time `db:"queued_at"`
}

// RefreshQueued recomputes up to limit queued accounts, oldest first, and
// returns how many it finished. One account's failure does not stop the rest;
// it stays queued and the first error is returned.
func RefreshQueued(ctx context.Context, db *sqlx.DB, limit int) (int, error) {
	var rows []queued
	if err := db.SelectContext(ctx, &rows, `
		SELECT cloud_account_id::text AS account_id, queued_at
		FROM integration_health_refresh_queue
		ORDER BY queued_at
		LIMIT $1`, limit); err != nil {
		return 0, fmt.Errorf("read queue: %w", err)
	}
	done := 0
	var firstErr error
	for _, q := range rows {
		if ctx.Err() != nil {
			break
		}
		if err := refreshAccount(ctx, db, q, time.Now()); err != nil {
			slog.Warn("integration health: account refresh failed", "account_id", q.AccountId, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		done++
	}
	return done, firstErr
}

type agentRow struct {
	Type             sql.NullString `db:"type"`
	Status           sql.NullString `db:"status"`
	LastConnectedAt  *time.Time     `db:"last_connected_at"`
	ConnectionStatus []byte         `db:"connection_status"`
}

type integrationRow struct {
	Id             string         `db:"id"`
	Type           string         `db:"type"`
	Name           string         `db:"name"`
	Source         sql.NullString `db:"source"`
	ConnectionMode sql.NullString `db:"connection_mode"`
	DatasourceKey  sql.NullString `db:"datasource_key"`
	Previous       []byte         `db:"previous"`
}

// agentKeys is every connection_status key Derive reads, so the account's agent
// rows are read without their (large) unrelated keys.
var agentKeys = []string{
	providerStatusKey, agentHealthCheckedAtKey, agentLogsProviderKey, agentPrometheusURLKey,
	agentClickhouseLogsTableKey, agentDatasourcesKey,
	"prometheusConnection", "logsConnection", "clickhouseLogsConnection",
}

// refreshAccount recomputes the agent-derived entry of every enabled, non-MCP
// integration linked to one account, then removes the account from the queue
// unless it was queued again meanwhile.
func refreshAccount(ctx context.Context, db *sqlx.DB, q queued, now time.Time) (err error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var locked bool
	if err = tx.GetContext(ctx, &locked,
		`SELECT pg_try_advisory_xact_lock(hashtextextended('integration_health:' || $1, 0))`, q.AccountId); err != nil {
		return fmt.Errorf("lock: %w", err)
	}
	if !locked {
		// Another pod is on it.
		return tx.Rollback()
	}

	var agentRows []agentRow
	if err = tx.SelectContext(ctx, &agentRows, `
		SELECT a.type, a.status, a.last_connected_at,
		       COALESCE((SELECT jsonb_object_agg(k, a.connection_status -> k)
		                 FROM unnest($2::text[]) AS k WHERE a.connection_status ? k), '{}'::jsonb) AS connection_status
		FROM agent a WHERE a.cloud_account_id = $1::uuid`, q.AccountId, pq.Array(agentKeys)); err != nil {
		return fmt.Errorf("read agents: %w", err)
	}
	agents := make([]Agent, 0, len(agentRows))
	for _, r := range agentRows {
		a := Agent{Type: r.Type.String, Status: r.Status.String, LastConnectedAt: r.LastConnectedAt}
		if err = json.Unmarshal(r.ConnectionStatus, &a.ConnectionStatus); err != nil {
			return fmt.Errorf("decode connection_status: %w", err)
		}
		agents = append(agents, a)
	}

	// In id order: the loop below updates these rows inside this transaction, and
	// another pod may be refreshing another account that shares some of them (the
	// advisory lock is per account). Taking the row locks in one order everywhere
	// is what stops the two from deadlocking (#44880).
	var integrations []integrationRow
	if err = tx.SelectContext(ctx, &integrations, `
		SELECT i.id::text AS id, i.type, i.name, i.source::text AS source,
		       (SELECT v.value FROM integration_config_values v
		         WHERE v.integration_id = i.id AND v.name = 'connection_mode' LIMIT 1) AS connection_mode,
		       (SELECT v.value FROM integration_config_values v
		         WHERE v.integration_id = i.id AND v.name = 'datasource_key' LIMIT 1) AS datasource_key,
		       i.health -> $2::text AS previous
		FROM integrations i
		WHERE i.type <> 'mcp' AND i.status = 'enabled'
		  AND i.id IN (SELECT ica.integration_id FROM integrations_cloud_accounts ica
		               WHERE ica.cloud_account_id = $1::uuid)
		ORDER BY i.id`, q.AccountId, q.AccountId); err != nil {
		return fmt.Errorf("read integrations: %w", err)
	}

	for _, r := range integrations {
		var previous *Entry
		if len(r.Previous) > 0 {
			previous = &Entry{}
			if json.Unmarshal(r.Previous, previous) != nil {
				previous = nil
			}
		}
		next := Derive(Integration{
			Id: r.Id, Type: r.Type, Name: r.Name, Source: r.Source.String,
			ConnectionMode: r.ConnectionMode.String, DatasourceKey: r.DatasourceKey.String,
		}, agents, previous, now)
		if err = writeEntry(ctx, tx, r.Id, q.AccountId, previous, next); err != nil {
			return fmt.Errorf("write %s: %w", r.Id, err)
		}
	}

	if _, err = tx.ExecContext(ctx, `
		DELETE FROM integration_health_refresh_queue
		WHERE cloud_account_id = $1::uuid AND queued_at = $2`, q.AccountId, q.QueuedAt); err != nil {
		return fmt.Errorf("dequeue: %w", err)
	}
	return tx.Commit()
}

// writeEntry stores next under the account's key. A nil next removes the
// account's entry only if this package wrote it, so an MCP or Test Connection
// result is kept. The change is one jsonb operation, so it cannot lose another
// writer's entry for a different account.
func writeEntry(ctx context.Context, tx *sqlx.Tx, integrationId, accountId string, previous, next *Entry) error {
	switch {
	case next == nil && (previous == nil || !OwnsSource(previous.Source)):
		return nil
	case next != nil && previous != nil && reflect.DeepEqual(*previous, *next):
		return nil
	case next == nil:
		_, err := tx.ExecContext(ctx, `
			UPDATE integrations
			SET health = NULLIF(health - $2::text, '{}'::jsonb)
			WHERE id = $1::uuid AND health -> $2::text ->> 'source' = ANY($3::text[])`,
			integrationId, accountId, pq.Array(ownedSources))
		return err
	default:
		encoded, err := json.Marshal(next)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE integrations
			SET health = COALESCE(health, '{}'::jsonb) || jsonb_build_object($2::text, $3::jsonb)
			WHERE id = $1::uuid AND status = 'enabled'`,
			integrationId, accountId, string(encoded))
		return err
	}
}

var ownedSources = []string{SourceAgent, SourceDatasource, SourceProviderCheck}
