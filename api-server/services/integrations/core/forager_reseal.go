package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/relay"
)

// Sealed credentials are bound to one forager key. A forager reinstalled
// with an empty data dir generates a new key and refuses the old blobs
// (key_mismatch), so something must seal again to the key it reports now.
// Relay-server cannot (it never holds the plaintext), so this loop does it on
// the background-jobs pods: it compares each account's sealed key with the
// key the relay recorded for the account's live forager, seals again where
// they differ, and pushes the account's datasource list.

// foragerResealInterval is how often every sealed integration is checked.
// A config push the forager refuses with key_mismatch asks for an earlier
// check of that account (RequestForagerReseal).
const foragerResealInterval = 5 * time.Minute

var foragerResealRequests = make(chan string, 64)

func init() {
	relay.OnForagerSealRejected = RequestForagerReseal
}

// RequestForagerReseal asks this process's reseal loop to check accountID
// now. Non-blocking; on a pod that does not run the loop it is a no-op and
// the next periodic check on a background-jobs pod covers the account.
func RequestForagerReseal(accountID string) {
	if !foragerSealingEnabled() {
		return // v1: nothing is sealed to a forager key
	}
	select {
	case foragerResealRequests <- accountID:
	default:
	}
}

// RunForagerResealLoop runs until ctx ends. Background-jobs pods only.
func RunForagerResealLoop(ctx context.Context) {
	if !foragerSealingEnabled() {
		return // v1: nothing is sealed to a forager key
	}
	ticker := time.NewTicker(foragerResealInterval)
	defer ticker.Stop()
	check := func(accountID string) {
		if err := ResealForagerDatasources(ctx, accountID); err != nil && ctx.Err() == nil {
			slog.Error("integrations: forager reseal check failed", "account_id", accountID, "error", err)
		}
	}
	check("")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check("")
		case acc := <-foragerResealRequests:
			check(acc)
		}
	}
}

// sealedIntegrationRow is one integration carrying a forager_datasource value.
type sealedIntegrationRow struct {
	ID     string `db:"id"`
	Type   string `db:"type"`
	Value  string `db:"value"`
	Linked string `db:"linked"` // comma-separated linked account ids
}

// ResealForagerDatasources seals again every forager-auth integration whose
// sealed credentials no longer match its accounts' live foragers, and drops
// entries for accounts no longer linked. onlyAccount limits the check to
// integrations linked to that account ("" checks all). An account whose
// forager is not ready right now keeps its current entry: an offline forager
// is not a reason to throw away what it can still open when it returns.
func ResealForagerDatasources(ctx context.Context, onlyAccount string) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("integrations: database manager: %w", err)
	}
	// One query: each sealed integration with its linked accounts, limited to
	// those linked to onlyAccount when one is given.
	var rows []sealedIntegrationRow
	if err := dbms.Db.SelectContext(ctx, &rows, `
		SELECT i.id::text AS id, i.type::text AS type, icv.value,
		       COALESCE(string_agg(ica.cloud_account_id::text, ',' ORDER BY ica.cloud_account_id::text), '') AS linked
		FROM integrations i
		JOIN integration_config_values icv ON icv.integration_id = i.id AND icv.name = $1
		LEFT JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
		WHERE i.status = 'enabled'
		  AND ($2 = '' OR EXISTS (
		        SELECT 1 FROM integrations_cloud_accounts x
		        WHERE x.integration_id = i.id AND x.cloud_account_id::text = $2))
		GROUP BY i.id, i.type, icv.value
	`, ForagerDatasourceConfigName, onlyAccount); err != nil {
		return fmt.Errorf("integrations: list sealed integrations: %w", err)
	}

	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var linked []string
		if row.Linked != "" {
			linked = strings.Split(row.Linked, ",")
		}
		if err := resealOne(ctx, row, linked); err != nil {
			slog.Error("integrations: reseal failed", "integration_id", row.ID, "error", err)
		}
	}
	return nil
}

// resealPlan is what one integration needs: the accounts to seal for and
// their foragers, the entries to keep as they are, and whether anything
// changed at all.
type resealPlan struct {
	targets map[string]foragerAgent
	keep    map[string]foragerSealedCreds
	changed bool
}

