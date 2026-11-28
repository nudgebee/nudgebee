package azure

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"nudgebee/collector/cloud/providers"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

func TestIsAzureProviderNotRegistered(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"Microsoft.Security spelling", &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "Subscription Not Registered"}, true},
		{"ARM standard code", &azcore.ResponseError{StatusCode: http.StatusConflict, ErrorCode: "MissingSubscriptionRegistration"}, true},
		{"compact spelling", &azcore.ResponseError{StatusCode: http.StatusBadRequest, ErrorCode: "SubscriptionNotRegistered"}, true},
		{"wrapped", fmt.Errorf("failed to get pricings: %w", &azcore.ResponseError{ErrorCode: "Subscription Not Registered"}), true},
		{"access denied stays an error", &azcore.ResponseError{StatusCode: http.StatusForbidden, ErrorCode: "AuthorizationFailed"}, false},
		{"plain 404 stays an error", &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "ResourceNotFound"}, false},
		{"not a response error", errors.New("Subscription Not Registered"), false},
		{"nil", nil, false},
		{"typed nil", (*azcore.ResponseError)(nil), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isAzureProviderNotRegistered(tt.err); got != tt.want {
				t.Errorf("isAzureProviderNotRegistered() = %v, want %v", got, tt.want)
			}
		})
	}
}

// stubService overrides only what ListResources calls on a global service.
type stubService struct {
	azureService
	name      string
	resources []providers.Resource
	err       error
}

func (s *stubService) Name() string        { return s.name }
func (s *stubService) Scope() ServiceScope { return ServiceScopeGlobal }
func (s *stubService) GetResources(providers.CloudProviderContext, providers.Account, string) ([]providers.Resource, error) {
	return s.resources, s.err
}

func TestListResourcesSkipsUnregisteredProvider(t *testing.T) {
	notRegistered := fmt.Errorf("failed to get pricings: %w",
		&azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "Subscription Not Registered"})
	denied := &azcore.ResponseError{StatusCode: http.StatusForbidden, ErrorCode: "AuthorizationFailed"}
	vault := providers.Resource{Id: "/subscriptions/s/vaults/v", Name: "v", Type: "microsoft.keyvault/vaults"}

	tests := []struct {
		name           string
		failErr        error
		wantErr        bool
		wantIncomplete bool
	}{
		{name: "unregistered provider is skipped, not a sync error", failErr: notRegistered, wantIncomplete: true},
		{name: "access denied is still a sync error", failErr: denied, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &azureProvider{services: []azureService{
				&stubService{name: "microsoft.security/pricings", err: tt.failErr},
				&stubService{name: "microsoft.keyvault/vaults", resources: []providers.Resource{vault}},
			}}
			trackedCtx, tracker := providers.WithCrawlTracker(context.Background())

			got, err := p.ListResources(providers.NewCloudProviderContext(trackedCtx), providers.Account{}, providers.ListResourceRequest{})

			if (err != nil) != tt.wantErr {
				t.Fatalf("ListResources() error = %v, wantErr %v", err, tt.wantErr)
			}
			if len(got.Items) != 1 {
				t.Errorf("ListResources() returned %d items, want the other service's 1", len(got.Items))
			}
			if incomplete, _ := tracker.Incomplete(); incomplete != tt.wantIncomplete {
				t.Errorf("crawl incomplete = %v, want %v (archival must be skipped on a skipped service)", incomplete, tt.wantIncomplete)
			}
		})
	}
}
