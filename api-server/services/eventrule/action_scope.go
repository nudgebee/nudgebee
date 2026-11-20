package eventrule

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/google/uuid"
)

// Action parameters that choose where an action runs. account_id replaces the
// event's account (kubectl, SSH, database, HTTP, cloud, logs/metrics/traces,
// ArgoCD, GitHub, …). datasource_id names an integration; the proxy actions run
// against the account it is linked to when no account_id is given.
const (
	actionParamAccountID    = "account_id"
	actionParamDatasourceID = "datasource_id"
)

var (
	errActionOutsideTenant  = errors.New("the action names an account or integration outside this organisation")
	errActionOutsideAccount = errors.New("the action names an account or integration other than the alert's that the rule does not give as a fixed value")
	// ErrActionScopeUnverified wraps a failed lookup: the action is refused,
	// but the cause is ours, not the caller's.
	ErrActionScopeUnverified = errors.New("unable to verify the action's account")
)

// cloud_accounts carries its tenant in the column "tenant"; integrations in "tenant_id".
const (
	accountInTenantSQL     = `SELECT EXISTS (SELECT 1 FROM cloud_accounts WHERE id = $1 AND tenant = $2)`
	accountsShareTenantSQL = `SELECT EXISTS (
		SELECT 1 FROM cloud_accounts e JOIN cloud_accounts o ON o.tenant = e.tenant
		WHERE e.id = $1 AND o.id = $2)`
	integrationInAccountTenantSQL = `SELECT EXISTS (
		SELECT 1 FROM integrations i JOIN cloud_accounts e ON e.tenant = i.tenant_id
		WHERE e.id = $1 AND i.id = $2)`
	integrationTenantAndAccountSQL = `SELECT i.tenant_id::text AS tenant_id,
		COALESCE((SELECT ica.cloud_account_id::text FROM integrations_cloud_accounts ica
		          WHERE ica.integration_id = i.id LIMIT 1), '') AS account_id
		FROM integrations i WHERE i.id = $1`
)

// accountsShareTenant reports whether otherAccountID belongs to the same tenant
// as eventAccountID. A package variable so tests can run without a database.
var accountsShareTenant = func(eventAccountID, otherAccountID string) (bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, err
	}
	var ok bool
	err = dbms.Db.Get(&ok, accountsShareTenantSQL, eventAccountID, otherAccountID)
	return ok, err
}

// accountInTenant reports whether accountID belongs to tenantID.
var accountInTenant = func(tenantID, accountID string) (bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, err
	}
	var ok bool
	err = dbms.Db.Get(&ok, accountInTenantSQL, accountID, tenantID)
	return ok, err
}

// integrationInAccountTenant reports whether integrationID belongs to the same
// tenant as eventAccountID.
var integrationInAccountTenant = func(eventAccountID, integrationID string) (bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, err
	}
	var ok bool
	err = dbms.Db.Get(&ok, integrationInAccountTenantSQL, eventAccountID, integrationID)
	return ok, err
}

// integrationTenantAndAccount returns an integration's tenant and the account
// the proxy actions would run it on (the same first linked account
// resolveAccountIDForIntegration picks). found is false for an unknown id.
var integrationTenantAndAccount = func(integrationID string) (tenantID, accountID string, found bool, err error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", "", false, err
	}
	var row struct {
		TenantID  string `db:"tenant_id"`
		AccountID string `db:"account_id"`
	}
	err = dbms.Db.Get(&row, integrationTenantAndAccountSQL, integrationID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return row.TenantID, row.AccountID, true, nil
}

// paramValues returns the trimmed, non-blank values of every parameter whose
// name matches key ignoring case. Actions decode their params with
// mapstructure, which matches field names case-insensitively, so `Account_ID`
// sets AccountId just as `account_id` does. A non-string value is an error.
func paramValues(params map[string]any, key string) ([]string, error) {
	var values []string
	for name, v := range params {
		if !strings.EqualFold(name, key) || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s must be a string", key)
		}
		if s = strings.TrimSpace(s); s != "" {
			values = append(values, s)
		}
	}
	return values, nil
}

