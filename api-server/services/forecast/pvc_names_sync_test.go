package forecast

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The app tells a claim's SLO row from a workload's by its name, with its own copy of
// this list (PVC_SCOPED_SLO_NAMES in cpuForecast.ts). A PVC-scoped preset added here and
// not there would show a claim's row as a workload's, and let a workload's dialog load
// and overwrite it.
func TestPVCScopedNames_MatchTheApp(t *testing.T) {
	src, err := os.ReadFile("../../../app/src/components/k8s/common/cpuForecast.ts")
	if os.IsNotExist(err) {
		t.Skip("the app is not in this checkout")
	}
	require.NoError(t, err)
	m := regexp.MustCompile(`PVC_SCOPED_SLO_NAMES = \[([^\]]*)\]`).FindStringSubmatch(string(src))
	require.NotNil(t, m, "cpuForecast.ts must define PVC_SCOPED_SLO_NAMES")
	var app []string
	for _, n := range strings.Split(m[1], ",") {
		if n = strings.Trim(strings.TrimSpace(n), `'"`); n != "" {
			app = append(app, n)
		}
	}
	assert.ElementsMatch(t, PVCScopedNames(), app)
}
