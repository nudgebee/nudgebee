//go:build liveSolarWinds

// Live verification against a real SolarWinds organisation.
//
// Excluded from CI by the build tag, not merely by an env guard, because this is
// the only test that can verify the thing CI structurally cannot: whether
// /v1/tfproxy still accepts the GraphQL documents pinned in
// solarwinds_graphql.go. That allowlist is a server-side property. The offline
// digest test proves our bytes have not drifted; only this proves SolarWinds
// still accepts them.
//
// The read tests send one allowlisted query and write nothing. The write test is
// opt-in on its own variable, SWO_LIVE_WRITE_ALERT_ID, and switches that alert
// off and back on; point it at a throwaway alert, never one that pages anyone.
//
// Run it when changing a document, bumping the provider version the documents
// came from, or investigating a 403 in production:
//
//	cd api-server/services
//	SWO_LIVE_TOKEN=<api access token> \
//	SWO_LIVE_DATACENTER=na-01 \
//	SWO_LIVE_ALERT_ID=<an alert's alertDefinitionId> \
//	  go test -tags liveSolarWinds ./observability/alertrule/ -run TestLiveSolarWinds -v
//
// Or, instead of SWO_LIVE_TOKEN, SWO_LIVE_ACCOUNT_ID + SWO_LIVE_TENANT_ID with
// APP_DATABASE_URL and NUDGEBEE_ENCRYPTION_KEY set, to use the account's own
// integration exactly as production resolves it.
//
// SWO_LIVE_SURVEY_IDS (comma separated) prints the condition shape of each
// alert, which is how solarWindsWritableNodeTypes was decided.
//
// The alert id is any id from the account — a firing webhook carries it as
// alertDefinitionId, and it is also the last path segment of the alert's URL in
// the SolarWinds console. There is no way to discover one from the API, which is
// the limitation this whole provider is shaped around.
package alertrule

import (
	"encoding/json"
	"log/slog"
	"os"
	"sort"
	"strings"
	"testing"

	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func liveSolarWindsConn(t *testing.T) (solarWindsConn, string) {
	t.Helper()
	alertID := os.Getenv("SWO_LIVE_ALERT_ID")
	if accountID := os.Getenv("SWO_LIVE_ACCOUNT_ID"); accountID != "" && alertID != "" {
		// Resolve the token the way production does, from the account's
		// integration (needs APP_DATABASE_URL and NUDGEBEE_ENCRYPTION_KEY), so it
		// is never handled outside the process.
		sc := security.NewRequestContextForTenantAdmin(os.Getenv("SWO_LIVE_TENANT_ID"), slog.Default(), nil, nil)
		require.NotNil(t, sc.GetSecurityContext(),
			"no security context for SWO_LIVE_TENANT_ID — is it set, and is APP_DATABASE_URL reachable?")
		conn, err := getSolarWindsConfigs(sc, accountID)
		require.NoError(t, err)
		return conn, alertID
	}
	token := os.Getenv("SWO_LIVE_TOKEN")
	dataCenter := os.Getenv("SWO_LIVE_DATACENTER")
	if dataCenter == "" {
		dataCenter = solarWindsDefaultDataCenter
	}
	if token == "" || alertID == "" {
		t.Skip("set SWO_LIVE_TOKEN and SWO_LIVE_ALERT_ID to run the live SolarWinds test")
	}
	require.True(t, solarWindsDataCenters[dataCenter], "SWO_LIVE_DATACENTER=%q is not a known data center", dataCenter)
	return solarWindsConn{APIToken: token, DataCenter: dataCenter}, alertID
}

// The allowlist still accepts our pinned document. A 403 here with the offline
// digest test green means SolarWinds changed what it accepts, and the documents
// must be re-captured from a current provider build.
func TestLiveSolarWindsAllowlistAcceptsThePinnedDocument(t *testing.T) {
	conn, alertID := liveSolarWindsConn(t)

	var response struct {
		Data struct {
			AlertQueries struct {
				AlertDefinitions struct {
					AlertDefinitions []SolarWindsAlertDefinition `json:"alertDefinitions"`
				} `json:"alertDefinitions"`
			} `json:"alertQueries"`
		} `json:"data"`
	}

	err := solarWindsGraphQL(conn.graphQLURL(), conn.APIToken, swoOpGetAlertDefinitionByID,
		map[string]any{"id": alertID}, &response)
	if err != nil && strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("SolarWinds no longer accepts the pinned document — re-capture it from the "+
			"Terraform provider binary and update the digest in the same change: %v", err)
	}
	require.NoError(t, err)

	definitions := response.Data.AlertQueries.AlertDefinitions.AlertDefinitions
	require.Len(t, definitions, 1, "expected exactly one alert for id %s", alertID)
	assert.Equal(t, alertID, definitions[0].ID)
	assert.NotEmpty(t, definitions[0].Name)
}

