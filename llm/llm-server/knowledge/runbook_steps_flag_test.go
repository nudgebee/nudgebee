package knowledge

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func withRunbookStepsFlag(t *testing.T, fn func(feature, tenant, account string) (bool, error)) {
	t.Helper()
	old := runbookStepsFlagFn
	runbookStepsFlagFn = fn
	t.Cleanup(func() { runbookStepsFlagFn = old })
}

func TestRunbookStepsEnabled_OffUnlessAFlagRowEnablesIt(t *testing.T) {
	var gotFeature, gotTenant, gotAccount string
	withRunbookStepsFlag(t, func(feature, tenant, account string) (bool, error) {
		gotFeature, gotTenant, gotAccount = feature, tenant, account
		return false, nil
	})
	assert.False(t, RunbookStepsEnabled(slog.Default(), "tenant-1", "acct-1"), "no row, no section")
	assert.Equal(t, "NUBI_RUNBOOK_STEPS", gotFeature)
	assert.Equal(t, "tenant-1", gotTenant)
	assert.Equal(t, "acct-1", gotAccount)

	withRunbookStepsFlag(t, func(string, string, string) (bool, error) { return true, nil })
	assert.True(t, RunbookStepsEnabled(slog.Default(), "tenant-1", "acct-1"))
}

func TestRunbookStepsEnabled_FailsClosedOnAnErrorAndLogsIt(t *testing.T) {
	withRunbookStepsFlag(t, func(string, string, string) (bool, error) { return true, errors.New("db down") })
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))

	assert.False(t, RunbookStepsEnabled(logger, "tenant-1", "acct-1"))
	assert.True(t, strings.Contains(buf.String(), "db down") && strings.Contains(buf.String(), "NUBI_RUNBOOK_STEPS"), "the read error is logged: %s", buf.String())
}
