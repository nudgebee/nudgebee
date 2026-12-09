package query

import "fmt"

// What audits_v2 and audit_groupings_v2 return in place of tenant ids. The
// audit table keeps every value as written; only the query's output changes
// (#43412).
//
// Every row shown is the viewer's own tenant's, so a tenant id in a row's
// state, attributes or target is that row's own tenant_id. The only rows that
// carried another tenant's id are sign-ins and tenant switches, whose state is
// returned as null.
const auditTenantPlaceholder = "hidden"

// Rows whose state is not returned at all: a sign-in's and a tenant switch's
// state name the user and the tenants.
const auditHiddenStateTypes = "'USER_AUTH_LOGIN', 'TENANT_SWITCH'"

// auditTenantIdDef selects the placeholder for the tenant_id column; filters
// use auditTenantIdWhereDef, so tenant scoping still reads the stored value.
const (
	auditTenantIdDef      = "'" + auditTenantPlaceholder + "'"
	auditTenantIdWhereDef = "tenant_id"
)

// auditRedactedDef returns a text column with the row's tenant id replaced.
// replace() with an empty tenant_id returns the column unchanged.
func auditRedactedDef(column string) string {
	return fmt.Sprintf("replace(%s, tenant_id, '%s')", column, auditTenantPlaceholder)
}

// auditHiddenStateDef returns the JSON null for the types above, and the state
// with the tenant id replaced for every other type.
func auditHiddenStateDef(column string) string {
	return fmt.Sprintf("CASE WHEN event_type IN (%s) THEN 'null' ELSE %s END", auditHiddenStateTypes, auditRedactedDef(column))
}
