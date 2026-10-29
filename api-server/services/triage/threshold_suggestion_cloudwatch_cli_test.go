package triage

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	cwStart = time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	cwEnd   = time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
)

// Windows CloudWatch agent counters carry "%" in the metric name. The allowlist this
// replaces turned any such name into "", so AWS rejected the call with
// "Invalid length for parameter MetricName, value: 0".
func TestBuildCloudWatchStatisticsCommandWindowsCounters(t *testing.T) {
	for _, metric := range []string{"LogicalDisk % Free Space", "Memory % Committed Bytes In Use"} {
		t.Run(metric, func(t *testing.T) {
			def := &AlertDefinition{MetricNamespace: "WindowsServer", MetricName: metric}
			cmd, err := buildCloudWatchStatisticsCommand(def, "Average", "us-east-1", nil, cwStart, cwEnd, 3600)
			require.NoError(t, err)

			assert.Equal(t,
				`aws cloudwatch get-metric-statistics --namespace 'WindowsServer' --metric-name '`+metric+`' --statistics 'Average'`+
					` --start-time '2026-10-22T00:00:00Z' --end-time '2026-10-29T00:00:00Z' --period 3600 --region 'us-east-1' --output json`,
				cmd)
		})
	}
}

// Dimensions go as JSON, quoted as one argument: the Name=..,Value=.. shorthand split
// on the spaces, commas and parentheses Windows dimensions carry, and the allowlist
// silently dropped such a dimension, which reads a different series.
func TestBuildCloudWatchStatisticsCommandDimensions(t *testing.T) {
	def := &AlertDefinition{MetricNamespace: "WindowsServer", MetricName: "LogicalDisk % Free Space"}
	dims := []map[string]string{
		{"InstanceId": "i-0abc", "objectname": "LogicalDisk"},
		{"instance": "C:", "ImageId": "ami-1 (windows, 2022)"},
	}
	cmd, err := buildCloudWatchStatisticsCommand(def, "Minimum", "eu-west-1", dims, cwStart, cwEnd, 300)
	require.NoError(t, err)

	assert.True(t, strings.HasSuffix(cmd,
		` --dimensions '[{"Name":"InstanceId","Value":"i-0abc"},{"Name":"objectname","Value":"LogicalDisk"},`+
			`{"Name":"ImageId","Value":"ami-1 (windows, 2022)"},{"Name":"instance","Value":"C:"}]' --output json`), cmd)
}

// A single quote inside a value closes and reopens the quoting, the form the
// collector's shlex split reads back as one literal argument (common.QuoteCommandArg).
func TestQuoteCliArg(t *testing.T) {
	assert.Equal(t, `'LogicalDisk % Free Space'`, quoteCliArg("LogicalDisk % Free Space"))
	assert.Equal(t, `'it'\''s'`, quoteCliArg("it's"))
	assert.Equal(t, `'$(rm -rf /); x'`, quoteCliArg("$(rm -rf /); x"), "no shell runs it, and quoting keeps it one argument anyway")
}

// What CloudWatch cannot take is not sent: the query is skipped with a reason, not
// sent with an empty or truncated value.
func TestBuildCloudWatchStatisticsCommandUnsupported(t *testing.T) {
	ok := AlertDefinition{MetricNamespace: "WindowsServer", MetricName: "LogicalDisk % Free Space"}
	cases := map[string]struct {
		def       AlertDefinition
		statistic string
		region    string
		dims      []map[string]string
	}{
		"empty metric name":              {AlertDefinition{MetricNamespace: "WindowsServer"}, "Average", "us-east-1", nil},
		"empty namespace":                {AlertDefinition{MetricName: "x"}, "Average", "us-east-1", nil},
		"metric name too long":           {AlertDefinition{MetricNamespace: "WindowsServer", MetricName: strings.Repeat("a", 256)}, "Average", "us-east-1", nil},
		"control character":              {AlertDefinition{MetricNamespace: "WindowsServer", MetricName: "bad\nname"}, "Average", "us-east-1", nil},
		"region outside its alphabet":    {ok, "Average", "us-east-1; x", nil},
		"statistic outside its alphabet": {ok, "Average --profile x", "us-east-1", nil},
		"empty dimension value":          {ok, "Average", "us-east-1", []map[string]string{{"instance": ""}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			def := tc.def
			_, err := buildCloudWatchStatisticsCommand(&def, tc.statistic, tc.region, tc.dims, cwStart, cwEnd, 3600)
			assert.ErrorIs(t, err, errMetricNameUnsupported)
		})
	}

	assert.Contains(t, plainReason(errMetricNameUnsupported), "does not accept")
}
