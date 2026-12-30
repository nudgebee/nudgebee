package database

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"nudgebee/tickets-server/common"
	"strings"
	"sync"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
)

type DatabaseManager struct {
	Db *sqlx.DB
}

var (
	dbManager   *DatabaseManager
	dbManagerMu sync.RWMutex
	// connect is a variable so tests need no database.
	connect = newDatabaseManager
)

// GetDatabaseManager returns a singleton database manager instance. A failed
// connection is not kept, so the next call tries again: Postgres can be down
// for a moment, for example while an upgrade restarts it.
func GetDatabaseManager() (*DatabaseManager, error) {
	dbManagerMu.RLock()
	m := dbManager
	dbManagerMu.RUnlock()
	if m != nil {
		return m, nil
	}

	dbManagerMu.Lock()
	defer dbManagerMu.Unlock()
	if dbManager != nil {
		return dbManager, nil
	}
	m, err := connect()
	if err != nil {
		return nil, err
	}
	dbManager = m
	return dbManager, nil
}

func newDatabaseManager() (*DatabaseManager, error) {
	dbUrl := common.Config.ServiceDBUrl
	if dbUrl == "" {
		return nil, fmt.Errorf("ServiceDBUrl is not configured")
	}

	// Connect pings, and closes the pool if the ping fails.
	db, err := sqlx.Connect("postgres", withConnectTimeout(withFallbackAppName(dbUrl, common.SERVICE_NAME)))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	db.SetMaxOpenConns(common.Config.ServiceDBMaxConnection)
	db.SetMaxIdleConns(common.Config.ServiceDBMinConnection)

	slog.Info("Database connection established successfully")

	return &DatabaseManager{Db: db}, nil
}

// Query executes a query that returns rows
func (d *DatabaseManager) Query(query string, args ...interface{}) (*sql.Rows, error) {
	return d.Db.Query(query, args...)
}

// Queryx executes a query that returns rows (sqlx version)
func (d *DatabaseManager) Queryx(query string, args ...interface{}) (*sqlx.Rows, error) {
	return d.Db.Queryx(query, args...)
}

// Exec executes a query that doesn't return rows
func (d *DatabaseManager) Exec(query string, args ...interface{}) (sql.Result, error) {
	return d.Db.Exec(query, args...)
}

// Get retrieves a single row into dest
func (d *DatabaseManager) Get(dest interface{}, query string, args ...interface{}) error {
	return d.Db.Get(dest, query, args...)
}

// Select retrieves multiple rows into dest
func (d *DatabaseManager) Select(dest interface{}, query string, args ...interface{}) error {
	return d.Db.Select(dest, query, args...)
}

// Close closes the database connection
func (d *DatabaseManager) Close() error {
	return d.Db.Close()
}

// withConnectTimeout gives up on an unresponsive Postgres after 10 seconds,
// unless the DSN sets its own limit. Callers wait in GetDatabaseManager while one
// connects, so an unlimited attempt would pile up requests.
func withConnectTimeout(dsn string) string {
	if strings.Contains(dsn, "connect_timeout=") {
		return dsn
	}
	return withParam(dsn, "connect_timeout", "10")
}

// withFallbackAppName names this pool's connections in pg_stat_activity
// (application_name) so connection use can be attributed per service. It is
// only a fallback: an application_name in the DSN, or PGAPPNAME, wins. It is
// set on this DSN rather than through PGAPPNAME so the other Postgres
// connections the process opens (to customer databases) are not tagged.
func withFallbackAppName(dsn, name string) string {
	if dsn == "" || strings.Contains(dsn, "fallback_application_name=") {
		return dsn
	}
	return withParam(dsn, "fallback_application_name", name)
}

// withParam adds a parameter to a DSN in either URL or key=value form.
func withParam(dsn, key, value string) string {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + key + "=" + url.QueryEscape(value)
	}
	return dsn + " " + key + "=" + value
}