// checkActionScope runs just before an action executes, on its rendered
// parameters. stored is the same step's params as saved in the rule, before
// rendering.
//
// The action may name another account, or a UUID integration linked to another
// account, only if the rule names that value as written under the same key: the
// save-time check (checkActionParamAccess) has then verified the author's access
// to it, and rules saved before that check can only reach what their params
// spell out. A value produced by a template — from alert labels, annotations or
// earlier outputs — must be the event's own account. Whatever is named must
// also belong to the tenant of the event's account: the relay calls that
// follow carry no tenant, so nothing downstream would stop a rule from
// reaching another organisation.
func checkActionScope(eventAccountID string, stored, params map[string]any) error {
	accounts, err := paramValues(params, actionParamAccountID)
	if err != nil {
		return err
	}
	for _, account := range accounts {
		if strings.EqualFold(account, eventAccountID) {
			continue
		}
		if _, perr := uuid.Parse(account); perr != nil {
			return errActionOutsideTenant
		}
		if !namedInStoredParams(stored, actionParamAccountID, account) {
			return errActionOutsideAccount
		}
		ok, err := accountsShareTenant(eventAccountID, account)
		if err != nil {
			return fmt.Errorf("%w: checking the action's account: %w", ErrActionScopeUnverified, err)
		}
		if !ok {
			return errActionOutsideTenant
		}
	}

	datasources, err := paramValues(params, actionParamDatasourceID)
	if err != nil {
		return err
	}
	for _, datasource := range datasources {
		// A non-UUID datasource_id is a datasource key, resolved by the agent of
		// the account the action runs on — which the check above has scoped.
		if _, perr := uuid.Parse(datasource); perr != nil {
			continue
		}
		ok, err := integrationInAccountTenant(eventAccountID, datasource)
		if err != nil {
			return fmt.Errorf("%w: checking the action's integration: %w", ErrActionScopeUnverified, err)
		}
		if !ok {
			return errActionOutsideTenant
		}
		if namedInStoredParams(stored, actionParamDatasourceID, datasource) {
			continue
		}
		// The proxy actions run an integration on its linked account when no
		// account_id is given (resolveAccountIDForIntegration).
		_, linked, found, err := integrationTenantAndAccount(datasource)
		if err != nil {
			return fmt.Errorf("%w: checking the action's integration: %w", ErrActionScopeUnverified, err)
		}
		if !found {
			return errActionOutsideTenant
		}
		if linked != "" && !strings.EqualFold(linked, eventAccountID) {
			return errActionOutsideAccount
		}
	}
	return nil
}

// namedInStoredParams reports whether the rule's stored params give value, as
// written, under key. A value with template markup never counts: what it
// renders to is not what the rule's author was checked against.
func namedInStoredParams(stored map[string]any, key, value string) bool {
	values, err := paramValues(stored, key)
	if err != nil {
		return false
	}
	for _, v := range values {
		if hasTemplateMarkup(v) {
			continue
		}
		if strings.EqualFold(v, value) {
			return true
		}
	}
	return false
}

func hasTemplateMarkup(s string) bool {
	return strings.Contains(s, "{{") || strings.Contains(s, "{%") || strings.Contains(s, "{#")
}

// CheckManualActionScope is checkActionScope for an action run on its own
// (POST /v1/eventrule/execute_action): there is no rule, so the args may name
// no account or linked integration but accountID, and accountID must belong to
// tenantID — the action runs with both.
func CheckManualActionScope(tenantID, accountID string, args map[string]any) error {
	if _, err := uuid.Parse(accountID); err != nil {
		return errActionOutsideTenant
	}
	if _, err := uuid.Parse(tenantID); err != nil {
		return errActionOutsideTenant
	}
	ok, err := accountInTenant(tenantID, accountID)
	if err != nil {
		return fmt.Errorf("%w: checking the account: %w", ErrActionScopeUnverified, err)
	}
	if !ok {
		return errActionOutsideTenant
	}
	return checkActionScope(accountID, nil, args)
}

// accountAccess is the part of *security.SecurityContext the save-time check uses.
type accountAccess interface {
	CanAccessAccount(accountID string, access security.SecurityAccessType) bool
	GetTenantId() string
	IsSuperAdmin() bool
}

// checkActionParamAccess runs when a rule is saved. An action may target an
// account other than the rule's own only if the caller holds the same access
// on that account as the save itself needs on the rule's account. Values must
// be fixed: a template could only be resolved when the rule fires, after the
// caller is gone.
func checkActionParamAccess(sc accountAccess, ruleAccountID string, access security.SecurityAccessType, actionParams []map[string]any) error {
	for _, step := range actionParams {
		for actionName, raw := range step {
			params, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			for _, key := range []string{actionParamAccountID, actionParamDatasourceID} {
				values, err := paramValues(params, key)
				if err != nil {
					return common.ErrorBadRequest(fmt.Sprintf("%s: %s", actionName, err))
				}
				for _, value := range values {
					if err := checkParamValueAccess(sc, ruleAccountID, access, actionName, key, value); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// checkParamValueAccess checks one account_id / datasource_id value of one action.
func checkParamValueAccess(sc accountAccess, ruleAccountID string, access security.SecurityAccessType, actionName, key, value string) error {
	if strings.Contains(value, "{{") || strings.Contains(value, "{%") {
		return common.ErrorBadRequest(fmt.Sprintf("%s: %s must name a fixed account or integration, not a template", actionName, key))
	}
	target := value
	if key == actionParamDatasourceID {
		if _, perr := uuid.Parse(value); perr != nil {
			return nil // a datasource key; the account check covers where it runs
		}
		tenantID, accountID, found, err := integrationTenantAndAccount(value)
		if err != nil {
			return fmt.Errorf("checking %s of %s: %w", key, actionName, err)
		}
		if !found || (!sc.IsSuperAdmin() && !strings.EqualFold(tenantID, sc.GetTenantId())) {
			return common.ErrorUnauthorized(fmt.Sprintf("%s: integration %s is not available", actionName, value))
		}
		if accountID == "" {
			return nil
		}
		target = accountID
	}
	if strings.EqualFold(target, ruleAccountID) {
		return nil
	}
	// Account ids are stored lowercase and CanAccessAccount compares exactly.
	if !sc.CanAccessAccount(strings.ToLower(target), access) {
		return common.ErrorUnauthorized(fmt.Sprintf("%s: account %s unauthorized", actionName, target))
	}
	return nil
}
