package reports

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func at(day, hour, minute int) time.Time {
	return time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC)
}

func TestDueSlotDate(t *testing.T) {
	cases := []struct {
		name     string
		now      time.Time
		sendHour int
		wantDue  bool
		wantDate time.Time
	}{
		{"at the hour", at(11, 5, 0), 5, true, at(11, 0, 0)},
		{"before the hour, yesterday's slot long gone", at(11, 4, 59), 5, false, time.Time{}},
		{"caught up within six hours", at(11, 10, 59), 5, true, at(11, 0, 0)},
		{"six hours later is too late", at(11, 11, 0), 5, false, time.Time{}},
		{"a late hour is caught up after midnight", at(12, 0, 30), 23, true, at(11, 0, 0)},
		{"a late hour's window ends the next morning", at(12, 5, 0), 23, false, time.Time{}},
		{"midnight slot", at(12, 0, 0), 0, true, at(12, 0, 0)},
		{"another timezone's clock still reads UTC", at(11, 14, 10).In(time.FixedZone("IST", 19800)), 14, true, at(11, 0, 0)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, due := dueSlotDate(c.now, c.sendHour)
			assert.Equal(t, c.wantDue, due)
			if c.wantDue {
				assert.True(t, c.wantDate.Equal(got), "got %s, want %s", got, c.wantDate)
			}
		})
	}
}

func TestSanitizeDailyEmailSubjectPrefix(t *testing.T) {
	assert.Equal(t, "[Prod EU]", SanitizeDailyEmailSubjectPrefix("  [Prod EU]  "))
	assert.Equal(t, "[Prod]Bcc: x", SanitizeDailyEmailSubjectPrefix("[Prod]\r\nBcc: x"))
	assert.Equal(t, "", SanitizeDailyEmailSubjectPrefix("\t\n"))
}

func TestValidateDailyEmailSettings(t *testing.T) {
	s, err := validateDailyEmailSettings(DailyEmailSettings{SendHourUTC: 14, SubjectPrefix: " " + strings.Repeat("é", 20) + " "})
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("é", 20), s.SubjectPrefix, "twenty characters fit, counted as characters, not bytes")

	_, err = validateDailyEmailSettings(DailyEmailSettings{SendHourUTC: 14, SubjectPrefix: strings.Repeat("x", 21)})
	assert.Error(t, err)
	_, err = validateDailyEmailSettings(DailyEmailSettings{SendHourUTC: 24})
	assert.Error(t, err)
	_, err = validateDailyEmailSettings(DailyEmailSettings{SendHourUTC: -1})
	assert.Error(t, err)
}

func TestParseSendHourFallsBackToTheDefault(t *testing.T) {
	assert.Equal(t, 14, parseSendHour("14"))
	for _, bad := range []string{"", "x", "24", "-1"} {
		assert.Equal(t, DefaultDailyEmailSendHourUTC, parseSendHour(bad), bad)
	}
}

func TestDailyEmailOptionsApply(t *testing.T) {
	scheduled := map[string]interface{}{"subject": "Nudgebee Daily Insights - 11 Nov", "email": []string{"a@x", "b@x"}}
	dailyEmailOptions{subjectPrefix: "[Prod EU]"}.apply(scheduled)
	assert.Equal(t, "[Prod EU] Nudgebee Daily Insights - 11 Nov", scheduled["subject"])
	assert.NotContains(t, scheduled, "manual")
	assert.NotContains(t, scheduled, "only_me")
	assert.Equal(t, []string{"a@x", "b@x"}, scheduled["email"])

	onlyMe := map[string]interface{}{"subject": "Nudgebee Daily Insights - 11 Nov", "email": []string{"a@x", "b@x"}}
	dailyEmailOptions{manual: true, onlyMeEmail: "me@x"}.apply(onlyMe)
	assert.Equal(t, "Nudgebee Daily Insights - 11 Nov", onlyMe["subject"], "no prefix, no change")
	assert.Equal(t, true, onlyMe["manual"])
	assert.Equal(t, true, onlyMe["only_me"])
	assert.Equal(t, []string{"me@x"}, onlyMe["email"])
}

func TestDailyEmailOutcomeRecord(t *testing.T) {
	assert.Equal(t, "queued", queuedEmail(ReportDailyHighlights).record())
	assert.Equal(t, "skipped: nothing needs attention", skippedEmail(ReportDailyEventsSummary, skipNothingNeedsAttention).record())
}

func TestNextDailyEmailSend(t *testing.T) {
	day := func(d int) string { return at(d, 0, 0).Format("2006-01-02") }
	cases := []struct {
		name string
		now  time.Time
		hour int
		sent map[string]bool
		want time.Time
	}{
		{"later today", at(11, 3, 10), 5, map[string]bool{day(10): true}, at(11, 5, 0)},
		{"today already sent", at(11, 9, 0), 5, map[string]bool{day(10): true, day(11): true}, at(12, 5, 0)},
		{"moved later after today's send", at(11, 9, 0), 14, map[string]bool{day(10): true, day(11): true}, at(12, 14, 0)},
		{"due and not yet sent goes at the next run", at(11, 5, 20), 5, map[string]bool{day(10): true}, at(11, 6, 0)},
		{"moved earlier within six hours", at(11, 12, 30), 7, map[string]bool{day(10): true}, at(11, 13, 0)},
		{"moved earlier beyond six hours", at(11, 14, 0), 7, map[string]bool{day(10): true}, at(12, 7, 0)},
		{"yesterday's late slot is caught up", at(12, 0, 30), 23, map[string]bool{day(10): true}, at(12, 1, 0)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := nextDailyEmailSend(c.now, c.hour, c.sent)
			assert.True(t, c.want.Equal(got), "got %s, want %s", got, c.want)
		})
	}
}

func TestSendNowCooldownError(t *testing.T) {
	assert.Equal(t, "The daily email was just sent. Try again in 5 minutes.", sendNowCooldownError(4*time.Minute+30*time.Second).Error())
	assert.Equal(t, "The daily email was just sent. Try again in 1 minute.", sendNowCooldownError(10*time.Second).Error())
}
