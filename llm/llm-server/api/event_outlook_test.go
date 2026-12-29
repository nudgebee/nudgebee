package api

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/events"
	"nudgebee/llm/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var outlookBase = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)

func firingsAt(hours ...float64) []time.Time {
	out := make([]time.Time, len(hours))
	for i, h := range hours {
		out[i] = outlookBase.Add(time.Duration(h * float64(time.Hour)))
	}
	return out
}

func outlookAt(h float64) time.Time { return outlookBase.Add(time.Duration(h * float64(time.Hour))) }

func TestReadFirings(t *testing.T) {
	tests := []struct {
		name    string
		times   []time.Time
		now     time.Time
		pattern firingPattern
		count   int
		check   func(t *testing.T, h firingHistory)
	}{
		{name: "first", times: firingsAt(10), now: outlookAt(11), pattern: firingFirst, count: 1},
		{name: "flapping is one firing", times: firingsAt(0, 0.05, 0.1, 24), now: outlookAt(25), pattern: firingFew, count: 2},
		{
			name: "regular", times: firingsAt(0, 2, 4.1, 6, 8.05, 10), now: outlookAt(10.5), pattern: firingRegular, count: 6,
			check: func(t *testing.T, h firingHistory) {
				assert.Equal(t, 2*time.Hour, h.every.Round(time.Minute))
				assert.Equal(t, outlookAt(12), h.next.Truncate(time.Minute))
				assert.False(t, h.overdue)
			},
		},
		{
			name: "regular that stopped", times: firingsAt(0, 2, 4, 6, 8, 10), now: outlookAt(20), pattern: firingRegular, count: 6,
			check: func(t *testing.T, h firingHistory) { assert.True(t, h.overdue) },
		},
		{
			name: "burst", times: firingsAt(0, 0.5, 1, 30, 30.5, 31, 60, 60.5), now: outlookAt(61), pattern: firingBurst, count: 8,
			check: func(t *testing.T, h firingHistory) {
				assert.Equal(t, outlookAt(60.5).Add(36*time.Minute), h.by)
				assert.False(t, h.overdue)
			},
		},
		{
			name: "irregular: the prometheus OOMs", now: time.Date(2026, 10, 26, 14, 0, 0, 0, time.UTC), pattern: firingIrregular, count: 4,
			times: []time.Time{
				time.Date(2026, 10, 21, 21, 35, 0, 0, time.UTC), time.Date(2026, 10, 24, 5, 36, 0, 0, time.UTC),
				time.Date(2026, 10, 25, 15, 36, 0, 0, time.UTC), time.Date(2026, 10, 26, 13, 2, 0, 0, time.UTC),
			},
			check: func(t *testing.T, h firingHistory) {
				// The longest of the gaps so far (56 h) after the last firing.
				assert.Equal(t, time.Date(2026, 10, 28, 21, 3, 0, 0, time.UTC), h.by)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := readFirings(tt.times, tt.now)
			assert.Equal(t, tt.pattern, h.pattern)
			assert.Equal(t, tt.count, h.count)
			if tt.check != nil {
				tt.check(t, h)
			}
		})
	}
}

// dailyAt is one firing at hour:minute UTC on each October day.
func dailyAt(hour, minute int, days ...int) []time.Time {
	out := make([]time.Time, len(days))
	for i, d := range days {
		out[i] = time.Date(2026, 10, d, hour, minute, 0, 0, time.UTC)
	}
	return out
}

func sortedFirings(groups ...[]time.Time) []time.Time {
	var out []time.Time
	for _, g := range groups {
		out = append(out, g...)
	}
	slices.SortFunc(out, func(a, b time.Time) int { return a.Compare(b) })
	return out
}

func octoberAt(day, hour, minute int) time.Time {
	return time.Date(2026, 10, day, hour, minute, 0, 0, time.UTC)
}

