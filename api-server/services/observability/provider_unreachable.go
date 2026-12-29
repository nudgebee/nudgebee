package observability

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"syscall"

	"nudgebee/services/common"
	"nudgebee/services/relay"
	"nudgebee/services/security"
)

// providerCallError gives a failed call to an account's logs, metrics or traces
// provider (signal) a message the user can act on, when the cause is that the provider
// could not be reached: "Could not reach the metrics provider "signoz latest" (signoz):
// the connection was refused. …". Each entry point that calls a provider defers it over
// its returned error.
//
// Without it, RespondError treats the network error as our own failure
// (common.IsInternal) and answers "internal server error", so a provider that is
// down or misconfigured reads as a NudgeBee bug and the cause stays in our logs.
//
// It only rewrites an HTTP call that never got an answer (a *url.Error carrying a
// network cause, or a relay answer that the agent carrying an agent-mode
// integration's requests is not connected) made for a user-configured integration.
// Everything else is returned unchanged: a provider that answered with an error, a
// database failure, a cancelled request, and agent-sourced providers, whose calls go
// through our own relay, where "could not reach" would point the user at the wrong
// system. The message names the
// integration and the reason only, never the URL: the URL can carry the login (SigNoz
// puts the account email in its query string). The original error stays in the chain,
// so RespondError still logs it.
//
// The provider is resolved again here rather than threaded down, because the source
// lookup (metricsSourceForAccount) is swapped out by tests; this runs only on a failure
// that already looks like an unreachable provider, so a successful request pays nothing.
func providerCallError(ctx *security.RequestContext, signal, accountId, provider, providerSource string, err error) error {
	if _, ok := unreachableReason(err); !ok {
		return err
	}
	resolved, integrationSource, integration, resolveErr := getLogsMetricsTracesProviderWithIntegration(ctx, accountId, provider, signal, providerSource)
	if resolveErr != nil || integrationSource != "user" {
		return err
	}
	name := resolved
	if integration != nil && integration.Name != "" && integration.Name != resolved {
		name = fmt.Sprintf("%q (%s)", integration.Name, resolved)
	}
	return unreachableProviderError(signal, name, err)
}

// unreachableProviderError wraps err, an unreachable-provider failure, in a typed
// error carrying the user-facing message; err is returned unchanged when it is not
// one. Code 502 records that the provider, not NudgeBee, failed; IsInternal reads a
// typed error >= 500 as internal, so RespondError sends this message instead of the
// generic one (the response status stays 500) and logs the whole chain.
func unreachableProviderError(signal, name string, err error) error {
	reason, ok := unreachableReason(err)
	if !ok {
		return err
	}
	hint := "Check the integration's URL and that the provider is running."
	if errors.Is(err, relay.ErrAgentNotConnected) {
		hint = "Check that the agent is running and connected."
	}
	message := fmt.Sprintf("Could not reach the %s provider %s: %s. %s", signal, name, reason, hint)
	return fmt.Errorf("%w: %w", common.Error{Message: message, Code: 502}, err)
}

// unreachableReason says why an HTTP call got no answer, in words for the user, and
// whether err is that kind of failure at all.
func unreachableReason(err error) (string, bool) {
	if err == nil || errors.Is(err, context.Canceled) {
		return "", false
	}
	var typed common.Error
	if errors.As(err, &typed) {
		return "", false
	}
	// An agent-mode integration whose agent is down: the relay refuses at once,
	// so the user should look at the agent, not at the integration's URL.
	if errors.Is(err, relay.ErrAgentNotConnected) {
		return "the agent that connects Nudgebee to it is not connected", true
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return "", false
	}
	var dnsErr *net.DNSError
	switch {
	case urlErr.Timeout() || errors.Is(err, context.DeadlineExceeded):
		return "the request timed out", true
	case errors.As(err, &dnsErr):
		return "its host name could not be resolved", true
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the connection was refused", true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return "the connection failed", true
	}
	return "", false
}
