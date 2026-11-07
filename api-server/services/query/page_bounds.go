package query

import "fmt"

// Page bounds for table queries that arrive over RPC (#43351). The engine
// itself caps neither LIMIT nor OFFSET, and internal Go callers rely on that,
// so the caps apply at the RPC entry only (ValidatePageBounds).
//
// The largest page any app caller asks for today is 5,000 rows
// (cloud_resources_list_v2). An OFFSET is read and thrown away row by row, so
// beyond 100,000 a page costs as much as reading the table.
const (
	MaxRequestLimit  = 10000
	MaxRequestOffset = 100000

	// maxInitialRowCapacity bounds the slice executeSqlQuery reserves before
	// reading any row. It used to reserve `limit` rows up front, so a single
	// request with a huge limit could exhaust the pod's memory before the
	// database returned anything.
	maxInitialRowCapacity = 1000
)

// ValidatePageBounds rejects a request whose limit or offset exceeds the RPC
// caps. It rejects rather than clamps: a clamped page would silently drop rows
// the caller asked for.
func ValidatePageBounds(request QueryRequest) error {
	if request.Limit > MaxRequestLimit {
		return fmt.Errorf("limit %d is above the maximum of %d rows per request", request.Limit, MaxRequestLimit)
	}
	if request.Offset > MaxRequestOffset {
		return fmt.Errorf("offset %d is above the maximum of %d; narrow the filter instead of paging further", request.Offset, MaxRequestOffset)
	}
	return nil
}

// initialRowCapacity is how many rows executeSqlQuery reserves up front. The
// slice still grows to any number of rows the query returns.
func initialRowCapacity(limit int) int {
	if limit <= 0 || limit > maxInitialRowCapacity {
		return maxInitialRowCapacity
	}
	return limit
}