func TestReadFiringsClock(t *testing.T) {
	// October 2026: the 2nd is a Friday, the 3rd and 4th a weekend.
	weekdayHits := dailyAt(17, 41, 2, 6, 12, 13, 14, 16, 19, 20, 22, 23, 26, 27, 28, 29)
	strays := dailyAt(4, 10, 3, 4, 13, 24)
	tests := []struct {
		name     string
		times    []time.Time
		now      time.Time
		pattern  firingPattern
		weekdays bool
		days, of int
		next     time.Time
		missed   int
		overdue  bool
	}{
		{
			name: "weekdays with strays and skipped days", times: sortedFirings(weekdayHits, strays), now: octoberAt(29, 18, 0),
			pattern: firingClock, weekdays: true, days: 14, of: 20, next: octoberAt(30, 17, 41),
		},
		{
			name: "weekdays: the gaps of a Friday look daily, and the next is Monday", times: dailyAt(17, 41, 5, 6, 7, 8, 9, 12, 13, 14, 15, 16, 19, 20, 21, 22, 23),
			now: octoberAt(23, 18, 0), pattern: firingClock, weekdays: true, days: 15, of: 15, next: octoberAt(26, 17, 41),
		},
		{
			name: "under 8 days is not called weekdays, however they fall", times: dailyAt(9, 0, 14, 16, 19, 21, 23),
			now: octoberAt(23, 9, 30), pattern: firingClock, weekdays: false, days: 5, of: 10, next: octoberAt(24, 9, 0),
		},
		{
			name: "a day it skipped is not a miss that ends it", times: dailyAt(17, 41, 19, 20, 21, 22, 23, 26, 27, 28),
			now: octoberAt(29, 19, 0), pattern: firingClock, weekdays: true, days: 8, of: 8, next: octoberAt(30, 17, 41), missed: 1,
		},
		{
			name: "three expected times missed", times: dailyAt(17, 41, 12, 13, 14, 15, 16, 19, 20, 21, 22, 23),
			now: octoberAt(28, 19, 0), pattern: firingClock, weekdays: true, days: 10, of: 10, next: octoberAt(29, 17, 41), missed: 3, overdue: true,
		},
		{
			name: "across midnight", times: sortedFirings(dailyAt(23, 55, 12, 14, 16), dailyAt(0, 5, 18, 20, 23)),
			now: octoberAt(23, 1, 0), pattern: firingClock, days: 6, of: 12, next: octoberAt(24, 0, 5),
		},
		{
			name: "a firing just before a usual time past midnight is that day's firing", times: sortedFirings(dailyAt(0, 5, 14, 16, 19, 21, 22), dailyAt(23, 55, 23)),
			now: octoberAt(24, 0, 30), pattern: firingClock, days: 6, of: 10, next: octoberAt(25, 0, 5),
		},
		{
			name: "a firing before the usual time does not expect a second one that day", times: sortedFirings(dailyAt(17, 46, 14, 16, 19, 21, 22), dailyAt(17, 41, 23)),
			now: octoberAt(23, 18, 0), pattern: firingClock, days: 6, of: 10, next: octoberAt(24, 17, 46),
		},
		{name: "a daily alert stays regular", times: dailyAt(8, 0, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20), now: octoberAt(20, 9, 0), pattern: firingRegular},
		{name: "a weekday run of under 8 days stays regular", times: dailyAt(8, 0, 19, 20, 21, 22, 23), now: octoberAt(23, 9, 0), pattern: firingRegular},
		{
			name: "the latest firing is a stray", times: sortedFirings(weekdayHits, dailyAt(3, 12, 30)),
			now: octoberAt(30, 3, 30), pattern: firingIrregular,
		},
		{
			name: "two times a day keep neither", times: sortedFirings(dailyAt(8, 0, 12, 14, 15, 19, 20, 22), dailyAt(20, 0, 12, 14, 15, 19, 20, 22)),
			now: octoberAt(22, 21, 0), pattern: firingIrregular,
		},
		{
			name: "a 1-hour shift falls back to irregular until the new time dominates", times: sortedFirings(dailyAt(18, 41, 5, 6, 7, 8, 9, 12, 13, 14, 15, 16, 19, 20), dailyAt(17, 41, 21, 22, 23, 26, 27, 28)),
			now: octoberAt(28, 18, 0), pattern: firingIrregular,
		},
		{name: "too few days", times: dailyAt(17, 41, 12, 15, 21, 29), now: octoberAt(29, 18, 0), pattern: firingIrregular},
		{name: "too few of the days since it began", times: dailyAt(17, 41, 1, 8, 10, 21, 29), now: octoberAt(29, 18, 0), pattern: firingIrregular},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := readFirings(tt.times, tt.now)
			assert.Equal(t, tt.pattern, h.pattern)
			if tt.pattern != firingClock {
				return
			}
			assert.Equal(t, tt.weekdays, h.clock.weekdays)
			assert.Equal(t, tt.days, h.clock.days)
			assert.Equal(t, tt.of, h.clock.of)
			assert.Equal(t, tt.next, h.next)
			assert.Equal(t, tt.missed, h.missed)
			assert.Equal(t, tt.overdue, h.overdue)
		})
	}
}

