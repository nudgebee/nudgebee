package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// ScienceLogic SL1 can hold more devices than the value cap: the filter is applied
// on SL1, so a device past the cap can still be found. Other providers keep
// filtering locally only, and ES keeps sending its index pattern.
func TestLabelValuesProviderParams(t *testing.T) {
	assert.Equal(t, map[string]any{"filter": "Linux"}, labelValuesProviderParams("sciencelogic", "", "Linux", ""))
	assert.Equal(t, map[string]any{"metric_name": `sl1{device="FL1-Linux-02"}`},
		labelValuesProviderParams("sciencelogic", `sl1{device="FL1-Linux-02"}`, "", ""), "the device selector reaches SL1 intact")
	assert.Equal(t, map[string]any{"metric_name": "up"}, labelValuesProviderParams("prometheus", "up", "node", ""))
	assert.Equal(t, map[string]any{"metric_name": "metrics-*"}, labelValuesProviderParams("ES", "ignored", "x", "metrics-*"))
	assert.Empty(t, labelValuesProviderParams("prometheus", "", "node", ""))
}
