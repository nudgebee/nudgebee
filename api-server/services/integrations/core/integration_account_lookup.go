package core

import (
	"database/sql"
	"errors"
	"fmt"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
)

// ListLinkedCloudAccountIDs returns the cloud_account_ids linked to an
// integration identified by tenant + type + config name (and, when non-empty,
// source). Used by hooks that must capture which accounts are affected by an
// integration mutation — e.g. cache invalidation triggers that need the
// account list before a delete cascades the junction rows.
//
// An empty source skips the source filter, matching the fall-through behavior
// of DeleteIntegrationConfig and UpdateIntegrationConfigStatus when no source
// is supplied.
func ListLinkedCloudAccountIDs(
	ctx *security.RequestContext,
	integrationType string,
	integrationConfigName string,
	source string,
) ([]string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("ListLinkedCloudAccountIDs: failed to get database manager: %w", err)
	}

	tenantId := ctx.GetSecurityContext().GetTenantId()

	var rows *sqlx.Rows
	if source != "" {
		rows, err = dbms.Db.Queryx(`
			SELECT ica.cloud_account_id::text
			FROM integrations i
			JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
			WHERE i.tenant_id = $1
			  AND lower(i.type) = lower($2)
			  AND lower(i.name) = lower($3)
			  AND lower(i.source) = lower($4)
		`, tenantId, integrationType, integrationConfigName, source)
	} else {
		rows, err = dbms.Db.Queryx(`
			SELECT ica.cloud_account_id::text
			FROM integrations i
			JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
			WHERE i.tenant_id = $1
			  AND lower(i.type) = lower($2)
			  AND lower(i.name) = lower($3)
		`, tenantId, integrationType, integrationConfigName)
	}
	if err != nil {
		return nil, fmt.Errorf("ListLinkedCloudAccountIDs: query failed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, fmt.Errorf("ListLinkedCloudAccountIDs: scan failed: %w", scanErr)
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("ListLinkedCloudAccountIDs: row iteration failed: %w", rerr)
	}
	return ids, nil
}

// ListLinkedCloudAccountIDsByIntegrationID returns the cloud_account_ids linked to
// one integration, identified by id rather than by type + name.
//
// CreateIntegrationConfig doubles as the update path and unlinks every account
// absent from the caller's accountIds, so a cache-invalidation trigger has to know
// the pre-save link set — and it has to look it up by id, because the same call can
// rename the integration, which would make a name-based lookup (ListLinkedCloudAccountIDs)
// miss. Still scoped by tenant so an id from another tenant resolves to nothing.
//
// An empty integrationId returns no ids and no error: that is the create case, where
// nothing was linked yet.
func ListLinkedCloudAccountIDsByIntegrationID(
	ctx *security.RequestContext,
	integrationId string,
) ([]string, error) {
	if integrationId == "" {
		return nil, nil
	}
	tenantId := ctx.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return nil, fmt.Errorf("ListLinkedCloudAccountIDsByIntegrationID: tenantId is empty")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("ListLinkedCloudAccountIDsByIntegrationID: failed to get database manager: %w", err)
	}

	rows, err := dbms.Db.Queryx(`
		SELECT ica.cloud_account_id::text
		FROM integrations i
		JOIN integrations_cloud_accounts ica ON ica.integration_id = i.id
		WHERE i.tenant_id = $1
		  AND i.id = $2
		`, tenantId, integrationId)
	if err != nil {
		return nil, fmt.Errorf("ListLinkedCloudAccountIDsByIntegrationID: query failed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, fmt.Errorf("ListLinkedCloudAccountIDsByIntegrationID: scan failed: %w", scanErr)
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("ListLinkedCloudAccountIDsByIntegrationID: row iteration failed: %w", rerr)
	}
	return ids, nil
}

// GetIntegrationTypeByID returns the stored type of the caller's tenant's
// integration with that id, or "" when there is no such integration. Used to
// authorize a write by what an integration IS rather than by the type the
// request claims: CreateIntegrationConfig updates by id without comparing the
// stored type to the one in the request.
func GetIntegrationTypeByID(ctx *security.RequestContext, integrationId string) (string, error) {
	if integrationId == "" {
		return "", nil
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", fmt.Errorf("GetIntegrationTypeByID: failed to get database manager: %w", err)
	}

	var types []string
	if err := dbms.Db.Select(&types, `
		SELECT type
		FROM integrations
		WHERE tenant_id = $1
		  AND id = $2
	`, ctx.GetSecurityContext().GetTenantId(), integrationId); err != nil {
		return "", fmt.Errorf("GetIntegrationTypeByID: query failed: %w", err)
	}
	if len(types) == 0 {
		return "", nil
	}
	return types[0], nil
}

