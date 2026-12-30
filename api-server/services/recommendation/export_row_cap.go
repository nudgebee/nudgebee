package recommendation

import (
	"fmt"

	"github.com/jmoiron/sqlx"

	"nudgebee/services/internal/database"
)

// MaxExportRows is the most rows one export may hold. It is checked before the
// file is built, because building is the costly step: every row goes into an
// in-memory CSV or XLSX, and the 10 MB size check only runs on the finished
// file. Measured on 50,000 rows of 15 columns: the streamed XLSX peaks near
// 100 MB of heap and the CSV near 110 MB. Wide rows can still pass the row cap
// and hit the 10 MB check.
const MaxExportRows = 50_000

// ErrExportTooManyRows refuses an export that has more than MaxExportRows rows.
var ErrExportTooManyRows = fmt.Errorf(
	"export has more than %d rows. Please apply more filters to reduce the dataset", MaxExportRows)

// queryExportRows runs an exporter's query with a LIMIT one row past
// MaxExportRows. The rows it returns stop after MaxExportRows; if the database
// had one more, Err reports ErrExportTooManyRows, so the exporter's own
// rows.Err() check refuses the export rather than returning a cut-off set.
// It counts database rows, not export rows: an exporter that skips a row it
// cannot read has still read it, so a LIMIT that was hit is never taken for a
// complete answer.
func queryExportRows(dbms *database.DatabaseManager, query string, args ...interface{}) (*exportQueryRows, error) {
	rows, err := dbms.Db.Queryx(fmt.Sprintf("%s LIMIT %d", query, MaxExportRows+1), args...)
	if err != nil {
		return nil, err
	}
	return &exportQueryRows{Rows: rows}, nil
}

// exportQueryRows is a *sqlx.Rows that stops at MaxExportRows.
type exportQueryRows struct {
	*sqlx.Rows
	read    int
	tooMany bool
}

func (r *exportQueryRows) Next() bool {
	if r.tooMany || !r.Rows.Next() {
		return false
	}
	r.read++
	if r.read > MaxExportRows {
		r.tooMany = true
		return false
	}
	return true
}

func (r *exportQueryRows) Err() error {
	if r.tooMany {
		return ErrExportTooManyRows
	}
	return r.Rows.Err()
}
