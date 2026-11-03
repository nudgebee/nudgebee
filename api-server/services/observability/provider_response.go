package observability

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"runtime"
	"strings"

	"nudgebee/services/config"
	"nudgebee/services/security"
)

// ErrProviderResponseTooLarge is returned when an observability provider response
// exceeds config.ObservabilityProviderMaxResponseBytes. Callers get it instead of the data.
var ErrProviderResponseTooLarge = errors.New("the observability backend's response is too large")

// readProviderBody reads a provider response body up to the configured cap.
// Raw queries (Nubi's nbctl, the logs and metrics tools, the UI's code mode) can
// ask for very large aggregations or documents; reading them whole would only
// grow the pod's memory. A larger response returns no bytes, only an error that
// tells the caller to narrow the query: a body cut mid-way is not valid JSON, so
// it is of no use to any caller. Mirrors relay.readRelayBody, with its own
// setting so turning one cap off does not turn off the other.
func readProviderBody(r io.Reader) ([]byte, error) {
	limit := config.Config.ObservabilityProviderMaxResponseBytes
	// limit+1 below would overflow at the maximum and make the reader return nothing.
	if limit <= 0 || limit == math.MaxInt64 {
		return io.ReadAll(r)
	}
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		caller := "unknown"
		if _, file, line, ok := runtime.Caller(1); ok {
			caller = fmt.Sprintf("%s:%d", filepath.Base(file), line)
		}
		// FetchLogs and FetchMetricsQuery log the rejection at Warn with the
		// account and provider (logResponseTooLarge); this names the reader.
		slog.Debug("observability: response over the size cap", "max_bytes", limit, "caller", caller)
		return nil, providerTooLargeError(limit)
	}
	return b, nil
}

// logResponseTooLarge logs a size-cap rejection with the account and provider, so
// "who hits the cap" can be answered from logs. The rejection arrives either as
// the call's error or, for metrics, as one query's error in the result.
func logResponseTooLarge(ctx *security.RequestContext, kind, accountID string, source any, err error, resultErrs ...*string) {
	if !responseTooLarge(err, resultErrs...) {
		return
	}
	ctx.GetLogger().Warn("observability: response rejected", "reason", "over the size cap", "kind", kind,
		"account_id", accountID, "provider", fmt.Sprintf("%T", source),
		"max_bytes", config.Config.ObservabilityProviderMaxResponseBytes)
}

// responseTooLarge reports a size-cap rejection in err or in any per-query error.
func responseTooLarge(err error, resultErrs ...*string) bool {
	if errors.Is(err, ErrProviderResponseTooLarge) {
		return true
	}
	for _, e := range resultErrs {
		if e != nil && strings.Contains(*e, ErrProviderResponseTooLarge.Error()) {
			return true
		}
	}
	return false
}

// providerTooLargeError is the error a capped read returns past the limit.
func providerTooLargeError(limit int64) error {
	size := fmt.Sprintf("%.1f MB", float64(limit)/(1<<20))
	if limit < 1<<20 {
		size = fmt.Sprintf("%d bytes", limit)
	}
	return fmt.Errorf("%w: over the %s limit; narrow the time range or the query", ErrProviderResponseTooLarge, size)
}

// cappedProviderBody wraps a provider response body for readers that stream it
// (json.NewDecoder, bufio.Scanner) instead of reading it whole. Past the
// configured cap the next Read fails with ErrProviderResponseTooLarge, unlike
// io.LimitReader, whose quiet EOF would make a cut-off body look complete.
func cappedProviderBody(r io.Reader) io.Reader {
	limit := config.Config.ObservabilityProviderMaxResponseBytes
	if limit <= 0 || limit == math.MaxInt64 {
		return r
	}
	return &cappedReader{r: io.LimitReader(r, limit+1), limit: limit}
}

type cappedReader struct {
	r     io.Reader
	limit int64
	read  int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	if c.read > c.limit {
		slog.Debug("observability: streamed response over the size cap", "max_bytes", c.limit)
		return n - int(c.read-c.limit), providerTooLargeError(c.limit)
	}
	return n, err
}
