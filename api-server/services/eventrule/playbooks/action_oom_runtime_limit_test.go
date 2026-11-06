package playbooks

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envVar(name, value string) map[string]any { return map[string]any{"name": name, "value": value} }

func TestRuntimeHeapLimitAgainstContainerLimit(t *testing.T) {
	const limit500Mi = 500 * mib
	cases := []struct {
		name      string
		container map[string]any
		limit     float64
		row       string // expected value of the single row, "" for no row
		severity  string // expected severity of the single insight, "" for none
		insight   string
	}{
		{
			// workflow-server on dev: the Helm chart sets GOMEMLIMIT to 90% of the limit.
			name:      "Go capped below the limit",
			container: map[string]any{"env": []any{envVar("GOMEMLIMIT", "450MiB")}},
			limit:     limit500Mi,
			row:       "GOMEMLIMIT=450MiB (90% of the container limit)",
			severity:  "INFO",
			insight:   "memory the runtime could not free",
		},
		{
			name:      "Go capped at the limit",
			container: map[string]any{"env": []any{envVar("GOMEMLIMIT", "500MiB")}},
			limit:     limit500Mi,
			row:       "GOMEMLIMIT=500MiB (100% of the container limit)",
			severity:  "HIGH",
			insight:   "allowed to grow past the limit",
		},
		{
			name:      "JVM -Xmx above the limit, from JAVA_TOOL_OPTIONS",
			container: map[string]any{"env": []any{envVar("JAVA_TOOL_OPTIONS", "-XX:+UseG1GC -Xmx1g")}},
			limit:     768 * mib,
			row:       "-Xmx1g in JAVA_TOOL_OPTIONS (133% of the container limit)",
			severity:  "HIGH",
		},
		{
			name:      "JVM MaxRAMPercentage leaving little non-heap room, from args",
			container: map[string]any{"command": []any{"java"}, "args": []any{"-XX:MaxRAMPercentage=90.0", "-jar", "app.jar"}},
			limit:     limit500Mi,
			row:       "-XX:MaxRAMPercentage=90.0 in the command (90% of the container limit)",
			severity:  "MEDIUM",
			insight:   "outside what this setting caps",
		},
		{
			name:      "Node old space at the limit, from NODE_OPTIONS",
			container: map[string]any{"env": []any{envVar("NODE_OPTIONS", "--max-old-space-size=512")}},
			limit:     512 * mib,
			row:       "--max-old-space-size=512 in NODE_OPTIONS (100% of the container limit)",
			severity:  "HIGH",
		},
		{
			name:      ".NET hard limit is hexadecimal",
			container: map[string]any{"env": []any{envVar("DOTNET_GCHeapHardLimit", "0x1F400000")}}, // 500 MiB
			limit:     limit500Mi,
			row:       "DOTNET_GCHeapHardLimit=0x1F400000 (100% of the container limit)",
			severity:  "HIGH",
		},
		{
			name: "value from a ConfigMap is named, not guessed",
			container: map[string]any{"env": []any{map[string]any{
				"name":       "GOMEMLIMIT",
				"value_from": map[string]any{"config_map_key_ref": map[string]any{"name": "cfg", "key": "mem"}},
			}}},
			limit: limit500Mi,
			row:   "GOMEMLIMIT (value set from a ConfigMap; not read)",
		},
		{
			name:      "no limit on the container: the setting is listed, not judged",
			container: map[string]any{"env": []any{envVar("GOMEMLIMIT", "450MiB")}},
			row:       "GOMEMLIMIT=450MiB",
		},
		{name: "GOMEMLIMIT=off is no cap", container: map[string]any{"env": []any{envVar("GOMEMLIMIT", "off")}}, limit: limit500Mi},
		{
			// Python, or a JVM sizing itself from the container: nothing to say.
			name:      "no runtime setting present",
			container: map[string]any{"command": []any{"python", "app.py"}, "env": []any{envVar("LOG_LEVEL", "info")}},
			limit:     limit500Mi,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, insights := runtimeHeapLimitRowsAndInsights(tc.container, tc.limit)
			if tc.row == "" {
				assert.Empty(t, rows)
				assert.Empty(t, insights)
				return
			}
			require.Len(t, rows, 1)
			assert.Equal(t, tc.row, rows[0][1])
			if tc.severity == "" {
				assert.Empty(t, insights)
				return
			}
			require.Len(t, insights, 1)
			assert.Equal(t, tc.severity, insights[0].Severity)
			assert.Contains(t, insights[0].Message, tc.insight)
		})
	}
}

