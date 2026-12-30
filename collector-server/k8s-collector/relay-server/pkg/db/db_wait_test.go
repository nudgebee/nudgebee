package db

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lib/pq"
)

func TestWaitForDB(t *testing.T) {
	refused := errors.New("dial tcp: connect: connection refused")
	starting := &pq.Error{Code: "57P03"}
	full := &pq.Error{Code: "53300"}
	badPassword := &pq.Error{Code: "28P01"}

	tests := []struct {
		name      string
		errs      []error // one per ping; the last one repeats
		wantErr   error
		wantPings int // 0: more than one
	}{
		{"ready at once", []error{nil}, nil, 1},
		{"comes back after a restart", []error{refused, starting, full, nil}, nil, 4},
		{"wrong password fails at once", []error{badPassword}, badPassword, 1},
		{"gives up after the wait", []error{refused}, refused, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pings := 0
			err := waitForDB(func(context.Context) error {
				e := tt.errs[min(pings, len(tt.errs)-1)]
				pings++
				return e
			}, 50*time.Millisecond, time.Millisecond)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantPings == 0 && pings < 2 || tt.wantPings > 0 && pings != tt.wantPings {
				t.Fatalf("pings = %d, want %d (0: more than one)", pings, tt.wantPings)
			}
		})
	}
}
