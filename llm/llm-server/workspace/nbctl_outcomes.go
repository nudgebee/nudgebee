package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
)

// ENV_NB_NBCTL_REPORT asks ExecuteCommand to report the command's nbctl requests
// that returned no data. Only the shell tool sets it: the report is appended to
// the output, which the other tools parse. It never reaches the pod.
const ENV_NB_NBCTL_REPORT = "NB_NBCTL_REPORT"

// NbctlReportMarker separates the report from the command's output, so the
// shell tool can lift it into its own field.
const NbctlReportMarker = "\x1enbctl-report\x1e"

// nbctlOutcomeTTL outlives a command (its token lives about 90s); a count no
// command reads, from a process left running in the background, expires.
const nbctlOutcomeTTL = 10 * time.Minute

// nbctlOutcomeTimeout bounds each Redis call: the report is best effort and
// must never hold up nbctl or the command.
const nbctlOutcomeTimeout = 200 * time.Millisecond

func nbctlOutcomeKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "llm:nbctl:outcomes:" + hex.EncodeToString(sum[:])
}

// nbctlOutcomesLocal holds the counts where the cache is not Redis (one replica).
var nbctlOutcomesLocal = struct {
	sync.Mutex
	counts map[string]map[string]int
	expiry map[string]time.Time
}{counts: map[string]map[string]int{}, expiry: map[string]time.Time{}}

// RecordNbctlOutcome counts one nbctl proxy request's outcome against the
// command whose execution token sent it. Requests from the workspace pod reach
// any llm-server replica, so the count lives in Redis.
func RecordNbctlOutcome(ctx *security.RequestContext, token, outcome string) {
	key := nbctlOutcomeKey(token)
	if rc, err := common.RedisClient(); err == nil && rc != nil {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), nbctlOutcomeTimeout)
		defer cancel()
		pipe := rc.TxPipeline()
		pipe.HIncrBy(c, key, outcome, 1)
		pipe.Expire(c, key, nbctlOutcomeTTL)
		if _, err := pipe.Exec(c); err != nil {
			ctx.GetLogger().Warn("workspace: unable to count nbctl outcome", "error", err)
		}
		return
	}
	now := time.Now()
	nbctlOutcomesLocal.Lock()
	defer nbctlOutcomesLocal.Unlock()
	for k, exp := range nbctlOutcomesLocal.expiry {
		if now.After(exp) {
			delete(nbctlOutcomesLocal.expiry, k)
			delete(nbctlOutcomesLocal.counts, k)
		}
	}
	if nbctlOutcomesLocal.counts[key] == nil {
		nbctlOutcomesLocal.counts[key] = map[string]int{}
	}
	nbctlOutcomesLocal.counts[key][outcome]++
	nbctlOutcomesLocal.expiry[key] = now.Add(nbctlOutcomeTTL)
}

// takeNbctlOutcomes returns and clears the counts recorded for a command.
func takeNbctlOutcomes(ctx *security.RequestContext, token string) map[string]int {
	key := nbctlOutcomeKey(token)
	if rc, err := common.RedisClient(); err == nil && rc != nil {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), nbctlOutcomeTimeout)
		defer cancel()
		pipe := rc.TxPipeline()
		get := pipe.HGetAll(c, key)
		pipe.Del(c, key)
		if _, err := pipe.Exec(c); err != nil {
			ctx.GetLogger().Warn("workspace: unable to read nbctl outcomes", "error", err)
			return nil
		}
		counts := map[string]int{}
		for outcome, n := range get.Val() {
			if v, err := strconv.Atoi(n); err == nil {
				counts[outcome] = v
			}
		}
		return counts
	}
	nbctlOutcomesLocal.Lock()
	defer nbctlOutcomesLocal.Unlock()
	counts := nbctlOutcomesLocal.counts[key]
	delete(nbctlOutcomesLocal.counts, key)
	delete(nbctlOutcomesLocal.expiry, key)
	return counts
}

// nbctlOutcomeNote says how many of a command's nbctl requests returned no data
// and why; "" when every request returned data. A script that swallows nbctl's
// stderr otherwise turns these into an empty result.
func nbctlOutcomeNote(counts map[string]int) string {
	total, budget, busy, refused, backend, other := 0, 0, 0, 0, 0, 0
	for outcome, n := range counts {
		total += n
		switch {
		case outcome == "ok":
		case outcome == "budget":
			budget += n
		case outcome == "busy":
			busy += n
		case strings.HasPrefix(outcome, "refused_"):
			refused += n
		case outcome == "backend_error":
			backend += n
		default:
			other += n
		}
	}
	failed := budget + busy + refused + backend + other
	if failed == 0 {
		return ""
	}
	var reasons []string
	if budget > 0 {
		reasons = append(reasons, fmt.Sprintf("%d refused because the command used up its limit of %d nbctl requests", budget, config.Config.LlmServerWorkspaceNbctlMaxRequests))
	}
	if busy > 0 {
		reasons = append(reasons, fmt.Sprintf("%d refused because too many nbctl queries ran at once for this account", busy))
	}
	if refused > 0 {
		reasons = append(reasons, fmt.Sprintf("%d refused as not allowed in the workspace (action, argument, account, role or query)", refused))
	}
	if backend > 0 {
		reasons = append(reasons, fmt.Sprintf("%d failed at the metrics or logs backend", backend))
	}
	if other > 0 {
		reasons = append(reasons, fmt.Sprintf("%d failed for another reason", other))
	}
	note := fmt.Sprintf("%d of the %d nbctl requests in this command returned no data: %s. "+
		"Anything this command printed from those requests is incomplete: report it as not fetched, never as empty, zero or absent.",
		failed, total, strings.Join(reasons, "; "))
	if budget+busy > 0 {
		note += " Fetch with fewer requests: one query with a selector or regex rather than one per item."
	}
	return note
}

// TakeNbctlReport returns, and clears, the report of a command's nbctl requests
// that returned no data; "" when they all did.
func TakeNbctlReport(ctx *security.RequestContext, token string) string {
	return nbctlOutcomeNote(takeNbctlOutcomes(ctx, token))
}

// appendNbctlReport adds the command's nbctl report to its output.
func appendNbctlReport(ctx *security.RequestContext, out, token string) string {
	if note := TakeNbctlReport(ctx, token); note != "" {
		return out + NbctlReportMarker + note
	}
	return out
}

// SplitNbctlReport separates the report ExecuteCommand appended (when asked
// with ENV_NB_NBCTL_REPORT) from the command's output.
func SplitNbctlReport(out string) (string, string) {
	if i := strings.LastIndex(out, NbctlReportMarker); i >= 0 {
		return out[:i], out[i+len(NbctlReportMarker):]
	}
	return out, ""
}
