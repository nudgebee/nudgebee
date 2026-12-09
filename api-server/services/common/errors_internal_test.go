package common

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
)

// The same cases live in llm-server's and runbook-server's copy of IsInternal,
// so the three services answer the same failure the same way.
func TestIsInternal(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"nil":                       {nil, false},
		"plain validation error":    {errors.New("panel 0: title is required"), false},
		"connection failure (08)":   {&pq.Error{Code: "08006"}, true},
		"deadlock (40)":             {&pq.Error{Code: "40P01"}, true},
		"undefined column (42)":     {&pq.Error{Code: "42703"}, true},
		"too many connections (53)": {&pq.Error{Code: "53300"}, true},
		"statement timeout (57)":    {&pq.Error{Code: "57014"}, true},
		"internal (XX)":             {&pq.Error{Code: "XX000"}, true},
		"malformed uuid (22)":       {&pq.Error{Code: "22P02"}, false},
		"unique violation (23)":     {&pq.Error{Code: "23505"}, false},
		"check violation (23)":      {&pq.Error{Code: "23514"}, false},
		"wrapped db failure":        {fmt.Errorf("list rules: %w", &pq.Error{Code: "08006"}), true},
		"bad connection":            {driver.ErrBadConn, true},
		"connection done":           {sql.ErrConnDone, true},
		"transaction done":          {sql.ErrTxDone, true},
		"deadline exceeded":         {fmt.Errorf("query: %w", context.DeadlineExceeded), true},
		"client went away":          {context.Canceled, false},
		"cancelled statement":       {errors.Join(context.Canceled, &pq.Error{Code: "57014"}), false},
		"network error":             {&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		"no rows":                   {sql.ErrNoRows, false},
		"clickhouse exception":      {&proto.Exception{Code: 241}, true},
		"typed 400":                 {ErrorBadRequest("bad"), false},
		"typed 500":                 {ErrorInternal("boom"), true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsInternal(tc.err))
		})
	}
}
