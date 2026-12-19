package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"reflect"

	"nudgebee/services/config"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// readOnlyMaxIdleConns keeps few idle connections in the read-only pool. It sits
// beside the metastore pool, and idle connections there would only count against
// the database's connection limit.
const readOnlyMaxIdleConns = 2

// errReadOnlyMetastore is the read-only metastore's answer to anything but a query.
var errReadOnlyMetastore = errors.New("database: the read-only metastore only runs queries; use database.Metastore to write or to hold a transaction")

func newReadOnlyMetastoreDatabaseManager() (*DatabaseManager, error) {
	return OpenReadOnlyMetastore(withFallbackAppName(config.Config.ServiceDBUrl, metastoreAppName()+"-readonly"))
}

// OpenReadOnlyMetastore opens a pool on dsn on which every query runs as one
// statement in a read-only transaction (see readOnlyConnector). GetDatabaseManager
// opens it for MetastoreReadOnly; tests open it against a real database.
func OpenReadOnlyMetastore(dsn string) (*DatabaseManager, error) {
	connector, err := pq.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	db := openReadOnly(connector)
	applyPoolBounds(db, config.Config.ServiceDBReadOnlyMaxConnection, readOnlyMaxIdleConns,
		config.Config.ServiceDBIdleMinutes, config.Config.ServiceDBConnMaxLifetimeMinutes)
	if err := db.Ping(); err != nil {
		slog.Error("error pinging read-only postgres", "error", err)
		_ = db.Close()
		return nil, err
	}
	return &DatabaseManager{Db: db}, nil
}

func openReadOnly(connector driver.Connector) *sqlx.DB {
	return sqlx.NewDb(sql.OpenDB(readOnlyConnector{inner: connector}), "postgres")
}

// readOnlyConnector wraps a Postgres connector so that every query on its
// connections runs as exactly one statement inside a read-only transaction, rolled
// back when its rows are closed:
//
//   - A prepared statement holds one command, so Postgres itself refuses an
//     injected "; INSERT ..." or "; COMMIT; INSERT ..." (SQLSTATE 42601).
//   - The read-only transaction refuses a write made from inside that statement,
//     such as through a function a SELECT calls.
//   - The rollback undoes any setting the statement changed with set_config, and
//     DISCARD ALL then releases what a rollback does not, such as a session
//     advisory lock a SELECT took, so nothing carries over to the next user of
//     the connection.
//
// A read-only session default is not enough: "SET default_transaction_read_only
// = off; COMMIT; INSERT ..." gets past it, and the change stays on the pooled
// connection. Exec, Prepare and Begin are refused. A query costs about five round
// trips more than a plain one (begin, prepare, close, rollback, discard).
type readOnlyConnector struct {
	inner driver.Connector
}

func (c readOnlyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &readOnlyConn{conn: conn}, nil
}

func (c readOnlyConnector) Driver() driver.Driver {
	return c.inner.Driver()
}

type readOnlyConn struct {
	conn driver.Conn
	// broken is set when ending a query fails, so the pool drops the connection
	// rather than hand out one that may still be inside a transaction or hold
	// session state.
	broken bool
}

func (c *readOnlyConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	beginner, canBegin := c.conn.(driver.ConnBeginTx)
	preparer, canPrepare := c.conn.(driver.ConnPrepareContext)
	if !canBegin || !canPrepare {
		return nil, errors.New("database: the read-only metastore needs a driver that supports BeginTx and PrepareContext")
	}
	tx, err := beginner.BeginTx(ctx, driver.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	stmt, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		_ = c.end(tx)
		return nil, err
	}
	querier, ok := stmt.(driver.StmtQueryContext)
	if !ok {
		_ = stmt.Close()
		_ = c.end(tx)
		return nil, errors.New("database: the read-only metastore needs a driver whose statements support QueryContext")
	}
	rows, err := querier.QueryContext(ctx, args)
	if err != nil {
		_ = stmt.Close()
		_ = c.end(tx)
		return nil, err
	}
	return &readOnlyRows{Rows: rows, conn: c, stmt: stmt, tx: tx}, nil
}

// end rolls the transaction back, then clears what the statement may have left on
// the session outside it. It runs after a failed statement too: "SELECT
// pg_advisory_lock(1), 1/0" takes its lock before it fails. If either step fails
// the connection is dropped.
func (c *readOnlyConn) end(tx driver.Tx) error {
	if err := tx.Rollback(); err != nil {
		c.broken = true
		return err
	}
	execer, ok := c.conn.(driver.ExecerContext)
	if !ok {
		c.broken = true
		return errors.New("database: the read-only metastore needs a driver that supports ExecContext")
	}
	if _, err := execer.ExecContext(context.Background(), "DISCARD ALL", nil); err != nil {
		c.broken = true
		return err
	}
	return nil
}

func (c *readOnlyConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, errReadOnlyMetastore
}

func (c *readOnlyConn) Prepare(string) (driver.Stmt, error) {
	return nil, errReadOnlyMetastore
}

func (c *readOnlyConn) Begin() (driver.Tx, error) {
	return nil, errReadOnlyMetastore
}

func (c *readOnlyConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return nil, errReadOnlyMetastore
}

func (c *readOnlyConn) Close() error {
	return c.conn.Close()
}

func (c *readOnlyConn) Ping(ctx context.Context) error {
	if pinger, ok := c.conn.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

func (c *readOnlyConn) ResetSession(ctx context.Context) error {
	if c.broken {
		return driver.ErrBadConn
	}
	if resetter, ok := c.conn.(driver.SessionResetter); ok {
		return resetter.ResetSession(ctx)
	}
	return nil
}

func (c *readOnlyConn) IsValid() bool {
	if c.broken {
		return false
	}
	if validator, ok := c.conn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}

func (c *readOnlyConn) CheckNamedValue(value *driver.NamedValue) error {
	if checker, ok := c.conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(value)
	}
	return driver.ErrSkip
}

// readOnlyRows ends the statement and its transaction when it is closed.
type readOnlyRows struct {
	driver.Rows
	conn *readOnlyConn
	stmt driver.Stmt
	tx   driver.Tx
}

func (r *readOnlyRows) Close() error {
	return errors.Join(r.Rows.Close(), r.stmt.Close(), r.conn.end(r.tx))
}

// The column type methods pass through, so ColumnTypes reports what the driver does.

func (r *readOnlyRows) ColumnTypeDatabaseTypeName(index int) string {
	if typed, ok := r.Rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return typed.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *readOnlyRows) ColumnTypeScanType(index int) reflect.Type {
	if typed, ok := r.Rows.(driver.RowsColumnTypeScanType); ok {
		return typed.ColumnTypeScanType(index)
	}
	return reflect.TypeOf(new(any)).Elem()
}

func (r *readOnlyRows) ColumnTypeLength(index int) (int64, bool) {
	if typed, ok := r.Rows.(driver.RowsColumnTypeLength); ok {
		return typed.ColumnTypeLength(index)
	}
	return 0, false
}

func (r *readOnlyRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	if typed, ok := r.Rows.(driver.RowsColumnTypePrecisionScale); ok {
		return typed.ColumnTypePrecisionScale(index)
	}
	return 0, 0, false
}
