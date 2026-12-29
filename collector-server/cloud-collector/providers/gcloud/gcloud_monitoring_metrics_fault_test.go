package gcloud

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A GCP credential failure used to reach the UI as an empty success: every
// per-metric query failed, the response carried `items: null` with HTTP 200, and
// the page said "No metrics yet" (#43824). The fault classification is what keeps
// that apart from a metric the project never emitted, so it is pinned here.
func TestIsMetricReadFault(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "no error", err: nil, want: false},
		{
			// The exact shape seen on test and prod: queryMetric wraps the gRPC
			// error, so the status has to be read through the wrapping.
			name: "wrapped Unauthenticated from ListTimeSeries",
			err: fmt.Errorf("failed to iterate time series: %w",
				status.Error(codes.Unauthenticated, "Request had invalid authentication credentials.")),
			want: true,
		},
		{
			name: "PermissionDenied — monitoring role missing",
			err:  status.Error(codes.PermissionDenied, "Permission 'monitoring.timeSeries.list' denied"),
			want: true,
		},
		{
			name: "ResourceExhausted — quota spent",
			err:  status.Error(codes.ResourceExhausted, "Quota exceeded for quota metric 'Time series queries'"),
			want: true,
		},
		{
			// status.Code resolves through %w (Code -> Convert -> FromError, which
			// uses errors.As), so the quota case survives queryMetric's wrapping.
			// Pinned because it is not obvious from status.Code's name.
			name: "wrapped ResourceExhausted",
			err: fmt.Errorf("failed to iterate time series: %w",
				status.Error(codes.ResourceExhausted, "Quota exceeded for quota metric 'Time series queries'")),
			want: true,
		},
		{
			name: "wrapped NotFound stays benign",
			err: fmt.Errorf("failed to iterate time series: %w",
				status.Error(codes.NotFound, "Could not find the requested metric type")),
			want: false,
		},
		{
			name: "googleapi 401 from a REST-based API",
			err:  &googleapi.Error{Code: 401, Message: "Invalid Credentials"},
			want: true,
		},
		{
			name: "credentials could not be resolved at all",
			err:  errors.New("google: could not find default credentials"),
			want: true,
		},
		{
			// Our default-metrics list is wider than what a project supports, so
			// a whole Cloud SQL query can come back NotFound with working
			// credentials. Reporting that as a failure would put a red banner on
			// healthy accounts.
			name: "NotFound — metric type absent in this project",
			err:  status.Error(codes.NotFound, "Could not find the requested metric type"),
			want: false,
		},
		{
			name: "InvalidArgument — filter the metric does not accept",
			err:  status.Error(codes.InvalidArgument, "The provided filter is invalid"),
			want: false,
		},
		{
			name: "Unavailable — transient, not a credential problem",
			err:  status.Error(codes.Unavailable, "backend unavailable"),
			want: false,
		},
		{
			name: "unrelated error",
			err:  errors.New("context deadline exceeded"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isMetricReadFault(tt.err))
		})
	}
}

// queryMetric wraps every failure with %w, and both the fault check and the
// benign-vs-fault log level read the code off the wrapped error. status.Code
// resolves through the wrapping — Code calls Convert, which calls FromError,
// which falls back to errors.As — but its name suggests a plain type assertion,
// so the property is pinned here: if a grpc-go upgrade ever drops it, every
// wrapped NotFound starts logging at Error and quota failures stop being faults.
func TestStatusCodeResolvesThroughWrapping(t *testing.T) {
	for _, code := range []codes.Code{codes.NotFound, codes.InvalidArgument, codes.ResourceExhausted, codes.Unauthenticated} {
		wrapped := fmt.Errorf("failed to iterate time series: %w", status.Error(code, "message"))
		assert.Equal(t, code, status.Code(wrapped), "status.Code must see through %%w for %s", code)
	}
}
