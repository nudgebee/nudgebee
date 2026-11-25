package aws

import (
	"context"
	"errors"
	"nudgebee/collector/cloud/providers"
	"os"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/securityhub/types"
	"github.com/stretchr/testify/assert"
)

func TestGetSecurityHubRecommendations(t *testing.T) {
	if os.Getenv("AWS_ACCESS_KEY_ID") == "" {
		t.Skip("Skipping integration test that requires AWS credentials")
	}
	securityHub, exists := GetAwsService("SecurityHub")
	assert.True(t, exists)
	recommendations, err := securityHub.GetRecommendations(providers.NewCloudProviderContext(context.Background()), providers.Account{
		AccountNumber: testAWSAccountNumber,
	}, providers.ListRecommendationsRequest{}, []providers.Resource{})
	assert.Nil(t, err)
	assert.NotNil(t, recommendations)
}

func TestActionableFindingsInput(t *testing.T) {
	in := actionableFindingsInput()
	assert.Equal(t, int32(100), *in.MaxResults)

	values := func(fs []types.StringFilter) []string {
		out := []string{}
		for _, f := range fs {
			assert.Equal(t, types.StringFilterComparisonEquals, f.Comparison)
			out = append(out, *f.Value)
		}
		return out
	}
	assert.Equal(t, []string{"ACTIVE"}, values(in.Filters.RecordState))
	assert.ElementsMatch(t, []string{"NEW", "NOTIFIED"}, values(in.Filters.WorkflowStatus))
	// Findings without a Compliance block must not be filtered on the server.
	assert.Empty(t, in.Filters.ComplianceStatus)
}

func TestIsActionableFinding(t *testing.T) {
	cases := []struct {
		name    string
		finding types.AwsSecurityFinding
		want    bool
	}{
		{"no compliance block (GuardDuty, Inspector, Health)", types.AwsSecurityFinding{}, true},
		{"failed control", types.AwsSecurityFinding{Compliance: &types.Compliance{Status: types.ComplianceStatusFailed}}, true},
		{"warning control", types.AwsSecurityFinding{Compliance: &types.Compliance{Status: types.ComplianceStatusWarning}}, true},
		{"not available control", types.AwsSecurityFinding{Compliance: &types.Compliance{Status: types.ComplianceStatusNotAvailable}}, true},
		{"passed control", types.AwsSecurityFinding{Compliance: &types.Compliance{Status: types.ComplianceStatusPassed}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isActionableFinding(c.finding))
		})
	}
}

func TestCountingRetryerCountsRetries(t *testing.T) {
	var retries atomic.Int64
	r := countingRetryer{RetryerV2: retry.NewStandard(), retries: &retries}
	for i := 1; i <= 3; i++ {
		_, err := r.RetryDelay(i, errors.New("throttled"))
		assert.NoError(t, err)
	}
	assert.Equal(t, int64(3), retries.Load())
}
