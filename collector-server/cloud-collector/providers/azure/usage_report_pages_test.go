package azure

import (
	"context"
	"errors"
	"nudgebee/collector/cloud/providers"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/costmanagement/armcostmanagement"
)

// TestFollowAzureUsagePages_PageErrorFailsReport pins #43333: a page that
// cannot be fetched fails the report instead of returning the rows read so
// far, which the sync would store in place of the complete month.
func TestFollowAzureUsagePages_PageErrorFailsReport(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	pageErr := errors.New("connection reset")
	calls := 0
	fetch := func(link string) (*armcostmanagement.QueryProperties, error) {
		calls++
		if link == "page2" {
			return &armcostmanagement.QueryProperties{NextLink: to.Ptr("page3")}, nil
		}
		return nil, pageErr
	}
	appended := 0
	err := followAzureUsagePages(ctx, "page2", "sub", fetch, func(*armcostmanagement.QueryProperties) { appended++ })

	if err == nil {
		t.Fatal("expected an error when a page fails, got nil")
	}
	if !errors.Is(err, pageErr) {
		t.Errorf("error should wrap the page error, got %v", err)
	}
	if !errors.Is(err, providers.ErrCostFetchFailedCredentialOK) {
		t.Errorf("error should carry ErrCostFetchFailedCredentialOK so the account stays connected, got %v", err)
	}
	if calls != 2 || appended != 1 {
		t.Errorf("calls=%d appended=%d, want 2 and 1", calls, appended)
	}
}

func TestFollowAzureUsagePages_AllPagesRead(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	pages := map[string]*armcostmanagement.QueryProperties{
		"page2": {NextLink: to.Ptr("page3")},
		"page3": {NextLink: to.Ptr("")},
	}
	fetch := func(link string) (*armcostmanagement.QueryProperties, error) { return pages[link], nil }
	appended := 0
	if err := followAzureUsagePages(ctx, "page2", "sub", fetch, func(*armcostmanagement.QueryProperties) { appended++ }); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if appended != 2 {
		t.Errorf("appended=%d, want 2", appended)
	}
}
