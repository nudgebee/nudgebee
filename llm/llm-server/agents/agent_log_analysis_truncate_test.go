package agents

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/llm/security"
)

func TestTruncateText_MultipleLines(t *testing.T) {
	agent := LogAnalysisAgent{}
	ctx := security.NewRequestContextForSuperAdmin()

	// 100 numbered lines, each a few tokens.
	lines := make([]string, 100)
	for i := range lines {
		lines[i] = fmt.Sprintf("error %03d: something went wrong here", i)
	}
	text := strings.Join(lines, "\n")

	// A budget for some, not all, of the lines.
	result := agent.truncateText(ctx, text, 300, "fallback", "fallback")

	resultLines := strings.Split(result, "\n")
	assert.Less(t, len(resultLines), 100, "should have truncated some lines")

	// Both ends are kept — either can be the newest — and the middle is
	// replaced by one marker that counts what was dropped.
	assert.Equal(t, lines[0], resultLines[0])
	assert.Equal(t, lines[99], resultLines[len(resultLines)-1])
	markers := 0
	for _, line := range resultLines {
		if strings.HasPrefix(line, "[... ") {
			markers++
			assert.Equal(t, fmt.Sprintf("[... %d log lines omitted here to fit the model's context; the log's first and last lines are kept ...]", 100-(len(resultLines)-1)), line)
			continue
		}
		assert.Contains(t, lines, line, "every other line is an original line")
	}
	assert.Equal(t, 1, markers)
}

func TestTruncateText_SingleLineExceedsBudget(t *testing.T) {
	agent := LogAnalysisAgent{}
	ctx := security.NewRequestContextForSuperAdmin()

	// Single very long line
	longLine := strings.Repeat("error token ", 200)
	text := longLine

	// Budget too small for even this one line
	result := agent.truncateText(ctx, text, 5, "fallback", "fallback")

	// Should return empty string since the one line exceeds budget
	// (this is a known limitation — but it's better to verify the behavior)
	assert.Equal(t, "", result)
}

func TestTruncateText_AllLinesFit(t *testing.T) {
	agent := LogAnalysisAgent{}
	ctx := security.NewRequestContextForSuperAdmin()

	text := "line one\nline two\nline three"
	// Very large budget — nothing should be truncated
	result := agent.truncateText(ctx, text, 10000, "fallback", "fallback")

	assert.Equal(t, text, result)
}

func TestTruncateText_EmptyInput(t *testing.T) {
	agent := LogAnalysisAgent{}
	ctx := security.NewRequestContextForSuperAdmin()

	result := agent.truncateText(ctx, "", 100, "fallback", "fallback")
	assert.Equal(t, "", result)
}

// This test verifies the fix: previously errorLines were JSON-marshaled into
// compact form like ["line1","line2"] which has NO newlines. Splitting by "\n"
// gave a single element and truncation returned "". Now we join with "\n" first,
// so truncation works correctly on individual lines.
func TestTruncateText_SimulatesErrorLinesTruncation(t *testing.T) {
	agent := LogAnalysisAgent{}
	ctx := security.NewRequestContextForSuperAdmin()

	// Simulate real errorLines
	var errorLines []string
	for i := 0; i < 20; i++ {
		errorLines = append(errorLines, fmt.Sprintf(`{"asctime": "2025-04-24 14:46:%02d", "levelname": "ERROR", "message": "connection refused to database"}`, i))
	}

	// Join with newlines (the new approach)
	text := strings.Join(errorLines, "\n")

	// Budget enough for some lines
	result := agent.truncateText(ctx, text, 250, "fallback", "fallback")

	resultLines := strings.Split(result, "\n")
	assert.Less(t, len(resultLines), 20, "should truncate some lines")

	// Each returned line should be a complete original line (not cut mid-JSON)
	for _, line := range resultLines {
		if strings.HasPrefix(line, "[... ") {
			continue
		}
		assert.Contains(t, line, `"levelname": "ERROR"`, "each line should be a complete error entry")
	}
}

func TestTruncateText_BudgetTooSmallForMarkerKeepsTheStart(t *testing.T) {
	agent := LogAnalysisAgent{}
	ctx := security.NewRequestContextForSuperAdmin()
	text := strings.Repeat("error: x\n", 30) + "error: x"
	result := agent.truncateText(ctx, text, 40, "fallback", "fallback")
	assert.NotEmpty(t, result)
	assert.NotContains(t, result, "[... ")
	assert.True(t, strings.HasPrefix(text, result))
}

func TestTruncateText_MarkerNamesTheEndsKept(t *testing.T) {
	agent := LogAnalysisAgent{}
	ctx := security.NewRequestContextForSuperAdmin()
	// The first line alone is over half the budget, so only the end is kept.
	text := strings.Repeat("error token ", 200) + "\n" + strings.Repeat("error: x\n", 30) + "error: x"
	result := agent.truncateText(ctx, text, 300, "fallback", "fallback")
	lines := strings.Split(result, "\n")
	assert.Contains(t, lines[0], "the log's last lines are kept")
	assert.Equal(t, "error: x", lines[len(lines)-1])
}
