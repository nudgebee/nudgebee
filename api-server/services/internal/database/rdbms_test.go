package database

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
)

func TestBuildInClause_SQLInjection(t *testing.T) {
	d := &DatabaseManager{}

	// Malicious input
	maliciousInput := "'; DROP TABLE users; --"

	// Safe behavior: single quotes should be escaped by doubling them
	result := d.BuildInClause(maliciousInput)

	// We expect the single quote to be replaced by two single quotes
	expectedSafe := fmt.Sprintf("'%s'", strings.ReplaceAll(maliciousInput, "'", "''"))
	assert.Equal(t, expectedSafe, result, "The output should be escaped to prevent SQL injection")
}

func TestBuildInClause_StandardBehavior(t *testing.T) {
	dm := &DatabaseManager{} // Db is nil

	// Case 1: Standard SQL injection attempt with single quote
	input1 := "'; DROP TABLE students; --"
	result1 := dm.BuildInClause(input1)
	// Expected: single quotes doubled
	assert.Equal(t, "'''; DROP TABLE students; --'", result1)

	// Case 2: Backslash injection (Vulnerable in ClickHouse if not escaped, but here Db is nil so we don't escape)
	input2 := `\`
	result2 := dm.BuildInClause(input2)
	// Expect: '\'' (no backslash escaping)
	assert.Equal(t, `'\'`, result2)
}

func TestBuildInClause_ClickHouse(t *testing.T) {
	// Create mock DB to set DriverName
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("an error '%s' was not expected when opening a stub database connection", err)
	}
	defer func() {
		_ = db.Close()
	}()
	sqlxDB := sqlx.NewDb(db, "clickhouse")

	dm := &DatabaseManager{
		Db: sqlxDB,
	}

	// Case: Backslash injection
	input := `\`
	result := dm.BuildInClause(input)

	// We WANT: '\\' (quotes added around, so '\\')
	// BuildInClause adds surrounding quotes.
	// Inside: \ -> \\
	// Then surrounds: '\\'
	assert.Equal(t, `'\\'`, result)

	// Complex injection attempt
	input2 := `\`
	input3 := `) OR 1=1 --`
	resultComplex := dm.BuildInClause(input2, input3)
	// Expected: '\\',') OR 1=1 --'
	// The first string is '\\'. ClickHouse sees literal backslash. String closed safely.
	// The second string is ') OR 1=1 --'. String closed safely.
	assert.Equal(t, `'\\',') OR 1=1 --'`, resultComplex)
}

func TestBuildInClause_Postgres(t *testing.T) {
	// Create mock DB to set DriverName
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("an error '%s' was not expected when opening a stub database connection", err)
	}
	defer func() {
		_ = db.Close()
	}()
	sqlxDB := sqlx.NewDb(db, "postgres")

	dm := &DatabaseManager{
		Db: sqlxDB,
	}

	// Case: Backslash injection
	input := `\`
	result := dm.BuildInClause(input)

	// Postgres doesn't need backslash escaping (assuming standard conforming strings)
	// So expect: '\''
	assert.Equal(t, `'\'`, result)
}

// Every branch that wraps a value in quotes must escape it, not only the one for
// plain strings. sql.NullString and types without a case of their own (a named
// string type, say) used to be quoted as they were.
func TestBuildInClause_EscapesEveryQuotedValue(t *testing.T) {
	type status string
	payload := `x'); DROP TABLE users; --`
	values := []struct {
		name  string
		value any
	}{
		{"string", payload},
		{"sql.NullString", sql.NullString{String: payload, Valid: true}},
		{"a type with no case of its own", status(payload)},
	}

	postgres := &DatabaseManager{}
	clickhouse := newTestDatabaseManager(t, "clickhouse")
	for _, v := range values {
		t.Run(v.name, func(t *testing.T) {
			assert.Equal(t, `'x''); DROP TABLE users; --'`, postgres.BuildInClause(v.value))
			assert.Equal(t, `'x''); DROP TABLE users; --'`, clickhouse.BuildInClause(v.value))
		})
	}

	t.Run("backslashes are escaped for ClickHouse in every branch", func(t *testing.T) {
		assert.Equal(t, `'\\'`, clickhouse.BuildInClause(sql.NullString{String: `\`, Valid: true}))
		assert.Equal(t, `'\\'`, clickhouse.BuildInClause(status(`\`)))
	})

	t.Run("values without quotes come out as before", func(t *testing.T) {
		assert.Equal(t, "NULL", postgres.BuildInClause(sql.NullString{}))
		assert.Equal(t, "'7'", postgres.BuildInClause(int32(7)))
		assert.Equal(t, "'ok'", postgres.BuildInClause(status("ok")))
	})
}

func newTestDatabaseManager(t *testing.T, driver string) *DatabaseManager {
	t.Helper()
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("unable to open a stub database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &DatabaseManager{Db: sqlx.NewDb(db, driver)}
}
