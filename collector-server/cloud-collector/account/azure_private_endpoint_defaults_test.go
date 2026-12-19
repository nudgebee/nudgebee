package account

import (
	"slices"
	"testing"
)

// Private endpoints are collected by default so the KG can place a PaaS
// resource's private callers (#43472), and they have real metrics, so they must
// not sit on the "no metrics" denylist.
func TestAzurePrivateEndpointsCollectedWithMetrics(t *testing.T) {
	const pe = "microsoft.network/privateendpoints"
	if !slices.Contains(providerDefaultServices["azure"], pe) {
		t.Errorf("%s is not in the Azure default services", pe)
	}
	if _, metricless := metriclessServiceNames[pe]; metricless {
		t.Errorf("%s is on the metricless denylist, but it has metrics", pe)
	}
}
