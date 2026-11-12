package services

import (
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"nudgebee/tickets-server/database"
	"nudgebee/tickets-server/models"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
)

// ticketsTestDB is an empty schema holding just the tickets columns the
// lookups read, on APP_DATABASE_URL.
func ticketsTestDB(t *testing.T) *database.DatabaseManager {
	t.Helper()
	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("ticket_records_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = admin.Exec(fmt.Sprintf(`CREATE SCHEMA %s`, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = admin.Close()
	})
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := sqlx.Connect("postgres", parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`CREATE TABLE tickets (
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(), created_at timestamp NOT NULL DEFAULT now(),
		tenant uuid NOT NULL, account_id uuid, integration_id uuid NOT NULL, ticket_id text NOT NULL, platform text NOT NULL,
		project_key text, reference_id text, title text, severity text, status text, url text, description text)`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE integrations (id uuid PRIMARY KEY, tenant_id uuid NOT NULL, type text NOT NULL)`)
	require.NoError(t, err)
	return &database.DatabaseManager{Db: db}
}

const (
	dbTenant      = "10000000-0000-4000-8000-000000000001"
	dbOtherTenant = "10000000-0000-4000-8000-000000000002"
	dbAccountA    = "20000000-0000-4000-8000-00000000000a"
	dbAccountB    = "20000000-0000-4000-8000-00000000000b"
	dbJira        = "30000000-0000-4000-8000-000000000001"
	dbGithub      = "30000000-0000-4000-8000-000000000002"
	dbJira2       = "30000000-0000-4000-8000-000000000003" // a second Jira integration of the tenant
	dbOtherJira   = "30000000-0000-4000-8000-000000000004" // the other tenant's Jira
)

func TestTicketRecords_DB(t *testing.T) {
	db := ticketsTestDB(t)
	_, err := db.Exec(`INSERT INTO integrations (id, tenant_id, type) VALUES
		($1, $5, 'jira'), ($2, $5, 'github'), ($3, $5, 'jira'), ($4, $6, 'jira')`,
		dbJira, dbGithub, dbJira2, dbOtherJira, dbTenant, dbOtherTenant)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO tickets (created_at, tenant, account_id, integration_id, ticket_id, platform, project_key) VALUES
		(now() - interval '2 hour', $1, $3, $5, 'OPS-1', 'jira', 'OPS'),
		(now() - interval '1 hour', $1, $4, $6, '12', 'github', 'org/b'),
		(now() - interval '3 hour', $1, $3, $6, '12', 'github', 'org/a'),
		(now(), $1, NULL, $5, 'OPS-1', 'jira', NULL),
		(now(), $2, $4, $8, 'OPS-1', 'jira', 'OPS'),
		(now(), $1, $4, $7, 'OPS-1', 'JIRA', NULL),
		(now(), $1, $4, $6, 'OPS-1', 'github', 'org/b')`,
		dbTenant, dbOtherTenant, dbAccountA, dbAccountB, dbJira, dbGithub, dbJira2, dbOtherJira)
	require.NoError(t, err)

	// Naming either Jira integration finds the rows of both: two integrations
	// can point at one site, and naming the other must not unrecord the ticket.
	bothJira := []TicketRecord{
		{AccountID: dbAccountA, Platform: "jira", ProjectKey: "OPS"},
		{AccountID: dbAccountB, Platform: "JIRA"},
	}
	for _, integration := range []string{dbJira, dbJira2} {
		records, err := ticketRecords(db, dbTenant, integration, "ignored when an integration is named", "OPS-1")
		require.NoError(t, err)
		require.ElementsMatch(t, bothJira, records, "through %s", integration)
	}

	records, err := ticketRecords(db, dbTenant, dbGithub, "", "12")
	require.NoError(t, err)
	require.Equal(t, []TicketRecord{
		{AccountID: dbAccountB, Platform: "github", ProjectKey: "org/b"},
		{AccountID: dbAccountA, Platform: "github", ProjectKey: "org/a"},
	}, records, "newest first")

	// With no integration, the source names the tool: every integration of it counts.
	records, err = ticketRecords(db, dbTenant, "", "jira", "OPS-1")
	require.NoError(t, err)
	require.ElementsMatch(t, bothJira, records)

	// Another tenant's integration names no tool of this tenant.
	records, err = ticketRecords(db, dbTenant, dbOtherJira, "", "OPS-1")
	require.NoError(t, err)
	require.Empty(t, records)

	records, err = ticketRecords(db, dbTenant, dbJira, "", " ops-1 ")
	require.NoError(t, err)
	require.Len(t, records, 2, "ids match ignoring case and space")

	records, err = ticketRecords(db, dbTenant, dbJira, "", "OPS-404")
	require.NoError(t, err)
	require.Empty(t, records)
}

// The dedup must not hand one account another account's ticket for the same reference.
func TestTicketsForReferenceStaysInTheAccount_DB(t *testing.T) {
	db := ticketsTestDB(t)
	// ticket-server writes every scanned column, empty rather than NULL.
	_, err := db.Exec(`INSERT INTO tickets (tenant, account_id, integration_id, ticket_id, platform, project_key, reference_id,
		title, severity, status, url, description) VALUES
		($1, $2, $3, 'OPS-1', 'jira', 'OPS', 'event-1', 't', '', '', '', '')`, dbTenant, dbAccountA, dbJira)
	require.NoError(t, err)
	config := models.TicketConfigurations{Tool: "jira"}
	ticket := models.Ticket{ReferenceID: "event-1", Tenant: dbTenant, IntegrationID: dbJira, ProjectKey: "OPS"}

	ticket.AccountID = dbAccountA
	found, err := ticketsForReference(db, config, ticket)
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, "OPS-1", found[0].TicketID)

	ticket.AccountID = dbAccountB
	found, err = ticketsForReference(db, config, ticket)
	require.NoError(t, err)
	require.Empty(t, found)
}