// The command line overrides JAVA_TOOL_OPTIONS, and _JAVA_OPTIONS overrides the
// command line. JAVA_OPTS is read only by launch scripts and is ignored.
func TestRuntimeHeapLimitFollowsJVMPrecedence(t *testing.T) {
	tool := map[string]any{"command": []any{"java", "-Xmx400m", "-jar", "app.jar"}, "env": []any{envVar("JAVA_TOOL_OPTIONS", "-Xmx1g")}}
	rows, _ := runtimeHeapLimitRowsAndInsights(tool, 500*mib)
	require.Len(t, rows, 1)
	assert.Equal(t, "-Xmx400m in the command (80% of the container limit)", rows[0][1])

	override := map[string]any{"command": []any{"java", "-Xmx400m"}, "env": []any{envVar("_JAVA_OPTIONS", "-Xmx600m")}}
	rows, _ = runtimeHeapLimitRowsAndInsights(override, 500*mib)
	require.Len(t, rows, 1)
	assert.Equal(t, "-Xmx600m in _JAVA_OPTIONS (120% of the container limit)", rows[0][1])

	rows, _ = runtimeHeapLimitRowsAndInsights(map[string]any{"env": []any{envVar("JAVA_OPTS", "-Xmx900m")}}, 500*mib)
	assert.Empty(t, rows)
}

func TestRuntimeHeapLimitNodeCommandOverridesNodeOptions(t *testing.T) {
	c := map[string]any{"command": []any{"node", "--max-old-space-size=256", "server.js"}, "env": []any{envVar("NODE_OPTIONS", "--max-old-space-size=4096")}}
	rows, _ := runtimeHeapLimitRowsAndInsights(c, 512*mib)
	require.Len(t, rows, 1)
	assert.Equal(t, "--max-old-space-size=256 in the command (50% of the container limit)", rows[0][1])
}

func TestGoMemLimitParsing(t *testing.T) {
	_, ok := parseGoMemLimit("1.5GiB")
	assert.False(t, ok, "the Go runtime rejects decimals")
	_, ok = parseGoMemLimit("9223372036854775807")
	assert.False(t, ok, "math.MaxInt64 means no limit")
	b, ok := parseGoMemLimit("450MiB")
	assert.True(t, ok)
	assert.Equal(t, float64(450*mib), b)
}

// The JVM takes the last -Xmx on its command line; the card reports that one.
func TestRuntimeHeapLimitReportsTheLastXmx(t *testing.T) {
	rows, _ := runtimeHeapLimitRowsAndInsights(map[string]any{"args": []any{"-Xmx256m", "-Xmx512m"}}, 1024*mib)
	require.Len(t, rows, 1)
	assert.Equal(t, "-Xmx512m in the command (50% of the container limit)", rows[0][1])
}

// 99.6% prints as 100%, so it must also be judged as at the limit.
func TestRuntimeHeapLimitJudgesTheRoundedFigure(t *testing.T) {
	_, insights := runtimeHeapLimitRowsAndInsights(map[string]any{"env": []any{envVar("GOMEMLIMIT", "498MiB")}}, 500*mib)
	require.Len(t, insights, 1)
	assert.Equal(t, "HIGH", insights[0].Severity)
	assert.Contains(t, insights[0].Message, "100%")
}
