package anomoly

import (
	"log/slog"
	"sort"
	"time"

	"nudgebee/services/internal/database"
)

// The facts of a spend anomaly: what changed, where, and what the data rules in
// or out. Computed once here and carried on the event as a spend_anomaly_facts
// evidence, so the event page and the notification quote the same numbers
// rather than deriving their own.

const (
	spendKindSpike       = "spike"
	spendKindNewNormal   = "new_normal"
	spendKindGrowing     = "growing"
	spendKindDataProblem = "data_problem"
	spendKindNotYetClear = "not_yet_clear"

	// spendBreakdownRows is how many contributors the facts list by name; the
	// rest are summed into one "others" row.
	spendBreakdownRows = 10
	// A level within this share of the previous week's is steady; above it, growing.
	spendSteadyBand = 0.25
	// Weekends this far below weekdays mean the spend follows the working week.
	spendWeekendDip = 0.75
	// A day's new resources count as a burst above this multiple of the usual
	// day, and at least spendBurstMinimum of them.
	spendBurstMultiple = 3.0
	spendBurstMinimum  = 20
)

type spendContributor struct {
	Name string `json:"name"`
	// The cloud resource's id, for a resource contributor.
	ResourceID  string   `json:"resource_id,omitempty"`
	Region      string   `json:"region,omitempty"`
	FirstSeen   string   `json:"first_seen,omitempty"`
	BeforeDaily float64  `json:"before_daily"`
	SinceDaily  float64  `json:"since_daily"`
	Share       *float64 `json:"share"`
}

type spendCheck struct {
	Check  string `json:"check"`
	Status string `json:"status"` // found | ruled_out
	// weekly_pattern
	WeekdayDaily float64 `json:"weekday_daily,omitempty"`
	WeekendDaily float64 `json:"weekend_daily,omitempty"`
	// top_contributor_age
	Name      string `json:"name,omitempty"`
	FirstSeen string `json:"first_seen,omitempty"`
	// new_resource_burst
	Date     string  `json:"date,omitempty"`
	Count    int     `json:"count,omitempty"`
	Usual    float64 `json:"usual,omitempty"`
	AfterGap bool    `json:"after_gap,omitempty"`
	// billing_gap
	Dates []string `json:"dates,omitempty"`
}

type spendFacts struct {
	AnomalyID       string             `json:"anomaly_id"`
	AnomalyType     AnomalyType        `json:"anomaly_type"`
	Subject         string             `json:"subject"`
	CurrencySymbol  string             `json:"currency_symbol"`
	Kind            string             `json:"kind"`
	StartDate       string             `json:"start_date"`
	ThroughDate     string             `json:"through_date"`
	Days            int                `json:"days"`
	NormalDaily     float64            `json:"normal_daily"`
	SinceDaily      float64            `json:"since_daily"`
	RecentDaily     float64            `json:"recent_daily"`
	ExtraSoFar      float64            `json:"extra_so_far"`
	MonthlyIfStays  float64            `json:"monthly_if_stays"`
	ContributorKind string             `json:"contributor_kind"` // resource | service
	Contributors    []spendContributor `json:"contributors"`
	OtherCount      int                `json:"other_count"`
	Others          *spendContributor  `json:"others,omitempty"`
	Checks          []spendCheck       `json:"checks"`
	Context         *spendContext      `json:"context,omitempty"`
}

type spendDay struct {
	Date   time.Time `db:"d"`
	Amount float64   `db:"amount"`
}

