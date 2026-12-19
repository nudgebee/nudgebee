package triage

import (
	"testing"

	"nudgebee/services/internal/database/models"

	"github.com/stretchr/testify/assert"
)

func TestIncidentMemberKey(t *testing.T) {
	s := func(v string) *string { return &v }
	pullAlert := s("image_pull_backoff_reporter")

	tests := []struct {
		name string
		ev   *models.Event
		want string
	}{
		{"nil event", nil, ""},
		{"no alert name", &models.Event{SubjectName: s("api")}, ""},
		{"no subject", &models.Event{AggregationKey: pullAlert}, ""},
		{
			"owner wins over pod name",
			&models.Event{AggregationKey: pullAlert, SubjectNamespace: s("prod"), SubjectName: s("api-5f9b6546bf-rv4vp"), SubjectOwner: s("api")},
			"image_pull_backoff_reporter|prod|api",
		},
		{
			"pod name with no owner reduces to the workload",
			&models.Event{AggregationKey: pullAlert, SubjectNamespace: s("prod"), SubjectName: s("api-5f9b6546bf-rv4vp")},
			"image_pull_backoff_reporter|prod|api",
		},
		{
			"replica set owner reduces to the workload",
			&models.Event{AggregationKey: pullAlert, SubjectNamespace: s("prod"), SubjectOwner: s("api-5f9b6546bf")},
			"image_pull_backoff_reporter|prod|api",
		},
		{
			"case and spaces do not split a member",
			&models.Event{AggregationKey: s(" KubePodNotReady "), SubjectNamespace: s("Prod"), SubjectName: s(" API ")},
			"kubepodnotready|prod|api",
		},
		{
			"non kubernetes subject stays as it is",
			&models.Event{AggregationKey: s("HighCPU"), SubjectName: s("i-0abc1234")},
			"highcpu||i-0abc1234",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, incidentMemberKey(tt.ev))
		})
	}
}

// Two pods of one workload must collapse, and two workloads must not.
func TestIncidentMemberKey_PodsOfOneJobCollapse(t *testing.T) {
	s := func(v string) *string { return &v }
	key := func(pod string) string {
		return incidentMemberKey(&models.Event{AggregationKey: s("image_pull_backoff_reporter"), SubjectNamespace: s("oss"), SubjectName: s(pod)})
	}
	assert.Equal(t, key("api-5f9b6546bf-rv4vp"), key("api-5f9b6546bf-g6lzl"))
	assert.NotEqual(t, key("api-5f9b6546bf-rv4vp"), key("worker-5f9b6546bf-rv4vp"))
	assert.Equal(t, key("trivy-image-scan-18b6c965-472zv"), key("trivy-image-scan-6453f4d6-j5bd6"))
}

func TestIncidentTitle(t *testing.T) {
	s := func(v string) *string { return &v }
	tests := []struct {
		name string
		row  incidentRow
		want string
	}{
		{"adds the workload to a generic title", incidentRow{Title: s("Pod has been in a non-ready state."), SubjectName: s("notifications-5f9b6546bf-rv4vp")}, "Pod has been in a non-ready state: notifications"},
		{"owner wins", incidentRow{Title: s("Rollout is not progressing"), SubjectName: s("x"), SubjectOwner: s("api")}, "Rollout is not progressing: api"},
		{"does not repeat a named workload", incidentRow{Title: s("High 5xx rate for app-dev in prod"), SubjectName: s("app-dev")}, "High 5xx rate for app-dev in prod"},
		{"falls back to the alert name", incidentRow{AggregationKey: s("HighCPU"), SubjectName: s("db-1")}, "HighCPU: db-1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, incidentTitle(tt.row))
		})
	}
}
