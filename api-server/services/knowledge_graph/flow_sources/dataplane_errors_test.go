package flow_sources

import (
	"errors"
	"testing"
)

// The error texts a source really sees: the collector's JSON error body wrapped
// by cloud.QueryLogs. Only credential failures stop an account.
func TestClassifyAzureQueryError(t *testing.T) {
	wrap := func(msg string) error {
		return errors.New(`cloud collector returned status 500: {"data":null,"errors":[{"message":"` + msg + `"}]}`)
	}
	for _, tc := range []struct {
		name string
		err  error
		want dataPlaneOutcome
	}{
		{"expired client secret", wrap(`resource-scoped query failed for /subscriptions/s/x: resource query failed: ClientSecretCredential authentication failed. POST https://login.microsoftonline.com/t/oauth2/v2.0/token\n--------------------------------------------------------------------------------\nRESPONSE 401: 401 Unauthorized\n{\"error\":\"invalid_client\",\"error_description\":\"AADSTS7000215: Invalid client secret provided.\"}`), outcomeFailedAccount},
		{"no credentials", wrap(`failed to get azure session: missing client secret`), outcomeFailedAccount},
		{"malformed credentials", wrap(`failed to create azure credential: invalid tenant id`), outcomeFailedAccount},
		{"no RBAC on this resource", wrap(`resource-scoped query failed for /subscriptions/s/x: resource query failed: POST https://api.loganalytics.io/v1/x/query\nRESPONSE 403: 403 Forbidden\nERROR CODE: InsufficientAccessError\n{\"error\":{\"code\":\"InsufficientAccessError\",\"message\":\"The provided credentials have insufficient access to perform the requested operation\"}}`), outcomeFailedResource},
		{"authorization failed on one resource", wrap(`resource-scoped query failed for /subscriptions/s/x: AuthorizationFailed: does not have authorization to perform action`), outcomeFailedResource},
		{"timeout", errors.New("unable to access cloud server context deadline exceeded (Client.Timeout exceeded while awaiting headers)"), outcomeFailedResource},
		{"query text with status literals", wrap(`resource-scoped query failed for /subscriptions/s/x: SEM0100: where StatusCode !in ("401", "403")`), outcomeFailedResource},
	} {
		if got := classifyAzureQueryError(tc.err); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	if classifyAzureQueryError(nil) != outcomeOK {
		t.Error("nil error not OK")
	}
}
