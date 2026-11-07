package azure

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/collector/cloud/providers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// servePricePages serves price pages from a local server. Each page links to
// the next until pages runs out; pages < 0 links forever.
func servePricePages(t *testing.T, pages int) {
	t.Helper()
	var srv *httptest.Server
	served := 0
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		resp := RetailPricesResponse{Items: []RetailPriceItem{{MeterName: "meter"}}}
		if pages < 0 || served < pages {
			resp.NextPageLink = srv.URL + "/next"
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)

	orig := azureRetailPricesURL
	azureRetailPricesURL = srv.URL
	t.Cleanup(func() { azureRetailPricesURL = orig })
}

func TestFetchPricesReadsEveryPage(t *testing.T) {
	servePricePages(t, 7) // past the old silent 5-page cap
	pc := &PricingCache{prices: map[string]PriceEntry{}}

	items, err := pc.fetchPrices(providers.NewCloudProviderContext(context.Background()), "serviceName eq 'x'")
	require.NoError(t, err)
	assert.Len(t, items, 7, "a meter on a later page must still be found")
}

func TestFetchPricesFailsInsteadOfTruncating(t *testing.T) {
	servePricePages(t, -1)
	pc := &PricingCache{prices: map[string]PriceEntry{}}

	items, err := pc.fetchPrices(providers.NewCloudProviderContext(context.Background()), "serviceName eq 'x'")
	assert.Error(t, err, "a list cut short must not be priced as if it were complete")
	assert.Nil(t, items)
}