// planReseal compares the stored entries with the live foragers.
func planReseal(current foragerDatasourceValue, linked []string, forager func(string) (foragerAgent, error)) resealPlan {
	plan := resealPlan{targets: map[string]foragerAgent{}, keep: map[string]foragerSealedCreds{}}
	for acc := range current.Accounts {
		if !slices.Contains(linked, acc) {
			plan.changed = true // unlinked: dropped
		}
	}
	for _, acc := range linked {
		cur, have := current.Accounts[acc]
		agent, err := forager(acc)
		if err != nil {
			if have {
				plan.keep[acc] = cur
			}
			continue
		}
		if have && cur.KeyID == agent.EncKeyID && cur.AgentID == agent.AgentID {
			plan.keep[acc] = cur
			continue
		}
		plan.targets[acc] = agent
		plan.changed = true
	}
	return plan
}

func resealOne(ctx context.Context, row sealedIntegrationRow, linked []string) error {
	current, err := parseForagerDatasource(row.Value)
	if err != nil {
		current = foragerDatasourceValue{Accounts: map[string]foragerSealedCreds{}}
	}
	plan := planReseal(current, linked, foragerForAccount)
	if !plan.changed {
		return nil
	}

	values, err := loadDecryptedConfigValues(ctx, row.ID)
	if err != nil {
		return err
	}
	sealed, err := buildSealedDatasource(row.Type, row.ID, values, plan.targets, plan.keep)
	if err != nil {
		return err
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("integrations: database manager: %w", err)
	}
	// Compare-and-swap on the value read above: a save that committed in the
	// meantime sealed fresher credentials, and must not be overwritten with a
	// blob built from the values this pass read. The next pass re-checks.
	res, err := dbms.Db.ExecContext(ctx, `
		UPDATE integration_config_values SET value = $1, updated_at = NOW()
		WHERE integration_id = $2::uuid AND name = $3 AND value = $4
	`, sealed, row.ID, ForagerDatasourceConfigName, row.Value)
	if err != nil {
		return fmt.Errorf("integrations: store resealed datasource: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		slog.Info("integrations: sealed datasource changed during reseal; left for the next pass", "integration_id", row.ID)
		return nil
	}

	accounts := make([]string, 0, len(plan.targets))
	for acc := range plan.targets {
		accounts = append(accounts, acc)
	}
	slices.Sort(accounts)
	slog.Info("integrations: resealed forager credentials", "integration_id", row.ID, "type", row.Type, "accounts", strings.Join(accounts, ","))
	for _, acc := range accounts {
		TriggerProxyConfigPush(acc)
	}
	return nil
}

// loadDecryptedConfigValues reads an integration's config values with
// secrets decrypted. Background jobs only: it is not tenant-scoped.
func loadDecryptedConfigValues(ctx context.Context, integrationID string) ([]IntegrationConfigValue, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("integrations: database manager: %w", err)
	}
	var rows []IntegrationConfigValue
	if err := dbms.Db.SelectContext(ctx, &rows, `
		SELECT name::text AS name, value::text AS value, is_encrypted
		FROM integration_config_values WHERE integration_id = $1::uuid
	`, integrationID); err != nil {
		return nil, fmt.Errorf("integrations: read config values of %s: %w", integrationID, err)
	}
	return DecryptConfigValues(rows)
}

// buildSealedDatasource seals creds for every target account, keeps the
// given entries as they are, and returns the stored value.
func buildSealedDatasource(integrationType, integrationID string, values []IntegrationConfigValue, targets map[string]foragerAgent, keep map[string]foragerSealedCreds) (string, error) {
	entry, ok := foragerAuthTypes[strings.ToLower(integrationType)]
	if !ok {
		return "", fmt.Errorf("integrations: %s is not a forager-auth type", integrationType)
	}
	config, creds, err := buildForagerConfig(integrationType, entry, configValueMap(values))
	if err != nil {
		return "", err
	}
	host := foragerHost(config)
	out := foragerDatasourceValue{Config: config, Accounts: make(map[string]foragerSealedCreds, len(targets)+len(keep))}
	for acc, cur := range keep {
		out.Accounts[acc] = cur
	}
	for acc, agent := range targets {
		blob, keyID, err := sealForForager(agent.EncPublicKey, integrationID, host, creds)
		if err != nil {
			return "", fmt.Errorf("proxy agent for account %s: %w", acc, err)
		}
		out.Accounts[acc] = foragerSealedCreds{Blob: blob, KeyID: keyID, AgentID: agent.AgentID}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("integrations: marshal forager datasource: %w", err)
	}
	return string(raw), nil
}
