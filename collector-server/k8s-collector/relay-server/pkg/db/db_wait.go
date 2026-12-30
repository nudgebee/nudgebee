package db

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/lib/pq"
)

const (
	// dbStartupWait is how long startup waits for Postgres. The chart's db-check
	// init container runs once, so it can pass just before an upgrade restarts
	// Postgres. Keep it below the chart's startupProbe budget (3m), or the
	// kubelet kills the pod while it waits.
	dbStartupWait       = 2 * time.Minute
	dbStartupRetryEvery = 2 * time.Second
	dbPingTimeout       = 10 * time.Second
)

// waitForDB pings until Postgres answers, maxWait passes, or Postgres refuses
// for a reason that waiting does not fix, such as a wrong password.
func waitForDB(ping func(context.Context) error, maxWait, retryEvery time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), dbPingTimeout)
		err := ping(ctx)
		cancel()
		if err == nil {
			return nil
		}
		if !isDBUnavailable(err) || time.Now().Add(retryEvery).After(deadline) {
			return err
		}
		slog.Warn("Postgres is not ready; retrying", "error", err)
		time.Sleep(retryEvery)
	}
}

// isDBUnavailable reports whether err can clear by itself: Postgres could not
// be reached, or it answered that it is starting, stopping (class 57) or out
// of connections (class 53).
func isDBUnavailable(err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return true
	}
	class := pqErr.Code.Class()
	return class == "57" || class == "53"
}