// The selection set must still return the fields a non-destructive update needs.
// If SolarWinds ever drops one, an update built on this read would start
// silently clearing it — so this is the test that gates the write phases.
func TestLiveSolarWindsReadReturnsTheFieldsAnUpdateMustPreserve(t *testing.T) {
	conn, alertID := liveSolarWindsConn(t)

	definition, err := fetchSolarWindsAlertDefinition(conn, alertID)
	require.NoError(t, err)

	assert.NotEmpty(t, definition.Name)
	assert.NotEmpty(t, definition.Severity)
	assert.NotEmpty(t, definition.ConditionType)
	assert.NotEmpty(t, definition.FlatCondition, "the condition must be readable")
	assert.NotEmpty(t, definition.TargetEntityTypes)

	// Not every alert has a notification attached, so this is reported rather
	// than asserted — an alert with one must round-trip its configurationIds.
	if len(definition.Actions) == 0 {
		t.Log("this alert has no notification actions; attach one to exercise the field an update must preserve")
		return
	}
	for _, action := range definition.Actions {
		assert.NotEmpty(t, action.ConfigurationIDs,
			"a notification action with no configurationIds cannot be carried over by an update")
		assert.NotEmpty(t, action.Type)
	}
}

// Prints, per alert, its condition type and the node types its condition uses.
// It is what the writable-shape allowlists are built from: a shape goes on them
// only after the write test below has round-tripped an alert that uses it.
func TestLiveSolarWindsSurveyConditionShapes(t *testing.T) {
	conn, _ := liveSolarWindsConn(t)
	ids := strings.Split(os.Getenv("SWO_LIVE_SURVEY_IDS"), ",")
	if os.Getenv("SWO_LIVE_SURVEY_IDS") == "" {
		t.Skip("set SWO_LIVE_SURVEY_IDS to survey alert condition shapes")
	}
	for _, id := range ids {
		definition, err := fetchSolarWindsAlertDefinitionRaw(conn, strings.TrimSpace(id))
		if !assert.NoError(t, err, id) {
			continue
		}
		var name, conditionType string
		_ = json.Unmarshal(definition["name"], &name)
		_ = json.Unmarshal(definition["conditionType"], &conditionType)
		var nodes []solarWindsFlatNode
		require.NoError(t, json.Unmarshal(definition["flatCondition"], &nodes))
		types := map[string]bool{}
		for _, node := range nodes {
			var nodeType string
			_ = json.Unmarshal(node.Value["type"], &nodeType)
			types[nodeType] = true
		}
		var sorted []string
		for nodeType := range types {
			sorted = append(sorted, nodeType)
		}
		sort.Strings(sorted)
		t.Logf("%s %q conditionType=%s nodes=%v", id, name, conditionType, sorted)
	}
	if path := os.Getenv("SWO_LIVE_DUMP"); path != "" && len(ids) > 0 {
		definition, err := fetchSolarWindsAlertDefinitionRaw(conn, strings.TrimSpace(ids[0]))
		require.NoError(t, err)
		raw, _ := json.MarshalIndent(definition, "", "  ")
		require.NoError(t, os.WriteFile(path, raw, 0o600))
	}
}

// Switches one alert off and back on through the real update document and checks
// the definition is otherwise identical after each write — actions, condition,
// delays and all. This is the proof that the read-to-input conversion is
// lossless for the alert's shape; setSolarWindsAlertEnabled runs the same
// comparison on every production write, and this test fails if it reports one.
func TestLiveSolarWindsSwitchOffAndOnLeavesTheAlertUnchanged(t *testing.T) {
	conn, _ := liveSolarWindsConn(t)
	alertID := os.Getenv("SWO_LIVE_WRITE_ALERT_ID")
	if alertID == "" {
		t.Skip("set SWO_LIVE_WRITE_ALERT_ID to a throwaway alert to run the live write test")
	}

	original, err := fetchSolarWindsAlertDefinitionRaw(conn, alertID)
	require.NoError(t, err)
	var wasEnabled bool
	require.NoError(t, json.Unmarshal(original["enabled"], &wasEnabled))

	// Flip, then flip back, so the alert ends as it started either way.
	for _, enable := range []bool{!wasEnabled, wasEnabled} {
		result, err := setSolarWindsAlertEnabled(conn, alertID, enable)
		require.NoError(t, err, "switching enabled=%v", enable)
		assert.Equal(t, !enable, result.Previous["enabled"])
	}

	final, err := fetchSolarWindsAlertDefinitionRaw(conn, alertID)
	require.NoError(t, err)
	require.NoError(t, solarWindsCheckOnlyEnabledChanged(original, final, wasEnabled),
		"after switching off and on, the alert must be exactly as it started")
}