func TestOutlookLine(t *testing.T) {
	now := time.Date(2026, 10, 26, 14, 0, 0, 0, time.UTC)
	eta := time.Date(2026, 10, 28, 6, 0, 0, 0, time.UTC)
	irregular := readFirings([]time.Time{
		time.Date(2026, 10, 21, 21, 35, 0, 0, time.UTC), time.Date(2026, 10, 24, 5, 36, 0, 0, time.UTC),
		time.Date(2026, 10, 25, 15, 36, 0, 0, time.UTC), time.Date(2026, 10, 26, 13, 2, 0, 0, time.UTC),
	}, now)
	first := readFirings(firingsAt(10), now)
	near := &memoryHeadroom{container: "prometheus", limitMiB: 4000, currentPct: 88.81, firstPct: 84.63, firstDate: "2026-10-23", slopePerDay: 1.07, thresholdPct: 90}
	tests := []struct {
		name string
		h    firingHistory
		m    *memoryHeadroom
		want []string
		not  []string
	}{
		{
			name: "repeat OOM near its limit: yes, cause in place",
			h:    irregular, m: near,
			want: []string{"- **Will it happen again:** Yes.", "prometheus's hourly memory peaks are at 88.8% of its 4000 MiB limit (84.6% on 2026-10-23)",
				"any spike above the usual peak can reach the limit again while it stays at 4000 MiB",
				"fired 4 times on this workload in 30 days at irregular gaps", "by Oct 28, 2026 21:03:00 UTC", "(as of Oct 26, 2026 14:00:00 UTC)"},
		},
		{
			name: "projected climb gives a time",
			h:    irregular, m: &memoryHeadroom{container: "app", limitMiB: 512, currentPct: 70, slopePerDay: 10, thresholdPct: 90, etaAt: &eta},
			want: []string{"Yes.", "rising about 10 points a day; at that rate they reach 90% of it around Oct 28, 2026 06:00:00 UTC"},
		},
		{
			name: "first firing with no cause in place is not called recurring",
			h:    first,
			want: []string{"Not known.", "first firing on this workload in 30 days"},
			not:  []string{"Likely", "Yes"},
		},
		{
			// #44095: Alertmanager re-sent a still-firing alert; every re-send is an event with the alert's start. Read
			// through readFiringHistory, the investigation's path, which collapses the re-sends before counting.
			name: "one firing re-sent is not called the first of its re-sends",
			h:    readFiringHistory([]events.Firing{{StartsAt: outlookAt(10)}, {StartsAt: outlookAt(10)}, {StartsAt: outlookAt(10)}}, now),
			want: []string{"Not known.", "This is the only firing on this workload in 30 days: it started Oct 20, 2026 10:00:00 UTC and has been sent 3 times."},
			not:  []string{"first firing"},
		},
		{
			name: "clock on weekdays gives the time and the rate",
			h:    readFirings(sortedFirings(dailyAt(17, 41, 2, 6, 12, 13, 14, 16, 19, 20, 22, 23, 26, 27, 28, 29), dailyAt(4, 10, 3, 4)), octoberAt(29, 18, 0)),
			want: []string{"Likely.", "It fires around 17:41 UTC on weekdays (on 14 of the last 20 weekdays, 16 firings in 30 days in all); next around Oct 30, 2026 17:41:00 UTC."},
			not:  []string{"irregular", "stopped"},
		},
		{
			name: "clock on every day",
			h:    readFirings(dailyAt(9, 0, 14, 16, 19, 21, 23), octoberAt(23, 9, 30)),
			want: []string{"Likely.", "It fires around 09:00 UTC (on 5 of the last 10 days, 5 firings in 30 days in all); next around Oct 24, 2026 09:00:00 UTC."},
		},
		{
			name: "clock that stopped",
			h:    readFirings(dailyAt(17, 41, 12, 13, 14, 15, 16, 19, 20, 21, 22, 23), octoberAt(28, 19, 0)),
			want: []string{"Not known.", "The last 3 expected times passed without a firing, so it may have stopped."},
			not:  []string{"Likely"},
		},
		{
			name: "first firing near the limit is a yes",
			h:    first, m: near,
			want: []string{"Yes.", "88.8%"},
		},
		{
			name: "pattern overdue without a cause in place is not called likely",
			h:    readFirings(firingsAt(0, 2, 4, 6, 8, 10), outlookAt(20)),
			want: []string{"Not known.", "has passed without a firing"},
			not:  []string{"Likely"},
		},
		{
			name: "low peaks: the kill was a spike",
			h:    irregular, m: &memoryHeadroom{container: "app", limitMiB: 1024, currentPct: 40},
			want: []string{"Likely.", "came from a spike well above the usual peak"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := outlookLine(tt.h, tt.m, now)
			for _, w := range tt.want {
				assert.Contains(t, got, w)
			}
			for _, w := range tt.not {
				assert.NotContains(t, got, w)
			}
		})
	}
}

