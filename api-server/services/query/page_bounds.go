package query

import (
	"fmt"

	"nudgebee/services/config"
)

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

// DefaultMaxResponseBytes is the response byte budget for a table query that
// arrives over RPC, used when query_max_response_bytes is unset or not positive.
//
// Rows are capped, but one row can be large: event_incoming_webhooks_v2.raw holds
// webhook bodies of up to 5 MiB, and events_v2.evidences grows with the alert.
// So a page within MaxRequestLimit can still be hundreds of MB, all of it held by
// api-server before a byte is sent (#44642). The app gateway already refuses
// upstream bodies over 50 MiB (#44530), so an answer this large never reaches a
// page anyway; this stops api-server from building it, and also covers callers
// that skip the gateway (llm-server, runbook-server). The budget counts each row
// as the JSON api-server sends (rowJSONBytes), so it measures the same bytes as the
// gateway's cap; only the response envelope around the rows is left out.
const DefaultMaxResponseBytes = 50 * 1024 * 1024

// MaxResponseBytes returns the response byte budget for table-query RPCs. Like
// ValidatePageBounds it applies at the RPC entries only, which pass it to
// ExecuteQueryWithBudget; internal Go callers use ExecuteQuery, which has none.
func MaxResponseBytes() int {
	if v := config.Config.QueryMaxResponseBytes; v > 0 {
		return v
	}
	return DefaultMaxResponseBytes
}

// ResponseTooLargeMessage is what a caller is told when its query read more than
// budget bytes.
func ResponseTooLargeMessage(budget int) string {
	return fmt.Sprintf("Query result is larger than about %d MiB. Request fewer rows or columns.", max(1, budget/(1024*1024)))
}

// initialRowCapacity is how many rows executeSqlQuery reserves up front. The
// slice still grows to any number of rows the query returns.
func initialRowCapacity(limit int) int {
	if limit <= 0 || limit > maxInitialRowCapacity {
		return maxInitialRowCapacity
	}
	return limit
}