// integrationNameByID returns the stored name of the caller's tenant's integration
// with that id, or "" when there is no such integration.
func integrationNameByID(ctx *security.RequestContext, integrationId string) (string, error) {
	if integrationId == "" {
		return "", nil
	}
	if ctx == nil || ctx.GetSecurityContext() == nil {
		return "", errors.New("integrationNameByID: missing security context")
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", fmt.Errorf("integrationNameByID: failed to get database manager: %w", err)
	}

	var names []string
	if err := dbms.Db.Select(&names, `
		SELECT name
		FROM integrations
		WHERE tenant_id = $1
		  AND id = $2
	`, ctx.GetSecurityContext().GetTenantId(), integrationId); err != nil {
		return "", fmt.Errorf("integrationNameByID: query failed: %w", err)
	}
	if len(names) == 0 {
		return "", nil
	}
	return names[0], nil
}

// GetAccountDefaultFlag reads the current value of one of the
// default_*_provider flags for one account's link to an integration — false
// if unlinked or unset. Read-side mirror of writeAccountDefault's own lookup
// (account_default.go).
func GetAccountDefaultFlag(ctx *security.RequestContext, integrationId, accountId, name string) (bool, error) {
	var column string
	switch name {
	case DefaultLogProvider:
		column = "default_log_provider"
	case DefaultTraceProvider:
		column = "default_traces_provider"
	case DefaultMetricsProvider:
		column = "default_metrics_provider"
	default:
		return false, fmt.Errorf("GetAccountDefaultFlag: unknown default-provider flag %q", name)
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, fmt.Errorf("GetAccountDefaultFlag: failed to get database manager: %w", err)
	}
	var on bool
	err = dbms.Db.QueryRowx(fmt.Sprintf(`
		SELECT %s FROM integrations_cloud_accounts
		WHERE integration_id = $1 AND cloud_account_id = $2 AND tenant_id = $3 AND link_role = 'own'`,
		column),
		integrationId, accountId, ctx.GetSecurityContext().GetTenantId(),
	).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("GetAccountDefaultFlag: query failed: %w", err)
	}
	return on, nil
}

// GetIntegrationIdByConfig returns the id of the caller's tenant's integration
// identified by type + config name + source, or "" when there is no such
// integration. The reverse of GetIntegrationTypeByID: used to authorize a
// write that identifies the row by (type, name, source) — as
// integrations_delete_config and integrations_update_status do — against an
// integration-scoped grant, which is keyed by id. An empty source defaults to
// "user", the same default DeleteIntegrationConfig and
// UpdateIntegrationConfigStatus apply, so this authz lookup can never resolve
// a different row than the handler it is checking goes on to act on.
func GetIntegrationIdByConfig(ctx *security.RequestContext, integrationType string, integrationConfigName string, source string) (string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", fmt.Errorf("GetIntegrationIdByConfig: failed to get database manager: %w", err)
	}

	tenantId := ctx.GetSecurityContext().GetTenantId()

	if source == "" {
		source = "user"
	}
	var ids []string
	err = dbms.Db.Select(&ids, `
		SELECT id::text
		FROM integrations
		WHERE tenant_id = $1
		  AND lower(type) = lower($2)
		  AND lower(name) = lower($3)
		  AND lower(source) = lower($4)
	`, tenantId, integrationType, integrationConfigName, source)
	if err != nil {
		return "", fmt.Errorf("GetIntegrationIdByConfig: query failed: %w", err)
	}
	if len(ids) == 0 {
		return "", nil
	}
	if len(ids) > 1 {
		// Two rows can differ only by case (the constraint is case-sensitive).
		return "", fmt.Errorf("GetIntegrationIdByConfig: ambiguous match for type=%s name=%s source=%s", integrationType, integrationConfigName, source)
	}
	return ids[0], nil
}
