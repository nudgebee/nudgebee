package k8s

import (
	"log/slog"
	"nudgebee/runbook/internal/tasks/testutils"
	"testing"

	"nudgebee/runbook/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScanImageCandidateTask_Metadata(t *testing.T) {
	task := &ScanImageCandidateTask{}
	assert.Equal(t, "security.scan_image_candidate", task.GetName())
	assert.Contains(t, task.GetDescription(), "entrypoint never runs")

	schema := task.InputSchema()
	require.NotNil(t, schema)
	for _, field := range []string{"namespace", "workload", "image"} {
		assert.True(t, schema.Properties[field].Required, field)
	}
	assert.False(t, schema.Properties["baseline_image"].Required)
}

func TestScanImageCandidateTask_RequiresTheTarget(t *testing.T) {
	task := &ScanImageCandidateTask{}
	_, err := task.Execute(testutils.NewTestTaskContext("t", "a", "u", slog.Default()), map[string]any{"namespace": "ns", "workload": "web"})
	assert.ErrorContains(t, err, "required")

	_, err = task.Execute(testutils.NewTestTaskContext("t", "a", "u", slog.Default()), map[string]any{"namespace": "NS!", "workload": "web", "image": "a:1"})
	assert.ErrorContains(t, err, "invalid namespace")
}

func TestScanEndpoint(t *testing.T) {
	origAPI, origCron := config.Config.ServiceEndpoint, config.Config.ServiceCronEndpoint
	t.Cleanup(func() { config.Config.ServiceEndpoint, config.Config.ServiceCronEndpoint = origAPI, origCron })

	config.Config.ServiceEndpoint, config.Config.ServiceCronEndpoint = "http://api:8000/", ""
	assert.Equal(t, "http://api:8000", scanEndpoint())

	config.Config.ServiceCronEndpoint = "http://worker:8000/"
	assert.Equal(t, "http://worker:8000", scanEndpoint())
}
