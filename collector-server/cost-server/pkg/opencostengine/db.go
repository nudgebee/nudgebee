package opencostengine

import (
	"database/sql"
	"net/url"
	"strings"

	_ "github.com/lib/pq" // postgres driver
)

// DB holds a shared database connection pool.
type DB struct {
	conn *sql.DB
}

// NewDB creates a new DB instance with a connection pool. sql.Open validates the
// DSN but does not dial — the connection is opened lazily on first use. This is
// deliberate: cost-server is queried by a 6-hourly cron, so connecting lazily means
// a transient/unreachable metastore (or env-specific SSL negotiation) surfaces on
// the first allocation request rather than crash-looping the pod at boot. Hence no
// readiness init container is needed either.
func NewDB(connStr string) (*DB, error) {
	db, err := sql.Open("postgres", withFallbackAppName(connStr, "cost-server"))
	if err != nil {
		return nil, err
	}
	maxConns := GetNudgebeeDbMaxConnections()
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(min(2, maxConns))

	return &DB{
		conn: db,
	}, nil
}

// Connection returns the underlying sql.DB object.
func (db *DB) Connection() *sql.DB {
	return db.conn
}

// Close closes the database connection.
func (db *DB) Close() error {
	return db.conn.Close()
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
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + "fallback_application_name=" + url.QueryEscape(name)
	}
	return dsn + " fallback_application_name=" + name
}
