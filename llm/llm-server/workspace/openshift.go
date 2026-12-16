package workspace

import (
	"slices"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
)

// platformDetector remembers whether the cluster is OpenShift. A failed lookup
// is not kept, so the next workspace creation tries again.
type platformDetector struct {
	openShift atomic.Pointer[bool]
}

// clusterPlatform is shared because a Kubernetes client is built for every call.
var clusterPlatform = &platformDetector{}

func (d *platformDetector) isOpenShift(client discovery.ServerResourcesInterface) (bool, error) {
	if known := d.openShift.Load(); known != nil {
		return *known, nil
	}
	resources, err := client.ServerResourcesForGroupVersion("security.openshift.io/v1")
	if err != nil && !errors.IsNotFound(err) {
		return false, err
	}
	openShift := err == nil && resources != nil && slices.ContainsFunc(resources.APIResources, func(r metav1.APIResource) bool {
		return r.Name == "securitycontextconstraints"
	})
	d.openShift.Store(&openShift)
	return openShift, nil
}
