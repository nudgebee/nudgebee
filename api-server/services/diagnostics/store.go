package diagnostics

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

type AgentInfo struct {
	ID              string     `json:"id"`
	Type            string     `json:"type"`
	TenantID        string     `json:"tenant_id"`
	AccountID       string     `json:"account_id"`
	AccountName     string     `json:"account_name"`
	Status          string     `json:"status"`
	StatusMessage   string     `json:"status_message,omitempty"`
	Version         string     `json:"version"`
	Commit          string     `json:"commit,omitempty"`
	BuildTime       string     `json:"build_time,omitempty"`
	ProtocolVersion string     `json:"protocol_version,omitempty"`
	K8sVersion      string     `json:"k8s_version,omitempty"`
	K8sProvider     string     `json:"k8s_provider,omitempty"`
	LastConnectedAt *time.Time `json:"last_connected_at,omitempty"`
	RelayLastSeenAt string     `json:"relay_last_seen_at,omitempty"`
	MinimumVersion  string     `json:"minimum_version,omitempty"`
	VersionStatus   string     `json:"version_status"`
}

type agentRow struct {
	ID              string         `db:"id"`
	Type            sql.NullString `db:"type"`
	TenantID        sql.NullString `db:"tenant_id"`
	AccountID       sql.NullString `db:"account_id"`
	AccountName     sql.NullString `db:"account_name"`
	Status          sql.NullString `db:"status"`
	StatusMessage   sql.NullString `db:"status_message"`
	Version         sql.NullString `db:"version"`
	K8sVersion      sql.NullString `db:"k8s_version"`
	K8sProvider     sql.NullString `db:"k8s_provider"`
	LastConnectedAt *time.Time     `db:"last_connected_at"`
	Build           []byte         `db:"agent_build"`
	RelayLastSeenAt sql.NullString `db:"relay_last_seen_at"`
}

// Only agents that run software we ship (and so have a version to check).
// Cloud-account rows (AWS/GCP/Azure) share the table but have no agent build.
var versionedAgentTypes = []string{"k8s", "proxy"}

// listAgents reads agent state the relay persists on every connect and health
// tick. Credentials columns (access_key, access_secret*) are never selected.
func listAgents(ctx context.Context, db *sqlx.DB, minimums map[string]string) ([]AgentInfo, error) {
	var rows []agentRow
	err := db.SelectContext(ctx, &rows, `
		SELECT a.id::text AS id, a.type, a.tenant::text AS tenant_id,
		       a.cloud_account_id::text AS account_id, ca.account_name AS account_name,
		       a.status, a.status_message, a.version, a.k8s_version, a.k8s_provider,
		       a.last_connected_at,
		       COALESCE(a.connection_status -> 'agentBuild', '{}'::jsonb) AS agent_build,
		       a.connection_status ->> 'relayLastSeenAt' AS relay_last_seen_at
		FROM agent a
		LEFT JOIN cloud_accounts ca ON ca.id = a.cloud_account_id
		WHERE a.type = ANY($1)
		ORDER BY a.last_connected_at DESC NULLS LAST`, pq.Array(versionedAgentTypes))
	if err != nil {
		return nil, err
	}
	out := make([]AgentInfo, 0, len(rows))
	for _, r := range rows {
		var build struct {
			Commit          string `json:"commit"`
			BuildTime       string `json:"buildTime"`
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(r.Build, &build)
		minimum := minimums[r.Type.String]
		out = append(out, AgentInfo{
			ID: r.ID, Type: r.Type.String, TenantID: r.TenantID.String, AccountID: r.AccountID.String,
			AccountName: r.AccountName.String, Status: r.Status.String, StatusMessage: Redact(r.StatusMessage.String),
			Version: r.Version.String, Commit: build.Commit, BuildTime: build.BuildTime,
			ProtocolVersion: build.ProtocolVersion, K8sVersion: r.K8sVersion.String, K8sProvider: r.K8sProvider.String,
			LastConnectedAt: r.LastConnectedAt, RelayLastSeenAt: r.RelayLastSeenAt.String,
			MinimumVersion: minimum, VersionStatus: VersionStatus(r.Version.String, minimum),
		})
	}
	return out, nil
}

type MigrationRevision struct {
	Version     string     `json:"version"`
	Description string     `json:"description"`
	ExecutedAt  *time.Time `json:"executed_at,omitempty"`
	Error       string     `json:"error,omitempty"`
}

type DatabaseSection struct {
	AppliedRevisions int                 `json:"applied_revisions"`
	Latest           *MigrationRevision  `json:"latest,omitempty"`
	Failed           []MigrationRevision `json:"failed"`
}

func collectDatabase(ctx context.Context, db *sqlx.DB) (*DatabaseSection, error) {
	out := &DatabaseSection{Failed: []MigrationRevision{}}
	if err := db.GetContext(ctx, &out.AppliedRevisions, `SELECT count(*) FROM nudgebee.atlas_schema_revisions`); err != nil {
		return nil, err
	}
	type revRow struct {
		Version     string         `db:"version"`
		Description string         `db:"description"`
		ExecutedAt  *time.Time     `db:"executed_at"`
		Error       sql.NullString `db:"error"`
	}
	var latest []revRow
	if err := db.SelectContext(ctx, &latest, `
		SELECT version, description, executed_at, error FROM nudgebee.atlas_schema_revisions
		ORDER BY executed_at DESC NULLS LAST LIMIT 1`); err != nil {
		return nil, err
	}
	if len(latest) == 1 {
		r := latest[0]
		out.Latest = &MigrationRevision{Version: r.Version, Description: r.Description, ExecutedAt: r.ExecutedAt, Error: Redact(r.Error.String)}
	}
	var failed []revRow
	if err := db.SelectContext(ctx, &failed, `
		SELECT version, description, executed_at, error FROM nudgebee.atlas_schema_revisions
		WHERE error IS NOT NULL AND error <> '' ORDER BY executed_at DESC NULLS LAST LIMIT 20`); err != nil {
		return nil, err
	}
	for _, r := range failed {
		out.Failed = append(out.Failed, MigrationRevision{Version: r.Version, Description: r.Description, ExecutedAt: r.ExecutedAt, Error: Redact(r.Error.String)})
	}
	return out, nil
}

// countTenants decides whether a tenant admin may generate a bundle: only on a
// single-tenant install, where the server logs hold no other tenant's data.
func countTenants(ctx context.Context, db *sqlx.DB) (int, error) {
	var n int
	err := db.GetContext(ctx, &n, `SELECT count(*) FROM tenant`)
	return n, err
}