// firingRows are firings from "MM-DD hh:mm:ss" pairs in 2026 UTC, an empty end
// for one still open.
func firingRows(t *testing.T, rows ...[2]string) []events.Firing {
	t.Helper()
	at := func(s string) time.Time {
		v, err := time.Parse("2006 01-02 15:04:05", "2026 "+s)
		require.NoError(t, err)
		return v
	}
	out := make([]events.Firing, len(rows))
	for i, r := range rows {
		out[i].StartsAt = at(r[0])
		if r[1] != "" {
			end := at(r[1])
			out[i].EndsAt = &end
		}
	}
	return out
}

// cycling is n firings from start, each open for open then closed for closed;
// the latest still open.
func cycling(start time.Time, open, closed time.Duration, n int) []events.Firing {
	out := make([]events.Firing, n)
	for i := range out {
		out[i].StartsAt = start.Add(time.Duration(i) * (open + closed))
		if i < n-1 {
			end := out[i].StartsAt.Add(open)
			out[i].EndsAt = &end
		}
	}
	return out
}

// shippingQuotes is KubePodCrashLooping on demo/shipping-quotes on dev, the 30
// days up to its firing at Nov 13 07:36:31 (event a57b82c0). The pod crash
// looped without a break from Nov 5 15:00; the alert closed for a few minutes
// at a time. The firings before Nov 5 15:21 were an earlier copy of the
// Deployment.
var shippingQuotes = [][2]string{
	{"11-04 17:25:00", "11-04 17:30:03"}, {"11-04 17:35:00", "11-04 17:40:04"}, {"11-04 18:35:01", "11-04 18:36:11"},
	{"11-05 10:09:46", "11-05 10:14:51"}, {"11-05 14:03:30", "11-05 14:33:35"}, {"11-05 14:38:30", "11-05 14:43:32"},
	{"11-05 15:21:31", "11-05 15:26:32"}, {"11-05 15:31:30", "11-05 16:36:31"}, {"11-05 16:41:30", "11-05 17:01:33"},
	{"11-05 17:11:30", "11-07 08:01:33"}, {"11-07 08:06:31", "11-11 08:06:35"}, {"11-11 08:26:15", "11-11 14:31:18"},
	{"11-11 14:36:16", "11-11 18:31:18"}, {"11-11 18:36:16", "11-11 20:31:21"}, {"11-11 20:36:16", "11-12 01:31:17"},
	{"11-12 01:36:16", "11-12 08:11:17"}, {"11-12 08:28:16", "11-12 09:33:20"}, {"11-12 09:38:15", "11-12 10:28:21"},
	{"11-12 10:43:15", "11-12 10:58:17"}, {"11-12 11:18:15", "11-12 11:28:17"}, {"11-12 11:33:16", "11-12 13:58:21"},
	{"11-12 14:03:15", "11-12 14:23:17"}, {"11-12 14:28:15", "11-12 14:33:16"}, {"11-12 14:43:16", "11-12 15:03:18"},
	{"11-12 15:08:16", "11-12 15:13:17"}, {"11-12 15:18:16", "11-12 18:08:22"}, {"11-12 18:23:46", "11-12 20:33:48"},
	{"11-12 20:38:45", "11-13 00:18:47"}, {"11-13 00:31:30", "11-13 00:36:32"}, {"11-13 00:41:30", "11-13 03:31:34"},
	{"11-13 03:36:31", "11-13 07:01:34"}, {"11-13 07:06:31", "11-13 07:31:45"}, {"11-13 07:36:31", ""},
}

