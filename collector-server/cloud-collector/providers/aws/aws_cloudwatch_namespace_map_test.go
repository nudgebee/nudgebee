package aws

import (
	"strings"
	"testing"
)

// Every lookup into serviceCloudwatchNamespaceMap uses strings.ToLower(ServiceName), so a key
// that differs from its own ServiceName is never found and that service silently gets no
// metrics. "amazonelasticcache" (vs AmazonElastiCache) did exactly that (NB-42730).
func TestServiceCloudwatchNamespaceMapKeysMatchServiceName(t *testing.T) {
	// "amazonrdspi" (AWS/PI) shares ServiceName AmazonRDS with the "amazonrds" entry, so no
	// lookup reaches it today either; tracked on #42730 rather than changed here.
	known := map[string]bool{"amazonrdspi": true}
	for key, ns := range serviceCloudwatchNamespaceMap {
		if known[key] {
			continue
		}
		if want := strings.ToLower(ns.ServiceName); key != want {
			t.Errorf("key %q never matches lookups for service %q; use %q", key, ns.ServiceName, want)
		}
	}
	if _, ok := serviceCloudwatchNamespaceMap[strings.ToLower(ServiceNameElastiCache)]; !ok {
		t.Errorf("no CloudWatch namespace entry for %s", ServiceNameElastiCache)
	}
}