// buildSpendFacts computes the facts of the anomaly as of the target date. It
// returns nil when the anomaly has no readable start date or no spend since.
func buildSpendFacts(dbms *database.DatabaseManager, anomaly *Anomaly, accountId string, cfg spendAnomalyConfig) *spendFacts {
	startStr, _ := anomaly.OldValue["start_date"].(string)
	start, err := time.Parse("2006-01-02", startStr)
	if err != nil {
		return nil
	}
	through := truncDay(cfg.targetDateValue())
	// A resolved anomaly's end_date is the first day back to normal, so its
	// window closes the day before.
	if endStr, ok := anomaly.OldValue["end_date"].(string); ok && endStr != "" {
		if end, err := time.Parse("2006-01-02", endStr); err == nil && end.AddDate(0, 0, -1).Before(through) {
			through = end.AddDate(0, 0, -1)
		}
	}
	if through.Before(start) {
		through = start
	}
	normal, ok := anomaly.OldValue["frozen_mean"].(float64)
	if !ok {
		normal, _ = anomaly.OldValue["mean"].(float64)
	}
	beforeFrom := start.AddDate(0, 0, -cfg.BaselineDays)

	accountDays, err := spendSeries(dbms, accountId, "", beforeFrom, through)
	if err != nil {
		slog.Error("spend-anomaly: facts: account series failed", "error", err, "anomaly", anomaly.Id)
		return nil
	}
	subjectDays := accountDays
	service := ""
	if anomaly.AnomalyType == MetricAnomolyTypeCloudSpendService {
		service = anomaly.Name
		if subjectDays, err = spendSeries(dbms, accountId, service, beforeFrom, through); err != nil {
			slog.Error("spend-anomaly: facts: service series failed", "error", err, "anomaly", anomaly.Id)
			return nil
		}
	}

	facts := &spendFacts{
		AnomalyID:      anomaly.Id,
		AnomalyType:    anomaly.AnomalyType,
		Subject:        anomaly.Name,
		CurrencySymbol: cfg.CurrencySymbol,
		StartDate:      start.Format("2006-01-02"),
		ThroughDate:    through.Format("2006-01-02"),
		NormalDaily:    normal,
		Contributors:   []spendContributor{},
		Checks:         []spendCheck{},
	}
	if facts.CurrencySymbol == "" {
		facts.CurrencySymbol = "$"
	}

	byDay := map[string]float64{}
	for _, d := range subjectDays {
		byDay[d.Date.Format("2006-01-02")] += d.Amount
	}
	var since []float64
	var weekday, weekend []float64
	for d := start; !d.After(through); d = d.AddDate(0, 0, 1) {
		v, ok := byDay[d.Format("2006-01-02")]
		if !ok {
			continue
		}
		since = append(since, v)
		facts.ExtraSoFar += v - normal
		if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
			weekend = append(weekend, v)
		} else {
			weekday = append(weekday, v)
		}
	}
	if len(since) == 0 {
		return nil
	}
	facts.Days = int(through.Sub(start).Hours()/24) + 1
	facts.SinceDaily = mean(since)
	recent := since[max(0, len(since)-7):]
	facts.RecentDaily = mean(recent)
	facts.MonthlyIfStays = facts.RecentDaily * 30

	billingGaps := missingDays(accountDays, start.AddDate(0, 0, -3), start.AddDate(0, 0, -1))
	facts.Kind = spendKind(anomaly, since, facts.Days, billingGaps)

	if len(billingGaps) > 0 {
		facts.Checks = append(facts.Checks, spendCheck{Check: "billing_gap", Status: "found", Dates: billingGaps})
	}
	if len(weekday) > 0 && len(weekend) > 0 && len(since) >= 7 {
		wd, we := mean(weekday), mean(weekend)
		status := "ruled_out"
		if we < spendWeekendDip*wd {
			status = "found"
		}
		facts.Checks = append(facts.Checks, spendCheck{Check: "weekly_pattern", Status: status, WeekdayDaily: wd, WeekendDaily: we})
	}

	beforeDays := len(presentDays(accountDays, beforeFrom, start.AddDate(0, 0, -1)))
	sinceDays := len(presentDays(accountDays, start, through))
	contributors, otherCount, others, err := spendContributors(dbms, accountId, service, start, through, cfg.BaselineDays, beforeDays, sinceDays)
	if err != nil {
		slog.Error("spend-anomaly: facts: contributors failed", "error", err, "anomaly", anomaly.Id)
	} else {
		facts.Contributors, facts.OtherCount, facts.Others = contributors, otherCount, others
	}
	facts.ContributorKind = "service"
	if service != "" {
		facts.ContributorKind = "resource"
		if len(facts.Contributors) > 0 && facts.Contributors[0].FirstSeen != "" {
			top := facts.Contributors[0]
			status := "ruled_out"
			if isNewAt(top.FirstSeen, start) {
				status = "found"
			}
			facts.Checks = append(facts.Checks, spendCheck{Check: "top_contributor_age", Status: status, Name: top.Name, FirstSeen: top.FirstSeen})
		}
	}
	if burst := newResourceBurst(dbms, accountId, start); burst != nil {
		facts.Checks = append(facts.Checks, *burst)
	}
	facts.Context = buildSpendContext(dbms, anomaly, accountId, facts, start)
	return facts
}

// spendKind applies the rule-based labels: a person explaining the anomaly may
// say why a label fits, never choose it.
func spendKind(anomaly *Anomaly, since []float64, days int, billingGaps []string) string {
	_, resolved := anomaly.OldValue["end_date"]
	switch {
	case len(billingGaps) > 0:
		return spendKindDataProblem
	case resolved && days <= 3:
		return spendKindSpike
	case days < 7 || len(since) < 10:
		// Too few days at the new level to tell a step from a ramp.
		return spendKindNotYetClear
	}
	last := mean(since[len(since)-7:])
	prev := mean(since[max(0, len(since)-14) : len(since)-7])
	switch {
	case prev <= 0:
		return spendKindNotYetClear
	case last > prev*(1+spendSteadyBand):
		return spendKindGrowing
	case last >= prev*(1-spendSteadyBand):
		return spendKindNewNormal
	default:
		return spendKindNotYetClear
	}
}