func TestReadFiringHistoryOpenRun(t *testing.T) {
	investigated := time.Date(2026, 11, 13, 7, 39, 0, 0, time.UTC)
	base := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	withoutEnds := func(fs []events.Firing) []events.Firing {
		out := slices.Clone(fs)
		for i := range out {
			out[i].EndsAt = nil
		}
		return out
	}
	tests := []struct {
		name    string
		firings []events.Firing
		now     time.Time
		pattern firingPattern
		check   func(t *testing.T, h firingHistory)
	}{
		{
			name: "a crash loop the alert kept closing and re-opening on has not cleared", firings: firingRows(t, shippingQuotes...), now: investigated, pattern: firingOpen,
			check: func(t *testing.T, h firingHistory) {
				assert.Equal(t, time.Date(2026, 11, 5, 15, 21, 31, 0, time.UTC), h.open.since, "the 38-minute close before it ends the run")
				assert.False(t, h.open.atLeast)
				assert.Equal(t, 27, h.count)
				assert.Equal(t, 19*time.Minute+58*time.Second, h.open.longest)
				assert.Equal(t, "5 min", closedSpan(h.open.usualClosed))
			},
		},
		{
			name: "without end times it reads as before: bursts", firings: withoutEnds(firingRows(t, shippingQuotes...)), now: investigated, pattern: firingBurst,
			check: func(t *testing.T, h firingHistory) {
				assert.Equal(t, "3.9 hours, 3.1 hours, 3.5 hours, 30 min", firingGaps(h.gaps))
			},
		},
		{
			name: "re-sends of one firing are one firing, ending at the latest end", now: base.Add(8 * time.Hour), pattern: firingOpen,
			firings: func() []events.Firing {
				fs := cycling(base, 2*time.Hour, 5*time.Minute, 4)
				early := fs[1]
				end := fs[1].EndsAt.Add(-time.Hour) // alone, this end would leave a 65-minute close
				early.EndsAt = &end
				return slices.Insert(fs, 1, early)
			}(),
			check: func(t *testing.T, h firingHistory) {
				assert.Equal(t, 4, h.count)
				assert.Equal(t, 5*time.Minute, h.open.longest)
			},
		},
		{
			name: "a re-send still open leaves its firing open, which ends the run", now: base.Add(8 * time.Hour), pattern: firingRegular,
			firings: func() []events.Firing {
				fs := cycling(base, 2*time.Hour, 5*time.Minute, 4)
				resent := fs[1]
				resent.EndsAt = nil
				return slices.Insert(fs, 1, resent)
			}(),
		},
		{
			name: "firings that overlap end the run", now: base.Add(8 * time.Hour), pattern: firingRegular,
			firings: func() []events.Firing {
				fs := cycling(base, 2*time.Hour, 5*time.Minute, 4)
				end := fs[2].StartsAt.Add(time.Minute) // the second ends after the third starts
				fs[1].EndsAt = &end
				return fs
			}(),
		},
		{
			name: "an earlier firing still open ends the run", now: base.Add(8 * time.Hour), pattern: firingRegular,
			firings: func() []events.Firing {
				fs := cycling(base, 2*time.Hour, 5*time.Minute, 4)
				fs[1].EndsAt = nil
				return fs
			}(),
		},
		{
			name: "closed more than a tenth of the time is not a run", firings: cycling(base, 5*time.Minute, 25*time.Minute, 20), now: base.Add(10 * time.Hour),
			check: func(t *testing.T, h firingHistory) { assert.NotEqual(t, firingOpen, h.pattern) },
		},
		{
			name: "under 6 hours is not a run", firings: cycling(base, 30*time.Minute, 5*time.Minute, 6), now: base.Add(4 * time.Hour),
			check: func(t *testing.T, h firingHistory) { assert.NotEqual(t, firingOpen, h.pattern) },
		},
		{
			name: "closed for longer than the re-open gap: it cleared", now: base.Add(8*time.Hour + 6*time.Hour + 20*time.Minute + 31*time.Minute), pattern: firingRegular,
			firings: func() []events.Firing {
				fs := cycling(base, 2*time.Hour, 5*time.Minute, 4)
				end := fs[3].StartsAt.Add(2 * time.Hour)
				fs[3].EndsAt = &end
				return fs
			}(),
		},
		{
			name: "a run that reaches the oldest firing read may have started earlier", firings: cycling(base, 2*time.Hour, 5*time.Minute, 4), now: base.Add(7 * time.Hour), pattern: firingOpen,
			check: func(t *testing.T, h firingHistory) {
				assert.True(t, h.open.atLeast)
				assert.Equal(t, base, h.open.since)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := readFiringHistory(tt.firings, tt.now)
			if tt.pattern != "" {
				assert.Equal(t, tt.pattern, h.pattern)
			}
			if tt.check != nil {
				tt.check(t, h)
			}
		})
	}
}

