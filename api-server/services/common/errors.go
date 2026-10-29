package common

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"

	"github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	"github.com/lib/pq"
)

type Error struct {
	Message string `json:"message,omitempty"`
	Code    int    `json:"code,omitempty"`
}

type ErrorAction struct {
	Message string `json:"message,omitempty"`
}

func (e Error) Error() string {
	return e.Message
}

func ErrorBadRequest(message string) Error {
	return Error{
		Message: message,
		Code:    400,
	}
}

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

// ErrorActionForbidden returns a RPC action error shape intended for 403
// responses (the caller's role is valid but it lacks access to the
// requested account). Payload format matches ErrorActionBadRequest; the
// helper name matches the HTTP status so call sites read correctly.
func ErrorActionForbidden(message string) ErrorAction {
	return ErrorAction{
		Message: message,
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

func ErrorConflict(message string) Error {
	return Error{
		Message: message,
		Code:    409,
	}
}

// ErrorRefusedOr returns the database's own message, as a 400, when it refused a
// write with a CHECK rule (SQLSTATE 23514) — e.g. a bee account given a built-in
// role or a user group — so the caller learns why. Any other error becomes a 500
// with the fallback message.
func ErrorRefusedOr(err error, fallback string) Error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23514" {
		return ErrorBadRequest(pqErr.Message)
	}
	return ErrorInternal(fallback)
}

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
	var chErr *proto.Exception
	if errors.As(err, &chErr) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, sql.ErrTxDone) ||
		errors.Is(err, context.DeadlineExceeded)
}
