package core

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/lib/pq"
)

// defaultWriter is the part of a transaction writeAccountDefault needs.
type defaultWriter interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// writeAccountDefault sets or clears the default column on an account's link to
// an integration, from a save in the Integrations UI. column comes from the
// caller's allowlist of default_*_provider columns.
//
// Turning a default on also marks the link in user_set_defaults, which tells the
// k8s collector's heartbeat to leave it alone (without the mark, a default the
// user put on an agent-created integration, such as the ClickHouse row traces
// created, was taken back by the next heartbeat of the agent's own provider).
// Only a link that already existed with the column off is marked: a value the
// request re-sends as already on, or a link the request creates, records no
// choice by the user. Every clear of the column also clears its mark.
func writeAccountDefault(tx defaultWriter, tenantId, integrationId, accountId, column string, on bool) error {
	// column is interpolated into the SQL below, so refuse anything else here
	// too, not only at the caller.
	switch column {
	case "default_log_provider", "default_traces_provider", "default_metrics_provider", "default_llm_provider":
	default:
		return fmt.Errorf("invalid default provider column: %q", column)
	}
	if !on {
		if _, err := tx.Exec(fmt.Sprintf(`
			UPDATE integrations_cloud_accounts
			SET %s = false, user_set_defaults = array_remove(user_set_defaults, $3)
			WHERE integration_id = $1 AND cloud_account_id = $2`,
			column),
			integrationId, accountId, column,
		); err != nil {
			return fmt.Errorf("failed to update %s=false: %w", column, err)
		}
		return nil
	}

	// The LLM default has its own tenant-level handling and no heartbeat
	// claims it, so there is nothing for a mark to protect.
	markable := column != "default_llm_provider"
	var wasOn bool
	linked := false
	if markable {
		linked = true
		err := tx.QueryRow(fmt.Sprintf(`
			SELECT %s FROM integrations_cloud_accounts
			WHERE integration_id = $1 AND cloud_account_id = $2 AND tenant_id = $3 AND link_role = 'own'`,
			column),
			integrationId, accountId, tenantId,
		).Scan(&wasOn)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			linked = false
		case err != nil:
			return fmt.Errorf("failed to read %s: %w", column, err)
		}
	}

	if _, err := tx.Exec(fmt.Sprintf(`
		INSERT INTO integrations_cloud_accounts (
			integration_id, cloud_account_id, tenant_id, link_role, %s
		)
		VALUES ($1,$2,$3,'own',true)
		ON CONFLICT (integration_id, cloud_account_id, tenant_id, link_role)
		DO UPDATE SET %s=EXCLUDED.%s`,
		column, column, column),
		integrationId, accountId, tenantId,
	); err != nil {
		return fmt.Errorf("failed to upsert %s=true: %w", column, err)
	}

	if linked && !wasOn {
		if _, err := tx.Exec(`
			UPDATE integrations_cloud_accounts
			SET user_set_defaults = array_append(array_remove(user_set_defaults, $4), $4)
			WHERE integration_id = $1 AND cloud_account_id = $2 AND tenant_id = $3 AND link_role = 'own'`,
			integrationId, accountId, tenantId, column,
		); err != nil {
			return fmt.Errorf("failed to mark %s as user-set: %w", column, err)
		}
	}

	// One default per account: the others lose it, and with it any mark.
	if _, err := tx.Exec(fmt.Sprintf(`
		UPDATE integrations_cloud_accounts
		SET %s = false, user_set_defaults = array_remove(user_set_defaults, $3)
		WHERE cloud_account_id = $1 AND integration_id != $2`,
		column),
		accountId, integrationId, column,
	); err != nil {
		return fmt.Errorf("failed to reset others for %s: %w", column, err)
	}
	return nil
}

// defaultAccountTypes limits a default_*_provider flag of an integration type to
// accounts of the listed cloud_accounts.account_type. A user integration's
// checkbox writes one value to every linked account, and writeAccountDefault
// clears every other integration's flag on each account it sets: without this,
// ticking Site24x7's metrics box would wipe a linked Kubernetes cluster's own
// chosen provider, and unticking would not restore it.
var defaultAccountTypes = map[string]map[string][]string{
	// Site24x7 answers server monitors only (docs/site24x7-integration-spec.md, PR 3).
	"site24x7": {"default_metrics_provider": {"vm"}, "default_log_provider": {"vm"}},
}

// accountTypeReader is the part of a transaction restrictDefaultAccounts needs.
type accountTypeReader interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// restrictDefaultAccounts removes from values the accounts integrationType may not
// set column on. Their links, and other integrations' flags on them, are left as
// they are.
func restrictDefaultAccounts(tx accountTypeReader, integrationType, column string, values map[string]string) error {
	allowed := defaultAccountTypes[integrationType][column]
	if len(allowed) == 0 || len(values) == 0 {
		return nil
	}
	ids := make([]string, 0, len(values))
	for id := range values {
		ids = append(ids, id)
	}
	rows, err := tx.Query(`SELECT id::text, COALESCE(account_type, '') FROM cloud_accounts WHERE id::text = ANY($1)`, pq.Array(ids))
	if err != nil {
		return fmt.Errorf("failed to read account types for %s: %w", column, err)
	}
	defer func() { _ = rows.Close() }()
	ok := map[string]bool{}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			return fmt.Errorf("failed to read account types for %s: %w", column, err)
		}
		ok[id] = slices.Contains(allowed, kind)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("failed to read account types for %s: %w", column, err)
	}
	for id := range values {
		if !ok[id] {
			delete(values, id)
		}
	}
	return nil
}
