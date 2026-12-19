package aws

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"nudgebee/collector/cloud/config"
	"nudgebee/collector/cloud/providers"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusingSts answers sts:AssumeRole with AWS's AccessDenied, the way AWS does
// once the account's role is deleted, and fails anything else so a test notices
// a call it did not expect.
func refusingSts(t *testing.T) *atomic.Int32 {
	t.Helper()
	// Regions are read concurrently, so the handler runs on several goroutines.
	var calls atomic.Int32
	pointAwsSdkAt(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/xml")
		if !strings.Contains(string(body), "Action=AssumeRole") {
			t.Errorf("unexpected AWS call after the role was refused: %s", body)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>`+
			testAssumeRoleReply+`</Message></Error><RequestId>example</RequestId></ErrorResponse>`)
	}))
	return &calls
}

// alarmsOnlyEvents turns on CloudWatch alarm polling and off CloudTrail, the
// configuration the events sync runs with, for the duration of the test.
func alarmsOnlyEvents(t *testing.T) {
	t.Helper()
	alarms, trail := config.Config.CloudCollectorServerEventCloudWatchAlarmEnabled, config.Config.CloudCollectorServerEventCloudTrailEnabled
	config.Config.CloudCollectorServerEventCloudWatchAlarmEnabled = true
	config.Config.CloudCollectorServerEventCloudTrailEnabled = false
	t.Cleanup(func() {
		config.Config.CloudCollectorServerEventCloudWatchAlarmEnabled = alarms
		config.Config.CloudCollectorServerEventCloudTrailEnabled = trail
	})
}

// TestListEventsFailsWhenTheRoleIsRefused is #43657: with the account's role
// deleted, every region's alarm read failed, each failure was only logged, and
// the poll reported success with no events. The account then showed Events
// Connected and the events window moved past alarms it never read.
func TestListEventsFailsWhenTheRoleIsRefused(t *testing.T) {
	calls := refusingSts(t)
	alarmsOnlyEvents(t)
	data := `{"regions":["us-east-1","eu-west-1"]}`
	account := providers.Account{
		AccountNumber: "444455556666",
		CloudProvider: "aws",
		AssumeRole:    aws.String(testRoleArn),
		Data:          &data,
	}

	resp, err := (&awsProvider{}).ListEvents(providers.NewCloudProviderContext(context.Background()), account, providers.ListEventRequest{})

	require.Error(t, err, "a poll that could read no region must not report an empty success")
	assert.Empty(t, resp.Items)
	assert.Nil(t, resp.Ongoing, "an unread poll must not hand back a snapshot that would end stored firings")
	assert.Equal(t, int32(2), calls.Load(), "each configured region should have tried to assume the role")

	_, refused := assumeRoleRefusal(err)
	assert.True(t, refused, "the refused AssumeRole must stay reachable in the error: %v", err)
	assert.Contains(t, err.Error(), "AWS refused the request to assume the IAM role "+testRoleArn,
		"the Events error column should say what is wrong in plain language")
	// isAuthFailure, which backs the account off and acknowledges the job, keys
	// on this code.
	var apiErr smithy.APIError
	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, "AccessDenied", apiErr.ErrorCode())
}

func TestNoAlarmRegionReadError(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: cloudwatch:DescribeAlarms"}
	unreachable := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}

	t.Run("one region read is enough", func(t *testing.T) {
		err := noAlarmRegionReadError(3, 1, map[string]error{"eu-west-1": denied, "ap-south-1": denied})
		assert.NoError(t, err, "an account whose policy denies some regions keeps the alarms from the rest")
	})

	t.Run("no regions to read is not a failure", func(t *testing.T) {
		assert.NoError(t, noAlarmRegionReadError(0, 0, nil))
	})

	t.Run("no region read is a failure", func(t *testing.T) {
		err := noAlarmRegionReadError(2, 0, map[string]error{"us-east-1": denied, "eu-west-1": denied})
		require.Error(t, err)
		assert.True(t, errors.Is(err, denied))
		assert.Contains(t, err.Error(), "any of the account's 2 region(s); eu-west-1 failed")
	})

	t.Run("the error to act on beats a skipped region", func(t *testing.T) {
		require.NotEqual(t, regionSkipNone, classifyRegionSkip(unreachable), "test premise: a dial timeout is a skip")
		err := noAlarmRegionReadError(2, 0, map[string]error{"ap-east-1": unreachable, "us-east-1": denied})
		require.Error(t, err)
		assert.True(t, errors.Is(err, denied), "got %v", err)
	})

	t.Run("regions set aside without an error still fail the poll", func(t *testing.T) {
		err := noAlarmRegionReadError(2, 0, map[string]error{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "any of the account's 2 region(s)")
	})
}

// TestListEventsKeepsCloudTrailWhenAlarmsAreUnreadable: with CloudTrail on and
// readable, the credential works and the poll read something, so alarms that
// are denied in every region must not throw the CloudTrail events away on every
// poll. With CloudTrail off the same denial is the whole poll, and fails it.
func TestListEventsKeepsCloudTrailWhenAlarmsAreUnreadable(t *testing.T) {
	pointAwsSdkAt(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("X-Amz-Target"), "CloudTrail") {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			_, _ = io.WriteString(w, `{"Events":[]}`)
			return
		}
		// Every other call is CloudWatch's DescribeAlarms, refused with a 403. Its
		// body is not in the CBOR CloudWatch speaks; any failure fails the region.
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>not authorized to perform: cloudwatch:DescribeAlarms</Message></Error><RequestId>example</RequestId></ErrorResponse>`)
	}))
	data := `{"regions":["us-east-1","eu-west-1"]}`
	account := providers.Account{AccountNumber: "210987654321", CloudProvider: "aws", Data: &data}
	ctx := providers.NewCloudProviderContext(context.Background())

	t.Run("cloudtrail on: the poll succeeds without an alarm snapshot", func(t *testing.T) {
		alarmsOnlyEvents(t)
		config.Config.CloudCollectorServerEventCloudTrailEnabled = true
		resp, err := (&awsProvider{}).ListEvents(ctx, account, providers.ListEventRequest{})
		require.NoError(t, err)
		assert.Nil(t, resp.Ongoing, "no region was read, so nothing may be ended")
	})

	t.Run("cloudtrail off: the poll fails", func(t *testing.T) {
		alarmsOnlyEvents(t)
		_, err := (&awsProvider{}).ListEvents(ctx, account, providers.ListEventRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cloudwatch alarms could not be read in any of the account's 2 region(s)")
	})
}
