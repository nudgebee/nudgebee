package aws

import (
	"context"
	"errors"
	"testing"

	"nudgebee/collector/cloud/providers"

	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go/ptr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pagedListUsersIAMClient serves ListUsers as two pages, the way IAM does once
// an account has more users than one page holds.
type pagedListUsersIAMClient struct {
	*MockIAMClient
	secondPageErr error
}

func (m *pagedListUsersIAMClient) ListUsers(ctx context.Context, input *iam.ListUsersInput, optFns ...func(*iam.Options)) (*iam.ListUsersOutput, error) {
	if input.Marker == nil {
		return &iam.ListUsersOutput{
			Users:       []types.User{{UserName: ptr.String("first-page-user")}},
			IsTruncated: true,
			Marker:      ptr.String("page-2"),
		}, nil
	}
	if m.secondPageErr != nil {
		return nil, m.secondPageErr
	}
	return &iam.ListUsersOutput{
		Users: []types.User{{UserName: ptr.String("second-page-user")}},
	}, nil
}

func TestCheckUserMFAReachesUsersPastTheFirstPage(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	client := &pagedListUsersIAMClient{MockIAMClient: &MockIAMClient{
		ListMFADevicesOutput: &iam.ListMFADevicesOutput{},
	}}

	recs, err := checkUserMFA(client, ctx, providers.Account{})
	require.NoError(t, err)

	var flagged []string
	for _, rec := range recs {
		flagged = append(flagged, rec.ResourceId)
	}
	assert.ElementsMatch(t, []string{"first-page-user", "second-page-user"}, flagged,
		"a user on the second ListUsers page must get the same MFA check as one on the first")
}

// A failure on a later page must fail the check, not return the first page as
// if it were every user: runIAMChecks relies on the error to stop the sync from
// archiving findings for the users it never saw.
func TestCheckUserMFAFailsWhenALaterPageFails(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	client := &pagedListUsersIAMClient{
		MockIAMClient: &MockIAMClient{ListMFADevicesOutput: &iam.ListMFADevicesOutput{}},
		secondPageErr: errors.New("throttled: Rate exceeded"),
	}

	recs, err := checkUserMFA(client, ctx, providers.Account{})
	assert.Error(t, err)
	assert.Nil(t, recs)
}
