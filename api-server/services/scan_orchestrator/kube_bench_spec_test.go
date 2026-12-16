package scan_orchestrator

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKubeBenchSpecMounts(t *testing.T) {
	spec := ScannerCatalog["kube_bench_scan"].BuildSpec(ScanAccount{}, nil)

	volumes := map[string]bool{}
	for _, v := range spec.Volumes {
		volumes[v["name"].(string)] = true
		if hp, ok := v["hostPath"].(map[string]any); ok {
			assert.False(t, strings.HasPrefix(hp["path"].(string), "/opt/cni"),
				"/opt/cni is a dangling symlink on OpenShift nodes; mounting it stops the container from starting")
		}
	}
	require.NotEmpty(t, spec.VolumeMounts)
	for _, m := range spec.VolumeMounts {
		assert.True(t, volumes[m["name"].(string)], "mount %v has no volume", m["name"])
	}
}