func spendSeries(dbms *database.DatabaseManager, accountId, service string, from, through time.Time) ([]spendDay, error) {
	var days []spendDay
	if service == "" {
		err := dbms.Db.Select(&days, `
			SELECT s.date::date AS d, SUM(s.amount) AS amount
			FROM spends s
			WHERE s.cloud_account = $1 AND s.exclude_aggregate = false
			  AND s.date >= $2::date AND s.date < $3::date + 1
			GROUP BY 1 ORDER BY 1
		`, accountId, from.Format("2006-01-02"), through.Format("2006-01-02"))
		return days, err
	}
	err := dbms.Db.Select(&days, `
		SELECT s.date::date AS d, SUM(s.amount) AS amount
		FROM spends s
		INNER JOIN cloud_resourses cr ON s.cloud_resource_id = cr.id
		WHERE s.cloud_account = $1 AND s.exclude_aggregate = false AND cr.service_name = $4
		  AND s.date >= $2::date AND s.date < $3::date + 1
		GROUP BY 1 ORDER BY 1
	`, accountId, from.Format("2006-01-02"), through.Format("2006-01-02"), service)
	return days, err
}

// spendContributors splits the subject's spend by resource (a service anomaly)
// or by service (an account anomaly): each one's daily average before the
// anomaly began and since, and its share of the rise. Averages divide by the
// days the account sent spend, so a gap in billing does not read as a drop.
func spendContributors(dbms *database.DatabaseManager, accountId, service string, start, through time.Time, baselineDays, beforeDays, sinceDays int) ([]spendContributor, int, *spendContributor, error) {
	if beforeDays == 0 || sinceDays == 0 {
		return []spendContributor{}, 0, nil, nil
	}
	type row struct {
		Name        string  `db:"name"`
		ResourceID  *string `db:"resource_id"`
		Region      *string `db:"region"`
		FirstSeen   *string `db:"first_seen"`
		BeforeTotal float64 `db:"before_total"`
		SinceTotal  float64 `db:"since_total"`
		AllBefore   float64 `db:"all_before"`
		AllSince    float64 `db:"all_since"`
		AllCount    int     `db:"all_count"`
	}
	// Grouped per resource (a service anomaly) or per service (an account
	// anomaly); only the top rows leave the database, with the totals over all
	// of them taken before the limit so shares and "others" stay whole.
	group := `cr.service_name AS name, NULL::text AS resource_id, NULL::text AS region, NULL::text AS first_seen`
	groupBy := `cr.service_name`
	filter := `AND cr.service_name IS NOT NULL AND cr.service_name != ''`
	args := []any{accountId, start.Format("2006-01-02"), through.Format("2006-01-02"), baselineDays, sinceDays, beforeDays, spendBreakdownRows}
	if service != "" {
		group = `COALESCE(NULLIF(cr.name, ''), cr.resourse_id) AS name, cr.id::text AS resource_id, cr.region, cr.first_seen::date::text AS first_seen`
		groupBy = `cr.id, cr.name, cr.resourse_id, cr.region, cr.first_seen`
		filter = `AND cr.service_name = $8`
		args = append(args, service)
	}
	var rows []row
	err := dbms.Db.Select(&rows, `
		WITH per AS (
			SELECT `+group+`,
			       COALESCE(SUM(s.amount) FILTER (WHERE s.date < $2::date), 0) AS before_total,
			       COALESCE(SUM(s.amount) FILTER (WHERE s.date >= $2::date), 0) AS since_total
			FROM spends s
			INNER JOIN cloud_resourses cr ON s.cloud_resource_id = cr.id
			WHERE s.cloud_account = $1 AND s.exclude_aggregate = false `+filter+`
			  AND s.date >= $2::date - $4::int AND s.date < $3::date + 1
			GROUP BY `+groupBy+`
		)
		SELECT per.*,
		       SUM(before_total) OVER () AS all_before,
		       SUM(since_total) OVER () AS all_since,
		       COUNT(*) OVER () AS all_count
		FROM per
		ORDER BY since_total / $5::float8 - before_total / $6::float8 DESC
		LIMIT $7
	`, args...)
	if err != nil {
		return nil, 0, nil, err
	}
	if len(rows) == 0 {
		return []spendContributor{}, 0, nil, nil
	}

	rise := rows[0].AllSince/float64(sinceDays) - rows[0].AllBefore/float64(beforeDays)
	shareOf := func(c spendContributor) *float64 {
		if rise <= 0 {
			return nil
		}
		share := (c.SinceDaily - c.BeforeDaily) / rise
		return &share
	}
	top := make([]spendContributor, 0, len(rows))
	var topBefore, topSince float64
	for _, r := range rows {
		c := spendContributor{Name: r.Name, BeforeDaily: r.BeforeTotal / float64(beforeDays), SinceDaily: r.SinceTotal / float64(sinceDays)}
		if r.ResourceID != nil {
			c.ResourceID = *r.ResourceID
		}
		if r.Region != nil {
			c.Region = *r.Region
		}
		if r.FirstSeen != nil {
			c.FirstSeen = *r.FirstSeen
		}
		c.Share = shareOf(c)
		topBefore += c.BeforeDaily
		topSince += c.SinceDaily
		top = append(top, c)
	}
	otherCount := rows[0].AllCount - len(rows)
	if otherCount <= 0 {
		return top, 0, nil, nil
	}
	others := &spendContributor{
		Name:        "others",
		BeforeDaily: rows[0].AllBefore/float64(beforeDays) - topBefore,
		SinceDaily:  rows[0].AllSince/float64(sinceDays) - topSince,
	}
	others.Share = shareOf(*others)
	return top, otherCount, others, nil
}

