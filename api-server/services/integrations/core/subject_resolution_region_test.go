package core

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"

	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An alert about one region's copy of an application must not be pinned on another
// region's copy, however close the rest of the name is.
func TestDropRegionConflicts(t *testing.T) {
	tests := []struct {
		name        string
		alertTexts  []string
		answer      string
		wantKept    string
		wantDropped []string
	}{
		{
			name:        "other region's copy is dropped",
			alertTexts:  []string{"prod_ca_shop-web error rate above 5%"},
			answer:      "shop-web-eu",
			wantKept:    "",
			wantDropped: []string{"shop-web-eu"},
		},
		{
			name:       "same region is kept",
			alertTexts: []string{"prod_ca_shop-web error rate above 5%"},
			answer:     "shop-web-ca",
			wantKept:   "shop-web-ca",
		},
		{
			name:       "a name without a region code is kept",
			alertTexts: []string{"prod_ca_shop-web error rate above 5%"},
			answer:     "shop-web",
			wantKept:   "shop-web",
		},
		{
			name:       "an alert without a region code keeps every name",
			alertTexts: []string{"shop-web error rate above 5%"},
			answer:     "shop-web-eu",
			wantKept:   "shop-web-eu",
		},
		{
			name:        "only the other region's name leaves a multi-name answer",
			alertTexts:  []string{"prod_ca_shop-web error rate above 5%"},
			answer:      "shop-web-eu, shop-web-ca",
			wantKept:    "shop-web-ca",
			wantDropped: []string{"shop-web-eu"},
		},
		{
			name:       "an alert naming both regions keeps either",
			alertTexts: []string{"prod_ca_shop-web error rate above 5%", "https://apm.eu-west-2.example.com/app"},
			answer:     "shop-web-eu",
			wantKept:   "shop-web-eu",
		},
		{
			name:        "a cloud region name counts",
			alertTexts:  []string{"checkout latency", "us-east-1"},
			answer:      "checkout-eu",
			wantKept:    "",
			wantDropped: []string{"checkout-eu"},
		},
		{
			// "us" and "ca" are ordinary words in a sentence; only names are read.
			name:       "region words in prose are not region codes",
			alertTexts: []string{"Call us: the CA bundle on shop-web is expiring"},
			answer:     "shop-web-eu",
			wantKept:   "shop-web-eu",
		},
		{
			// "in" is left off the list: sign-in names no region.
			name:       "sign-in is not a region",
			alertTexts: []string{"sign-in-api error rate"},
			answer:     "sign-in-api-eu",
			wantKept:   "sign-in-api-eu",
		},
		{
			// "sg" is left off the list: AWS security-group ids start with sg-.
			name:       "a security-group id is not a region",
			alertTexts: []string{"inbound rule changed on sg-0a1b2c3d"},
			answer:     "shop-web-eu",
			wantKept:   "shop-web-eu",
		},
		{
			// "de" is left off the list: de-register names no region.
			name:       "de-register is not a region",
			alertTexts: []string{"targets failing to de-register from shop-lb"},
			answer:     "shop-web-eu",
			wantKept:   "shop-web-eu",
		},
		{
			name:        "codes are matched without regard to case",
			alertTexts:  []string{"PROD_CA_SHOP-WEB down"},
			answer:      "shop-web-eu",
			wantKept:    "",
			wantDropped: []string{"shop-web-eu"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			regions := map[string]bool{}
			for _, text := range tt.alertTexts {
				addRegionCodes(regions, text)
			}
			kept, dropped := dropRegionConflicts(tt.answer, regions)
			assert.Equal(t, tt.wantKept, kept)
			assert.Equal(t, tt.wantDropped, dropped)
		})
	}
}

// Labels Nudgebee wrote itself say what resolution did, not what the alert named.
func TestAlertRegionCodesSkipsNudgebeeLabels(t *testing.T) {
	regions := alertRegionCodes("shop-web down", "", "", map[string]string{
		"service.name":          "prod_ca_shop-web",
		"nb_llm_match":          "shop-web-eu",
		WorkloadCandidatesLabel: "x-uk-y",
	})
	assert.Equal(t, []string{"ca"}, sortedKeys(regions))
}

