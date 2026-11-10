package flow_sources

import (
	"strings"

	"nudgebee/services/common"
)

// credentialFailureMarkers identify a query failure caused by the cloud
// account's credentials rather than by one resource. They are matched against
// the error as it reaches a source: the collector's JSON error body wrapped by
// cloud.QueryLogs ("cloud collector returned status 500: {…}"). A 403 such as
// InsufficientAccessError or AuthorizationFailed is NOT here: a resource-scoped
// query is authorised per resource, so it says this resource is outside the
// principal's role. Bare status digits are never matched either: response bodies
// and the KQL itself contain them. The fixture in dataplane_errors_test.go pins
// the real wrapped text.
var credentialFailureMarkers = []string{
	"AADSTS",                            // Entra ID token errors, e.g. AADSTS7000215 invalid client secret
	"invalid_client",                    // OAuth error code for a bad client id or secret
	"authentication failed",             // azidentity: "ClientSecretCredential authentication failed"
	"failed to get azure session",       // collector: account has no usable credentials
	"failed to create azure credential", // collector: malformed credential settings
}

// classifyAzureQueryError maps a failed Azure log query to an engine outcome.
func classifyAzureQueryError(err error) dataPlaneOutcome {
	if err == nil {
		return outcomeOK
	}
	// The collector's whole message: Error() shortens it and drops it on a
	// 401/403, and the marker can sit past a long resource id.
	msg := common.PeerMessageOf(err) + " " + err.Error()
	for _, marker := range credentialFailureMarkers {
		if strings.Contains(msg, marker) {
			return outcomeFailedAccount
		}
	}
	return outcomeFailedResource
}