// isNewAt says whether a contributor first seen on firstSeen counts as new for
// an anomaly that began on start: seen the day before it or later.
func isNewAt(firstSeen string, start time.Time) bool {
	seen, err := time.Parse("2006-01-02", firstSeen)
	return err == nil && !seen.Before(start.AddDate(0, 0, -1))
}

// newResourceBurst looks at the resources first seen in the account around the
// day the anomaly began. A day well above the usual count is reported; when the
// days just before it saw none at all, the burst is most likely inventory
// catching up after a gap rather than new resources.
func newResourceBurst(dbms *database.DatabaseManager, accountId string, start time.Time) *spendCheck {
	var days []struct {
		Date  time.Time `db:"d"`
		Count int       `db:"n"`
	}
	from := start.AddDate(0, 0, -31)
	if err := dbms.Db.Select(&days, `
		SELECT first_seen::date AS d, COUNT(*) AS n
		FROM cloud_resourses
		WHERE account = $1 AND first_seen >= $2::date AND first_seen < $3::date + 2
		GROUP BY 1
	`, accountId, from.Format("2006-01-02"), start.Format("2006-01-02")); err != nil {
		slog.Error("spend-anomaly: facts: new resource counts failed", "error", err, "account", accountId)
		return nil
	}
	counts := map[string]int{}
	for _, d := range days {
		counts[d.Date.Format("2006-01-02")] = d.Count
	}
	var usualDays []float64
	for d := from; d.Before(start.AddDate(0, 0, -3)); d = d.AddDate(0, 0, 1) {
		usualDays = append(usualDays, float64(counts[d.Format("2006-01-02")]))
	}
	usual := median(usualDays)
	threshold := max(spendBurstMultiple*usual, spendBurstMinimum)
	for d := start.AddDate(0, 0, -2); !d.After(start.AddDate(0, 0, 1)); d = d.AddDate(0, 0, 1) {
		n := counts[d.Format("2006-01-02")]
		if float64(n) <= threshold {
			continue
		}
		gap := usual > 0 && counts[d.AddDate(0, 0, -1).Format("2006-01-02")] == 0
		status := "found"
		if gap {
			status = "ruled_out"
		}
		return &spendCheck{Check: "new_resource_burst", Status: status, Date: d.Format("2006-01-02"), Count: n, Usual: usual, AfterGap: gap}
	}
	return nil
}

// spendFactsEvidence wraps the facts as an evidence card.
func spendFactsEvidence(f *spendFacts) map[string]any {
	return map[string]any{
		"type": "spend_anomaly_facts",
		"data": f,
		"additional_info": map[string]any{
			"title": "What changed",
		},
	}
}

func presentDays(days []spendDay, from, through time.Time) []string {
	var out []string
	for _, d := range days {
		day := truncDay(d.Date)
		if !day.Before(from) && !day.After(through) {
			out = append(out, day.Format("2006-01-02"))
		}
	}
	return out
}

func missingDays(days []spendDay, from, through time.Time) []string {
	seen := map[string]bool{}
	for _, d := range presentDays(days, from, through) {
		seen[d] = true
	}
	var out []string
	for d := from; !d.After(through); d = d.AddDate(0, 0, 1) {
		if !seen[d.Format("2006-01-02")] {
			out = append(out, d.Format("2006-01-02"))
		}
	}
	return out
}

func truncDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}
