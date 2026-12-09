package common

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"

	"github.com/lib/pq"
)

type Error struct {
	Message string `json:"message,omitempty"`
	Code    int    `json:"code,omitempty"`
	// Reason is a machine-readable cause for callers that act on it (for
	// example a bee refusal: mode_off, needs_approval). Handlers return it as
	// "code" next to "error"; empty for most errors.
	Reason string `json:"reason,omitempty"`
}

// ErrorAction is the response shape RPC actions expect for errors.
// Using it prevents RPC from wrapping our payload and leaking internal
// structure; only the `message` field is surfaced to the caller.
type ErrorAction struct {
	Message string `json:"message,omitempty"`
}

func (e Error) Error() string {
	return e.Message
}

// ErrorActionBadRequest returns a RPC-action-shaped error for 4xx responses.
func ErrorActionBadRequest(message string) ErrorAction {
	return ErrorAction{
		Message: message,
	}
}

// ErrorActionInternal returns a RPC action error shape intended for
// 5xx responses. The payload format is identical to ErrorActionBadRequest
// (RPC actions only surface `message`), but the helper name matches the
// HTTP status so call sites read correctly.
func ErrorActionInternal(message string) ErrorAction {
	return ErrorAction{
		Message: message,
	}
}

func ErrorBadRequest(message string) Error {
	return Error{
		Message: message,
		Code:    400,
	}
}

func ErrorUnauthorized(message string) Error {
	return Error{
		Message: message,
		Code:    403,
	}
}

func ErrorUnauthenticated(message string) Error {
	return Error{
		Message: message,
		Code:    401,
	}
}

func ErrorNotFound(message string) Error {
	return Error{
		Message: message,
		Code:    404,
	}
}

func ErrorInternal(message string) Error {
	return Error{
		Message: message,
		Code:    500,
	}
}

var ErrWorkerPoolTimeout = errors.New("worker pool submission timed out")

// internalSQLStateClasses are the Postgres error classes that mean the server or
// our own SQL failed, not the caller: connection (08), transaction rollback such
// as deadlock (40), syntax or undefined object (42), resources (53), operator
// intervention such as a statement timeout (57), system (58) and internal (XX).
// Data (22) and integrity (23) errors are left out: a malformed uuid or a
// violated constraint usually comes from the caller's input.
var internalSQLStateClasses = map[string]bool{
	"08": true, "40": true, "42": true, "53": true, "57": true, "58": true, "XX": true,
}

// IsInternal reports whether err is a server-side failure — database, network
// or timeout — rather than a mistake in the request. Handlers answer these with
// a 500 and a generic message (the cause stays in the log, found by trace id);
// anything it does not recognise keeps the handler's existing 4xx answer.
// services-server and llm-server carry the same function and test table.
func IsInternal(err error) bool {
	// A client that went away is not a server failure, even when Postgres
	// reports the cancelled statement as 57014.
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var typed Error
	if errors.As(err, &typed) {
		return typed.Code >= 500
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		code := string(pqErr.Code)
		return len(code) == 5 && internalSQLStateClasses[code[:2]]
	}
	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, sql.ErrTxDone) ||
		errors.Is(err, context.DeadlineExceeded)
}
