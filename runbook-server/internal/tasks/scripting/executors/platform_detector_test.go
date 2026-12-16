package executors

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// A failed lookup must not be remembered: that would pin UID 1000 on OpenShift
// until the server restarts. A successful one is looked up only once.
func TestPlatformDetectorKeepsOnlySuccessfulLookups(t *testing.T) {
	client := fake.NewSimpleClientset()
	fakeDiscovery := client.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDiscovery.Resources = []*metav1.APIResourceList{{
		GroupVersion: "security.openshift.io/v1",
		APIResources: []metav1.APIResource{{Name: "securitycontextconstraints"}},
	}}
	lookups := 0
	unavailable := errors.New("api server unavailable")
	client.PrependReactor("get", "resource", func(ktesting.Action) (bool, runtime.Object, error) {
		lookups++
		if lookups == 1 {
			return true, nil, unavailable
		}
		return false, nil, nil
	})

	detector := &platformDetector{}
	_, err := detector.isOpenShift(fakeDiscovery)
	require.ErrorIs(t, err, unavailable)

	for range 3 {
		openShift, err := detector.isOpenShift(fakeDiscovery)
		require.NoError(t, err)
		require.True(t, openShift)
	}
	require.Equal(t, 2, lookups)
}
