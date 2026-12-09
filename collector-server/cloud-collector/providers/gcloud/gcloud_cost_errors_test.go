package gcloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"nudgebee/collector/cloud/providers"
	"nudgebee/collector/cloud/providers/gcloud/models"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/googleapi"
)

func TestClassifyGcpBillingError(t *testing.T) {
	config := models.BillingConfig{ProjectID: "billing-proj", DatasetID: "billing_ds", TableID: "export_tbl"}
	probeOK := func() error { return nil }
	probeDenied := func() error { return &googleapi.Error{Code: 403, Message: "permission denied on project"} }
	probeNetwork := func() error { return errors.New("dial tcp: i/o timeout") }

	tests := []struct {
		name  string
		err   error
		probe func() error
		// want is the sentinel the result must match; nil means the error must
		// come back unclassified (it disconnects the account).
		want error
	}{
		{name: "403 access denied", err: &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "accessDenied"}}}, probe: probeOK, want: providers.ErrCostNotConfigured},
		{name: "404 table not found", err: &googleapi.Error{Code: 404, Errors: []googleapi.ErrorItem{{Reason: "notFound"}}}, probe: probeOK, want: providers.ErrCostNotConfigured},
		{name: "wrapped 403 still classified", err: fmt.Errorf("failed to execute any of the BigQuery query variants: %w", &googleapi.Error{Code: 403}), probe: probeOK, want: providers.ErrCostNotConfigured},
		{name: "failed job access denied", err: &bigquery.Error{Reason: "accessDenied"}, probe: probeOK, want: providers.ErrCostNotConfigured},
		{name: "403 quota exceeded is transient", err: &googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "quotaExceeded"}}}, probe: probeDenied, want: providers.ErrCostFetchFailedCredentialOK},
		{name: "429 is transient", err: &googleapi.Error{Code: 429}, probe: probeDenied, want: providers.ErrCostFetchFailedCredentialOK},
		{name: "503 is transient", err: &googleapi.Error{Code: 503}, probe: probeDenied, want: providers.ErrCostFetchFailedCredentialOK},
		{name: "400 bad query keeps connected but dead-letters", err: &googleapi.Error{Code: 400, Message: "Unrecognized name"}, probe: probeOK, want: providers.ErrCostFetchFailedCredentialOK},
		{name: "403 while project also denied disconnects", err: &googleapi.Error{Code: 403}, probe: probeDenied, want: nil},
		{name: "403 with probe network failure stays connected", err: &googleapi.Error{Code: 403}, probe: probeNetwork, want: providers.ErrCostFetchFailedCredentialOK},
		{name: "401 disconnects", err: &googleapi.Error{Code: 401}, probe: probeOK, want: nil},
		{name: "non-API error disconnects", err: errors.New("oauth2: cannot fetch token: invalid_grant"), probe: probeOK, want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyGcpBillingError(tt.err, config, "app-proj", tt.probe)
			if !errors.Is(got, tt.err) {
				t.Fatalf("original error must stay in the chain, got %v", got)
			}
			notConfigured := errors.Is(got, providers.ErrCostNotConfigured)
			credOK := errors.Is(got, providers.ErrCostFetchFailedCredentialOK)
			switch tt.want {
			case nil:
				if notConfigured || credOK {
					t.Fatalf("expected an unclassified error that disconnects the account, got %v", got)
				}
			case providers.ErrCostNotConfigured:
				if !notConfigured || credOK {
					t.Fatalf("expected ErrCostNotConfigured, got %v", got)
				}
			case providers.ErrCostFetchFailedCredentialOK:
				if !credOK || notConfigured {
					t.Fatalf("expected ErrCostFetchFailedCredentialOK, got %v", got)
				}
			}
		})
	}
}

func TestClassifyGcpBillingErrorTransientSkipsProbe(t *testing.T) {
	called := false
	probe := func() error { called = true; return nil }
	_ = classifyGcpBillingError(&googleapi.Error{Code: 503}, models.BillingConfig{}, "p", probe)
	if called {
		t.Fatal("a transient BigQuery error must not spend a probe call")
	}
}

// TestGetGcloudUsageReport_BillingDeniedKeepsAccountConnected covers the
// reported failure end to end inside the provider: the export is unreadable,
// the project is readable, so the sync reports "not configured" with the
// reason instead of a raw error.
func TestGetGcloudUsageReport_BillingDeniedKeepsAccountConnected(t *testing.T) {
	data, _ := json.Marshal(map[string]any{"billing_data": map[string]string{"dataset_name": "ds", "table_name": "tbl", "billing_project_id": "billing-proj"}})
	dataStr := string(data)
	account := providers.Account{AccountNumber: "app-proj", Data: &dataStr}

	origStream, origProbe := streamBigQueryBilling, probeGcpProjectAccess
	defer func() { streamBigQueryBilling, probeGcpProjectAccess = origStream, origProbe }()
	streamBigQueryBilling = mockStreamFromRows(nil, fmt.Errorf("failed to execute any of the BigQuery query variants: %w",
		&googleapi.Error{Code: 403, Errors: []googleapi.ErrorItem{{Reason: "accessDenied"}}}))
	probeGcpProjectAccess = func(providers.CloudProviderContext, providers.Account) error { return nil }

	_, err := getGcloudUsageReport(providers.NewCloudProviderContext(context.Background()), account, time.January, 2026)
	if !errors.Is(err, providers.ErrCostNotConfigured) {
		t.Fatalf("expected ErrCostNotConfigured, got %v", err)
	}
	want := "The service account can't read the BigQuery billing export billing-proj.ds.tbl (access denied)."
	if got := err.Error(); len(got) < len(want) || got[:len(want)] != want {
		t.Fatalf("Spends error should name the table and the fix, got %q", got)
	}
}