func TestOutlookLineOpenRun(t *testing.T) {
	now := time.Date(2026, 11, 13, 7, 39, 0, 0, time.UTC)
	h := readFiringHistory(firingRows(t, shippingQuotes...), now)
	got := outlookLine(h, nil, now)
	assert.Equal(t, "- **Will it happen again:** Yes. It has not cleared since Nov 05, 2026 15:21:31 UTC: each time it closed it re-opened within 20 min (usually 5 min). (as of Nov 13, 2026 07:39:00 UTC)", got)

	h.open.atLeast, h.open.longest, h.open.usualClosed = true, 40*time.Second, 20*time.Second
	got = outlookLine(h, &memoryHeadroom{container: "api", limitMiB: 128, currentPct: 30}, now)
	assert.Contains(t, got, "Yes. Container api's hourly memory peaks are at 30% of its 128 MiB limit")
	assert.Contains(t, got, "It has not cleared since at least Nov 05, 2026 15:21:31 UTC: each time it closed it re-opened within a minute.")
	assert.NotContains(t, got, "usually")
}

func TestWithOutlookLine(t *testing.T) {
	line := "- **Will it happen again:** Yes. X. (as of Oct 26, 2026 14:00:00 UTC)"
	tests := []struct {
		name   string
		report string
		want   string
	}{
		{
			name:   "after Hurting now, replacing the agent's Getting worse",
			report: "### 📝 Event Summary\n- **Title:** t\n\n### 🔍 Quick Investigation\n- **Hurting now:** No.\n- **Getting worse:** Flat, no forecast.\n- **Alert:** real.\n\n### Causality Chain (Root Cause)\n- x",
			want:   "### 📝 Event Summary\n- **Title:** t\n\n### 🔍 Quick Investigation\n- **Hurting now:** No.\n" + line + "\n- **Alert:** real.\n\n### Causality Chain (Root Cause)\n- x",
		},
		{
			name:   "replaces an earlier run's line",
			report: "### 🔍 Quick Investigation\n- **Hurting now:** No.\n- **Will it happen again:** Likely. old (as of Oct 21 10:00 UTC)\n- **Alert:** real.",
			want:   "### 🔍 Quick Investigation\n- **Hurting now:** No.\n" + line + "\n- **Alert:** real.",
		},
		{
			name:   "no Hurting now: first line of the section",
			report: "### 🔍 Quick Investigation\n- **Alert:** real.",
			want:   "### 🔍 Quick Investigation\n" + line + "\n- **Alert:** real.",
		},
		{
			name:   "no Quick Investigation: a section after the Event Summary",
			report: "### 📝 Event Summary\n- **Title:** t\n\n### 📋 Findings\n- **Symptom:** s",
			want:   "### 📝 Event Summary\n- **Title:** t\n\n### 🔍 Quick Investigation\n" + line + "\n\n### 📋 Findings\n- **Symptom:** s",
		},
		{
			name:   "no sections at all",
			report: "free text answer",
			want:   "free text answer\n\n### 🔍 Quick Investigation\n" + line + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, withOutlookLine(tt.report, line))
		})
	}
	assert.Equal(t, "unchanged", withOutlookLine("unchanged", ""))
	twice := withOutlookLine(withOutlookLine(tests[0].report, line), line)
	assert.Equal(t, 1, strings.Count(twice, "Will it happen again"))
}

func TestOOMKilledContainer(t *testing.T) {
	pod := `{"status":{"containerStatuses":[
		{"name":"config-reloader","lastState":{}},
		{"name":"prometheus","lastState":{"terminated":{"reason":"OOMKilled","exitCode":137}}}]}}`
	var obj any
	require.NoError(t, json.Unmarshal([]byte(pod), &obj))

	t.Run("pod object in the evidence", func(t *testing.T) {
		ev := events.InvestigateData{Others: []events.InvestigateDataInsight{{Data: map[string]any{"obj": obj}}}}
		assert.Equal(t, "prometheus", oomKilledContainer(ev))
	})
	t.Run("pod object carried as JSON text", func(t *testing.T) {
		ev := events.InvestigateData{Others: []events.InvestigateDataInsight{{Data: pod}}}
		assert.Equal(t, "prometheus", oomKilledContainer(ev))
	})
	t.Run("no OOM-killed container", func(t *testing.T) {
		ev := events.InvestigateData{Others: []events.InvestigateDataInsight{{Data: map[string]any{"name": "app", "lastState": map[string]any{"terminated": map[string]any{"reason": "Error"}}}}}}
		assert.Equal(t, "", oomKilledContainer(ev))
	})
}

func TestWithOutlookLineKeepsWrappedBullet(t *testing.T) {
	report := "### 🔍 Quick Investigation\n- **Hurting now:** No, the pod restarted\n  and is running.\n- **Alert:** real."
	want := "### 🔍 Quick Investigation\n- **Hurting now:** No, the pod restarted\n  and is running.\nLINE\n- **Alert:** real."
	assert.Equal(t, want, withOutlookLine(report, "LINE"))
}