// serveExtractor answers every extractor call with answer and counts the calls.
func serveExtractor(t *testing.T, answer string) *atomic.Int32 {
	t.Helper()
	calls := &atomic.Int32{}
	serveLLM(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"status": "COMPLETED", "response": []string{answer}},
		})
	})
	return calls
}

// The reported case: the alert was routed to the EU cluster's account, its CA
// workload was not among the agent's options, and the agent named the EU copy.
func TestResolveSubjectNameViaAgent_RefusesAnotherRegionsWorkload(t *testing.T) {
	serveExtractor(t, "shop-web-eu")

	labels := map[string]string{"service.name": "prod_ca_shop-web"}
	name := ResolveSubjectNameViaAgent(newTestRequestContext(), "acct-1", "", "prod_ca_shop-web error rate above 5%", "", "", labels)

	assert.Equal(t, "", name)
	assert.Equal(t, "region_conflict", labels["nb_llm_match"])
	assert.Empty(t, labels["service"], "a refused name must not become the service label")
}

func TestResolveSubjectNameViaAgent_KeepsSameRegionName(t *testing.T) {
	serveExtractor(t, "shop-web-eu, shop-web-ca")

	labels := map[string]string{"service.name": "prod_ca_shop-web"}
	name := ResolveSubjectNameViaAgent(newTestRequestContext(), "acct-1", "", "prod_ca_shop-web error rate above 5%", "", "", labels)

	assert.Equal(t, "shop-web-ca", name)
	assert.Equal(t, "shop-web-ca", labels["nb_llm_match"])
	assert.Equal(t, "shop-web-ca", labels["service"])
}

// OSS refuses the learned-mapping lookup for a caller with no tenant
// (subject_resolution: tenantId is empty), so the two tests below, which
// expect that lookup to run, use a tenant-scoped caller.
func newTenantTestRequestContext(t *testing.T) *security.RequestContext {
	t.Helper()
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"tenant-1","Roles":["tenant_admin"]}`), &sc))
	return security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
}

// A learned title->service row is how a wrong pick would repeat on every later
// firing without the agent being asked. One in another region is not reused.
func TestResolveSubjectNameViaAgent_LearnedServiceInAnotherRegionAsksAgent(t *testing.T) {
	mock := stopAtDatabase(t)
	mock.ExpectQuery(`SELECT services FROM webhook_subject_mappings`).
		WillReturnRows(sqlmock.NewRows([]string{"services"}).AddRow("shop-web-eu"))
	calls := serveExtractor(t, "Not Found")

	labels := map[string]string{"service.name": "prod_ca_shop-web"}
	name := ResolveSubjectNameViaAgent(newTenantTestRequestContext(t), "acct-1", "", "prod_ca_shop-web error rate above 5%", "", "", labels)

	assert.Equal(t, "", name)
	assert.Equal(t, int32(1), calls.Load(), "the agent must be asked instead")
	assert.Equal(t, "not_found", labels["nb_llm_match"])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestResolveSubjectNameViaAgent_LearnedServiceInSameRegionSkipsAgent(t *testing.T) {
	mock := stopAtDatabase(t)
	mock.ExpectQuery(`SELECT services FROM webhook_subject_mappings`).
		WillReturnRows(sqlmock.NewRows([]string{"services"}).AddRow("shop-web-ca"))
	calls := serveExtractor(t, "Not Found")

	labels := map[string]string{"service.name": "prod_ca_shop-web"}
	name := ResolveSubjectNameViaAgent(newTenantTestRequestContext(t), "acct-1", "", "prod_ca_shop-web error rate above 5%", "", "", labels)

	assert.Equal(t, "shop-web-ca", name)
	assert.Equal(t, int32(0), calls.Load())
	assert.Equal(t, "skipped_learned_mapping", labels["nb_llm_match"])
	require.NoError(t, mock.ExpectationsWereMet())
}
