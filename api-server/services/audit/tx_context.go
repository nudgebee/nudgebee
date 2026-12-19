package audit

import (
	"database/sql"
	"fmt"
	"nudgebee/services/security"
	"slices"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
)

// TxExecer is the slice of a transaction the audit-context helpers need.
// *sql.Tx and *sqlx.Tx both satisfy it.
type TxExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// The transaction-local settings the default-provider audit triggers read
// (see EventTypeIntegrationDefaultProviderUpdate). set_config(..., true) scopes
// each value to the current transaction, so nothing leaks to the next user of
// a pooled connection.
const (
	setTxAuditContextQuery = `SELECT set_config('nudgebee.audit_user_id', $1, true), set_config('nudgebee.audit_actor', $2, true), set_config('nudgebee.audit_txn', $3, true), set_config('nudgebee.audit_skip', 'false', true)`
	skipTxAuditQuery       = `SELECT set_config('nudgebee.audit_skip', 'true', true)`
)

// SetTxAuditContext labels the rows the audit triggers write in tx with who is
// acting. Call it as the first statement of a transaction that may change an
// account's default log/metrics/traces provider.
//
// A human super admin is recorded (actor SUPER_ADMIN, with their user id) on
// purpose, unlike LogChange: a super-admin change to a default provider is the
// case this record most needs to cover, and like CreateAuditIncludingSuperAdmin
// it names the person.
func SetTxAuditContext(tx TxExecer, ctx *security.RequestContext) error {
	userId, actor := txAuditPersona(ctx)
	txn := ""
	if ctx != nil {
		if span := trace.SpanContextFromContext(ctx.GetContext()); span.HasTraceID() {
			txn = ctx.GetTraceId()
		}
	}
	if _, err := tx.Exec(setTxAuditContextQuery, userId, string(actor), txn); err != nil {
		return fmt.Errorf("audit: set transaction audit context: %w", err)
	}
	return nil
}

// SkipTxAudit stops the audit triggers from writing default-provider rows in
// tx. For bulk deletes (full account delete, tenant delete) whose own audit
// event already covers the links they remove.
func SkipTxAudit(tx TxExecer) error {
	if _, err := tx.Exec(skipTxAuditQuery); err != nil {
		return fmt.Errorf("audit: skip transaction audit: %w", err)
	}
	return nil
}

// txAuditPersona maps the caller to the (user id, actor) pair stored on the
// trigger-written rows. A "" user id is stored as NULL.
func txAuditPersona(ctx *security.RequestContext) (string, EventActor) {
	sc := ctx.GetSecurityContext()
	if sc == nil {
		return SystemUserId, EventActorApiService
	}
	if slices.Contains(sc.GetRoles(), security.AUTH_SUPER_ADMIN_FULL_ROLE) {
		return validUserId(sc.GetUserId()), EventActorSuperAdmin
	}
	if sc.IsSuperAdmin() {
		// The server-internal admin: a background job or internal RPC.
		return SystemUserId, EventActorApiService
	}
	return validUserId(sc.GetUserId()), EventActorUiService
}

// validUserId is userId when it is a uuid (the audit table's user_id type), else "".
func validUserId(userId string) string {
	if _, err := uuid.Parse(userId); err != nil {
		return ""
	}
	return userId
}