func TestOutlookLineCurrent(t *testing.T) {
	start := time.Date(2026, 10, 26, 13, 2, 30, 0, time.UTC)
	line := func(asOf string) string {
		return "### 🔍 Quick Investigation\n- **Will it happen again:** Yes. X. (as of " + asOf + ")\n"
	}
	tests := []struct {
		name   string
		report string
		start  *time.Time
		want   bool
	}{
		{"computed for this firing", line("Oct 26, 2026 13:10:00 UTC"), &start, true},
		{"computed in the firing's second", line("Oct 26, 2026 13:02:30 UTC"), &start, true},
		{"computed before the firing, in its minute", line("Oct 26, 2026 13:02:10 UTC"), &start, false},
		{"computed for an earlier firing", line("Oct 25, 2026 21:09:00 UTC"), &start, false},
		// A report stored before #44561 wrote the time without a year or seconds.
		{"stored line computed for this firing", line("Oct 26 13:10 UTC"), &start, true},
		{"stored line computed in the firing's minute", line("Oct 26 13:02 UTC"), &start, true},
		{"stored line computed for an earlier firing", line("Oct 25 21:09 UTC"), &start, false},
		{"agent's Getting worse line", "- **Getting worse:** Flat, no forecast.", &start, false},
		{"no line", "### 🔍 Quick Investigation\n- **Hurting now:** No.", &start, false},
		{"no start time", line("Oct 25, 2026 21:09:00 UTC"), nil, true},
		{"stored line, no start time", line("Oct 25 21:09 UTC"), nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, outlookLineCurrent(tt.report, tt.start))
		})
	}
	newYear := time.Date(2026, 12, 31, 23, 50, 0, 0, time.UTC)
	assert.True(t, outlookLineCurrent(line("Jan 1 00:05 UTC"), &newYear), "a stored line computed after midnight on Dec 31 is current")
	assert.True(t, outlookLineCurrent(line("Jan 01, 2027 00:05:00 UTC"), &newYear), "a line computed after midnight on Dec 31 is current")
	jan1 := time.Date(2027, 1, 1, 0, 10, 0, 0, time.UTC)
	assert.False(t, outlookLineCurrent(line("Dec 31 23:50 UTC"), &jan1), "a stored line from the old year predates a Jan 1 firing")
	assert.False(t, outlookLineCurrent(line("Dec 31, 2026 23:50:00 UTC"), &jan1), "a line from the old year predates a Jan 1 firing")

	// The line outlookLine writes is the one read back.
	now := start.Add(10 * time.Minute)
	written := outlookLine(readFirings(firingsAt(10), now), nil, now)
	assert.Contains(t, written, "(as of Oct 26, 2026 13:12:30 UTC)")
	assert.True(t, outlookLineCurrent(written, &start))
	later := now.Add(time.Second)
	assert.False(t, outlookLineCurrent(written, &later), "a line written before a later firing is not current")
	assert.Nil(t, mergeFirings(nil))
	assert.Zero(t, medianDuration(nil))
}

func TestNextCriticalLevel(t *testing.T) {
	series := `a_inuse / db_sql_connection_max_open`
	rules := []events.EventRuleExpr{
		{Alert: "Filling", Expr: series + ` > 0.3`},
		{Alert: "Half", Expr: series + ` > 0.5`},
		{Alert: "Full", Expr: series + ` >= 1`},
		{Alert: "Other", Expr: `b / c > 0.4`},
		{Alert: "Empty", Expr: series + ` < 0.1`},
	}
	got, ok := nextCriticalLevel(rules, "Filling", series, ">", 0.3)
	require.True(t, ok)
	assert.Equal(t, criticalLevel{value: 0.5, name: "Half"}, got, "the nearest level past the alert's own")

	got, ok = nextCriticalLevel(rules[:1], "Filling", series, ">", 0.3)
	require.True(t, ok)
	assert.Equal(t, criticalLevel{value: 1}, got, "no other rule: the end of the scale")

	_, ok = nextCriticalLevel(rules, "Full", series, ">=", 1)
	assert.False(t, ok, "nothing lies past the end of the scale")

	_, ok = nextCriticalLevel(nil, "x", `rate(a[1m]) / rate(b[1m])`, ">", 0.5)
	assert.False(t, ok)
}

