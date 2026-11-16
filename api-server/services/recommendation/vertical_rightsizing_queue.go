package recommendation

import (
	"fmt"

	"nudgebee/services/common"
	"nudgebee/services/integrations"
	"nudgebee/services/internal/database"
	"nudgebee/services/ml"
	"nudgebee/services/observability"
	"nudgebee/services/security"

	"github.com/lib/pq"
)

// An account can be scanned while it is an active Kubernetes account whose agent is
// connected and alive.
const verticalRightsizingEligibleAccounts = `
	SELECT ca.id::varchar as cloud_account_id, ca.tenant::varchar as tenant
	FROM cloud_accounts ca
	INNER JOIN agent a ON ca.id = a.cloud_account_id
	WHERE ca.cloud_provider = 'K8s'
	AND ca.status = 'active'
	AND a.status = 'CONNECTED'
	AND ` + database.AgentAliveWithinDay

// verticalRightsizingAccountQuery finds the account itself, agent or not, so a scan its
// metrics provider cannot serve is refused with that reason rather than an agent one.
const verticalRightsizingAccountQuery = `
	SELECT ca.id::varchar as cloud_account_id, ca.tenant::varchar as tenant
	FROM cloud_accounts ca
	WHERE ca.cloud_provider = 'K8s'
	AND ca.status = 'active'
	AND ca.id = $1::uuid`

const (
	// Tenants take turns: every tenant's first account, then every tenant's second, and
	// so on, so one tenant's accounts cannot fill the scan queue ahead of everyone else.
	verticalRightsizingAccountsQuery = verticalRightsizingEligibleAccounts + ` GROUP BY ca.id, ca.tenant
	ORDER BY row_number() OVER (PARTITION BY ca.tenant ORDER BY ca.id), ca.tenant, ca.id`
	verticalRightsizingAccountsByIdQuery = verticalRightsizingEligibleAccounts + `
	AND ca.id = ANY($1::uuid[]) -- Cast the input array, not the column
	GROUP BY ca.id, ca.tenant`
)

// VerticalRightsizingAccount is an account a rightsizing scan may run for.
type VerticalRightsizingAccount struct {
	AccountId string `db:"cloud_account_id"`
	TenantId  string `db:"tenant"`
}

// VerticalRightsizingScan is what a trigger chooses about a scan. The tenant and the
// metrics provider are not here: QueueVerticalRightsizing derives them.
type VerticalRightsizingScan struct {
	AccountId             string
	Namespace             string
	ResourceNames         []string
	PersistRecommendation bool
	BatchByNamespace      bool
	MaxRecommendations    *int
}

// LookupFailurePolicy says what a trigger does when the metrics provider lookup fails.
type LookupFailurePolicy int

const (
	// RefuseOnLookupFailure is for a trigger someone is waiting on, the Refresh button
	// or a workflow step, who has to learn that nothing was queued and why.
	RefuseOnLookupFailure LookupFailurePolicy = iota
	// ScanOnLookupFailure is for an unattended trigger, the daily run or first connect,
	// where a refusal would reach nobody. The scan goes out with no provider, which
	// ml-k8s-server reads as Prometheus. The lookup mostly fails on a Prometheus account
	// whose agent reports its Prometheus down, so that is usually the right store.
	ScanOnLookupFailure
)

// Indirected so a test needs no integration rows behind them.
var (
	resolveMetricsProvider  = observability.GetLogsMetricsTracesProvider
	checkAccountRightsizing = checkRightsizingProvider
)

// checkRightsizingProvider reports why an account whose metrics live in provider cannot
// be scanned. Its queries would all fail.
func checkRightsizingProvider(ctx *security.RequestContext, accountId, provider string) error {
	switch provider {
	case "datadog":
		_, _, _, err := integrations.GetDatadogConfigs(ctx, accountId)
		return err
	case "ES":
		return observability.CheckElasticsearchRightsizing(ctx, accountId)
	}
	return observability.RightsizingUnsupported(provider)
}

// EligibleVerticalRightsizingAccounts returns the accounts a scan may run for, narrowed
// to accountIds when any are named.
func EligibleVerticalRightsizingAccounts(accountIds []string) ([]VerticalRightsizingAccount, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	var accounts []VerticalRightsizingAccount
	if len(accountIds) == 0 {
		err = dbms.Db.Select(&accounts, verticalRightsizingAccountsQuery)
	} else {
		err = dbms.Db.Select(&accounts, verticalRightsizingAccountsByIdQuery, pq.Array(accountIds))
	}
	if err != nil {
		return nil, err
	}
	return accounts, nil
}

// QueueVerticalRightsizing is the one decision path for starting a rightsizing scan. It
// returns a bad-request error naming the reason when the account cannot be scanned.
//
// The caller settles access to the account first: the reads here run as the account's
// tenant, so they do not depend on what the caller's role can see.
//
// The metrics provider is checked before the agent. An account whose provider cannot
// serve rightsizing (ScienceLogic SL1) is told so whether or not it has an agent; one
// whose provider can still needs a live agent, because the workloads a scan reads come
// from the tables the agent fills.
//
// An empty provider with no error is not a lookup failure. Only the agent can serve the
// account, and an agent with a working Prometheus and no linked integration row resolves
// that way.
func QueueVerticalRightsizing(ctx *security.RequestContext, scan VerticalRightsizingScan, onLookupFailure LookupFailurePolicy) error {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	var accounts []VerticalRightsizingAccount
	if err := dbms.Db.Select(&accounts, verticalRightsizingAccountQuery, scan.AccountId); err != nil {
		return err
	}
	if len(accounts) == 0 {
		return common.ErrorBadRequest("vertical rightsizing: account is not an active Kubernetes account")
	}
	acc := accounts[0]

	securityContext := security.NewSecurityContextForTenantAdmin(acc.TenantId)
	if securityContext == nil {
		return fmt.Errorf("vertical rightsizing: cannot build a tenant context for account %s", acc.AccountId)
	}
	tenantCtx := security.NewRequestContext(ctx.GetContext(), securityContext, ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())

	metricsProvider, _, err := resolveMetricsProvider(tenantCtx, acc.AccountId, "", "metrics", "")
	if err != nil {
		if onLookupFailure == RefuseOnLookupFailure {
			return common.ErrorBadRequest(fmt.Sprintf("vertical rightsizing: cannot resolve the account's metrics provider: %v", err))
		}
		tenantCtx.GetLogger().Warn("vertical rightsizing: metrics provider lookup failed, scanning with no provider",
			"account_id", acc.AccountId, "tenant_id", acc.TenantId, "error", err)
		metricsProvider = ""
	}
	if err := checkAccountRightsizing(tenantCtx, acc.AccountId, metricsProvider); err != nil {
		return common.ErrorBadRequest(fmt.Sprintf("vertical rightsizing: account cannot be scanned: %v", err))
	}

	withAgent, err := EligibleVerticalRightsizingAccounts([]string{acc.AccountId})
	if err != nil {
		return err
	}
	if len(withAgent) == 0 {
		return common.ErrorBadRequest("vertical rightsizing: account has no connected agent")
	}

	_, err = ml.TriggerVerticalRightsizing(tenantCtx, ml.VerticalRightsizingRequest{
		AccountId:             acc.AccountId,
		TenantId:              acc.TenantId,
		Namespace:             scan.Namespace,
		ResourceNames:         scan.ResourceNames,
		PersistRecommendation: scan.PersistRecommendation,
		BatchByNamespace:      scan.BatchByNamespace,
		MaxRecommendations:    scan.MaxRecommendations,
		MetricsProvider:       metricsProvider,
	})
	return err
}