func TestCriticalWords(t *testing.T) {
	at := time.Date(2026, 11, 2, 10, 19, 0, 0, time.UTC)
	since := time.Date(2026, 11, 2, 10, 5, 0, 0, time.UTC)
	full := criticalLevel{value: 1, name: "PoolExhausted"}
	rising := tools.AlertProjection{Current: 0.4, At: at, Rising: true, RatePerHour: 1.5, Since: since,
		Earliest: at.Add(23 * time.Minute), Latest: at.Add(26 * time.Minute), Hours: 0.4}

	assert.Equal(t, "- **Becomes critical:** Between Nov 02, 2026 10:42:00 UTC and Nov 02, 2026 10:45:00 UTC, about 24 min after this reading. "+
		"Now 40% at Nov 02, 2026 10:19:00 UTC; `PoolExhausted` fires at 100%; moving about 2.5 points a minute since Nov 02, 2026 10:05:00 UTC.",
		criticalWords(rising, full, true, true))

	assert.Contains(t, criticalWords(rising, criticalLevel{value: 1}, true, true), "the limit is 100%")

	past := tools.AlertProjection{Current: 1, At: at, Past: true, PastSince: since}
	assert.Equal(t, "- **Became critical:** Yes, at Nov 02, 2026 10:05:00 UTC, where `PoolExhausted` fires at 100%. Now 100% at Nov 02, 2026 10:19:00 UTC.",
		criticalWords(past, full, true, true))

	flat := tools.AlertProjection{Current: 40, At: at, Reason: "no steady trend"}
	assert.Equal(t, "- **Becomes critical:** No time can be given: no steady trend. Now 40 at Nov 02, 2026 10:19:00 UTC; the limit is 100.",
		criticalWords(flat, criticalLevel{value: 100}, true, false))

	assert.Empty(t, criticalWords(flat, criticalLevel{}, false, false))
	assert.Contains(t, criticalWords(tools.AlertProjection{Current: 40, At: at, Rising: true, RatePerHour: 6}, criticalLevel{}, false, false),
		"No critical level is set for this metric. Now 40 at Nov 02, 2026 10:19:00 UTC, moving about 6 an hour.")
}

func TestWithOutlookLineKeepsCriticalLine(t *testing.T) {
	agent := "- **Becomes critical:** Around 10:42 [Analyze Metric Series - E6](#task-1).\n"
	report := "### 🔍 Quick Investigation\n- **Hurting now:** No.\n" + agent + "- **Will it happen again:** old.\n- **Alert:** Real.\n"

	assert.Empty(t, fallbackCriticalLine(report, "- **Becomes critical:** computed."), "the agent's line stands")
	got := withOutlookLine(report, joinOutlookLines(fallbackCriticalLine(report, "- **Becomes critical:** computed."), "- **Will it happen again:** new."))
	assert.Equal(t, "### 🔍 Quick Investigation\n- **Hurting now:** No.\n"+agent+"- **Will it happen again:** new.\n- **Alert:** Real.\n", got)

	bare := "### 🔍 Quick Investigation\n- **Hurting now:** No.\n- **Alert:** Real.\n"
	got = withOutlookLine(bare, joinOutlookLines(fallbackCriticalLine(bare, "- **Becomes critical:** computed."), "- **Will it happen again:** new."))
	assert.Equal(t, "### 🔍 Quick Investigation\n- **Hurting now:** No.\n- **Becomes critical:** computed.\n- **Will it happen again:** new.\n- **Alert:** Real.\n", got)
}

func TestWithOutlookLineKeepsWrappedCriticalLine(t *testing.T) {
	report := "### 🔍 Quick Investigation\n- **Hurting now:** No.\n- **Becomes critical:** Around 10:42\n  [Analyze Metric Series - E6](#task-1).\n- **Alert:** Real.\n"
	got := withOutlookLine(report, "- **Will it happen again:** new.")
	assert.Equal(t, "### 🔍 Quick Investigation\n- **Hurting now:** No.\n- **Becomes critical:** Around 10:42\n  [Analyze Metric Series - E6](#task-1).\n- **Will it happen again:** new.\n- **Alert:** Real.\n", got)
}

func TestNextLevelNote(t *testing.T) {
	assert.Contains(t, nextLevelNote(criticalLevel{value: 1, name: "PoolExhausted"}, true), "The next level is 1, where `PoolExhausted` fires.")
	assert.Contains(t, nextLevelNote(criticalLevel{value: 100}, true), "The next level is 100, the limit this metric is a share of.")
	assert.Contains(t, nextLevelNote(criticalLevel{}, false), "No further level is defined")
}
