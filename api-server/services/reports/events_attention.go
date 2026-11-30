package reports

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"nudgebee/services/common"
)

// Limits on what one email lists. The rest is behind a link.
const (
	attentionFocusRows    = 10 // table rows for production, or for everything when not split
	attentionOtherRows    = 5  // table rows for non-prod when split
	attentionDetailRows   = 5  // accounts that get an issue list
	attentionIssueRows    = 5  // issues listed per account
	attentionQuietNamed   = 8  // quiet accounts are named up to this many, then counted
	attentionTopTypes     = 3  // alert types named per account
	attentionPreheaderMax = 90
)

const envProd = "prod"

// AttentionPayload is the email's data. Every number and sentence the
// template shows is decided here; the template only lays it out.
type AttentionPayload struct {
	Subject        string           `json:"subject"`
	Preheader      string           `json:"preheader"`
	Split          bool             `json:"split"`
	Total          int              `json:"total"`
	FocusTotal     int              `json:"focus_total"`
	OtherTotal     int              `json:"other_total"`
	P0Focus        int              `json:"p0_focus"`
	P0Where        string           `json:"p0_where"`
	NewFocus       int              `json:"new_focus"`
	YesterdayFocus int              `json:"yesterday_focus"`
	UnrankedTotal  int              `json:"unranked_total"`
	MixedKinds     bool             `json:"mixed_kinds"`
	Groups         []AttentionGroup `json:"groups"`
	CTALabel       string           `json:"cta_label"`
	CTALink        string           `json:"cta_link"`
	Funnel         AttentionFunnel  `json:"funnel"`
	NoiseSource    *AttentionNoise  `json:"noise_source"`
}

// AttentionGroup is the table's Production or Non-prod section, or the whole
// table when the tenant has no account labelled production.
type AttentionGroup struct {
	Label        string             `json:"label"`
	Accounts     []AttentionAccount `json:"accounts"`
	MoreAccounts int                `json:"more_accounts"`
	MoreIssues   int                `json:"more_issues"`
	Quiet        []string           `json:"quiet"`
	QuietCount   int                `json:"quiet_count"`
	ListLink     string             `json:"list_link"`
}

// AttentionAccount is one table row, and its issue list when it has one.
type AttentionAccount struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Kind       string           `json:"kind"`
	Env        string           `json:"env"`
	Need       int              `json:"need"`
	P0         int              `json:"p0"`
	P1         int              `json:"p1"`
	Yesterday  int              `json:"yesterday"`
	TopTypes   []AttentionType  `json:"top_types"`
	MoreTypes  int              `json:"more_types"`
	ListLink   string           `json:"list_link"`
	ShowDetail bool             `json:"show_detail"`
	Issues     []AttentionIssue `json:"issues"`
	More       int              `json:"more"`
}

// AttentionType is an alert type and how many issues it covers.
type AttentionType struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

// AttentionIssue is one listed issue.
type AttentionIssue struct {
	Priority   string `json:"priority"`
	Title      string `json:"title"`
	EventCount int    `json:"event_count"`
	LastSeen   string `json:"last_seen"`
	IsNew      bool   `json:"is_new"`
	Since      string `json:"since"`
	Link       string `json:"link"`
}

// AttentionFunnel is the footer's account of what was left out.
type AttentionFunnel struct {
	Events   int `json:"events"`
	Issues   int `json:"issues"`
	P2P3     int `json:"p2p3"`
	Closed   int `json:"closed"`
	OwnAgent int `json:"own_agent"`
}

// AttentionNoise is the alert type that put the most issues outside the count.
type AttentionNoise struct {
	Account string `json:"account"`
	Type    string `json:"type"`
	Issues  int    `json:"issues"`
	Events  int    `json:"events"`
	Link    string `json:"link"`
}

// attentionAccountInfo is what the email shows about an account.
type attentionAccountInfo struct {
	ID       string
	Name     string
	Env      string
	Provider string
}

// attentionPlan is the counts arranged into the email, before the issue
// lists are fetched for the accounts in Detail.
type attentionPlan struct {
	payload AttentionPayload
	detail  []string // accounts to list issues for, in display order
	window  attentionWindow
	accts   map[string]*AttentionAccount
}

type attentionWindow struct {
	start, end time.Time
	baseURL    string
}

// perAccount gathers one account's counts.
type perAccount struct {
	info                        attentionAccountInfo
	need, p0, p1, newNeed, yday int
	types                       map[string]int
	present                     bool // had an issue today that is not config-change or own-agent
}

// planAttention arranges the counts into the email's groups, totals and
// footer, and picks the accounts whose issues get listed.
func planAttention(rows []attentionCountRow, accounts []attentionAccountInfo, now time.Time, baseURL string) attentionPlan {
	w := attentionWindow{start: now.Add(-24 * time.Hour), end: now, baseURL: strings.TrimRight(baseURL, "/")}
	byID := map[string]*perAccount{}
	split := false
	for _, a := range accounts {
		byID[a.ID] = &perAccount{info: a, types: map[string]int{}}
		if a.Env == envProd {
			split = true
		}
	}

	p := AttentionPayload{Split: split, Groups: []AttentionGroup{}}
	noise := map[noiseKey][2]int{}

	for _, r := range rows {
		acc := byID[r.AccountID]
		if acc == nil {
			continue
		}
		if r.Day == attentionDayYesterday {
			if r.Bucket == bucketNeed {
				acc.yday += r.Issues
			}
			continue
		}
		p.Funnel.Events += r.Events
		switch r.Bucket {
		case bucketConfig:
			continue
		case bucketOwn:
			p.Funnel.OwnAgent += r.Issues
			continue
		}
		acc.present = true
		p.Funnel.Issues += r.Issues
		switch r.Bucket {
		case bucketNeed:
			acc.need += r.Issues
			acc.newNeed += r.NewIssues
			if r.Rank.String == "P0" {
				acc.p0 += r.Issues
			} else {
				acc.p1 += r.Issues
			}
			acc.types[r.AggregationKey] += r.Issues
		case bucketLow:
			p.Funnel.P2P3 += r.Issues
			k := noiseKey{r.AccountID, r.AggregationKey}
			v := noise[k]
			noise[k] = [2]int{v[0] + r.Issues, v[1] + r.Events}
		case bucketClosed:
			p.Funnel.Closed += r.Issues
		case bucketUnranked:
			p.UnrankedTotal += r.Issues
		}
	}

	plan := attentionPlan{window: w, accts: map[string]*AttentionAccount{}}

	// Rows, best first: most P0, then most issues, then name.
	var present []*perAccount
	kinds := map[string]bool{}
	for _, acc := range byID {
		if acc.present {
			present = append(present, acc)
			kinds[accountKind(acc.info.Provider)] = true
		}
	}
	sort.Slice(present, func(i, j int) bool {
		a, b := present[i], present[j]
		if a.p0 != b.p0 {
			return a.p0 > b.p0
		}
		if a.need != b.need {
			return a.need > b.need
		}
		return a.info.Name < b.info.Name
	})
	p.MixedKinds = len(kinds) > 1

	inFocus := func(acc *perAccount) bool { return !split || acc.info.Env == envProd }
	for _, acc := range present {
		p.Total += acc.need
		if inFocus(acc) {
			p.FocusTotal += acc.need
			p.P0Focus += acc.p0
			p.NewFocus += acc.newNeed
		} else {
			p.OtherTotal += acc.need
		}
	}
	// Yesterday counts every account, including ones that were quiet today.
	for _, acc := range byID {
		if inFocus(acc) {
			p.YesterdayFocus += acc.yday
		}
	}

	build := func(label string, members []*perAccount, maxRows int) *AttentionGroup {
		if len(members) == 0 {
			return nil
		}
		g := &AttentionGroup{Label: label, Accounts: []AttentionAccount{}}
		var needIDs []string
		for _, acc := range members {
			if acc.need == 0 {
				g.Quiet = append(g.Quiet, acc.info.Name)
				continue
			}
			needIDs = append(needIDs, acc.info.ID)
			if len(g.Accounts) >= maxRows {
				g.MoreAccounts++
				g.MoreIssues += acc.need
				continue
			}
			row := AttentionAccount{
				ID: acc.info.ID, Name: acc.info.Name, Kind: accountKind(acc.info.Provider), Env: acc.info.Env,
				Need: acc.need, P0: acc.p0, P1: acc.p1, Yesterday: acc.yday,
				ListLink: w.needLink([]string{acc.info.ID}),
			}
			row.TopTypes, row.MoreTypes = topTypes(acc.types)
			g.Accounts = append(g.Accounts, row)
		}
		sort.Strings(g.Quiet)
		g.QuietCount = len(g.Quiet)
		if g.QuietCount > attentionQuietNamed {
			g.Quiet = nil
		}
		g.ListLink = w.needLink(needIDs)
		return g
	}

	var focus, other []*perAccount
	for _, acc := range present {
		if inFocus(acc) {
			focus = append(focus, acc)
		} else {
			other = append(other, acc)
		}
	}
	if split {
		if g := build("Production", focus, attentionFocusRows); g != nil {
			p.Groups = append(p.Groups, *g)
		}
		if g := build("Non-prod", other, attentionOtherRows); g != nil {
			p.Groups = append(p.Groups, *g)
		}
	} else if g := build("", focus, attentionFocusRows); g != nil {
		p.Groups = append(p.Groups, *g)
	}

	// Issue lists: production when it has issues, else non-prod; everything
	// when the tenant has no production label.
	listFrom := focus
	if split && p.FocusTotal == 0 {
		listFrom = other
	}
	for _, acc := range listFrom {
		if acc.need > 0 && len(plan.detail) < attentionDetailRows {
			plan.detail = append(plan.detail, acc.info.ID)
		}
	}

	p.P0Where = p0Where(focus, split)
	p.CTALabel, p.CTALink = w.cta(p, focus, other)

	if best, ok := noisiest(noise); ok {
		acc := byID[best.account]
		v := noise[best]
		p.NoiseSource = &AttentionNoise{
			Account: acc.info.Name, Type: alertTypeLabel(best.key), Issues: v[0], Events: v[1],
			Link: w.listLink(url.Values{"accountIds": {best.account}, "eventAggregationKey": {best.key}}),
		}
	}

	plan.payload = p
	for gi := range plan.payload.Groups {
		for ai := range plan.payload.Groups[gi].Accounts {
			a := &plan.payload.Groups[gi].Accounts[ai]
			plan.accts[a.ID] = a
		}
	}
	return plan
}

// attach adds the fetched issue lists and the texts that depend on them.
func (plan *attentionPlan) attach(issues []attentionIssueRow, brand, tenantName string, now time.Time) AttentionPayload {
	wanted := map[string]bool{}
	for _, id := range plan.detail {
		wanted[id] = true
	}
	var firstP0 []string
	for _, r := range issues {
		a := plan.accts[r.AccountID]
		if a == nil || !wanted[r.AccountID] {
			continue
		}
		issue := AttentionIssue{
			Priority:   r.Rank,
			Title:      strings.TrimSpace(r.Title.String),
			EventCount: r.Events,
			LastSeen:   common.PresentationTime(r.LastSeen),
			Link:       plan.window.baseURL + "/investigate?" + url.Values{"id": {r.EventID}, "utm": {"email"}}.Encode(),
		}
		if r.FirstSeen.Valid {
			issue.IsNew = r.FirstSeen.Time.After(plan.window.start)
			issue.Since = r.FirstSeen.Time.UTC().Format("2 Jan")
		} else {
			issue.IsNew = true
		}
		a.Issues = append(a.Issues, issue)
		a.ShowDetail = true
		if r.Rank == "P0" && len(firstP0) < 3 {
			firstP0 = append(firstP0, issue.Title)
		}
	}
	for _, a := range plan.accts {
		a.More = max(0, a.Need-len(a.Issues))
	}
	p := plan.payload
	p.Preheader = preheader(p, firstP0)
	p.Subject = attentionSubject(p, brand, tenantName, now)
	return p
}

// shouldSend reports whether the email goes out: something needs attention,
// or triage left something unranked. A day with neither is skipped.
func (p AttentionPayload) shouldSend() bool {
	return p.Total > 0 || p.UnrankedTotal > 0
}

func (w attentionWindow) listLink(extra url.Values) string {
	v := url.Values{
		"status":     {"ALL"},
		"eventsView": {"unique"},
		"start_time": {strconv.FormatInt(w.start.UnixMilli(), 10)},
		"end_time":   {strconv.FormatInt(w.end.UnixMilli(), 10)},
		"utm":        {"email"},
	}
	for k, vals := range extra {
		v[k] = vals
	}
	return w.baseURL + "/troubleshoot?" + v.Encode()
}

// needLink opens the Troubleshoot list on the issues the email counts. The
// app has no Acknowledged or Investigating option, so those statuses are
// counted here but not filtered there.
func (w attentionWindow) needLink(accountIDs []string) string {
	extra := url.Values{
		"eventComputedPriority": {"P0,P1"},
		"nbStatus":              {"OPEN,ACTION_REQUIRED,DUPLICATE"},
	}
	if len(accountIDs) > 0 {
		extra["accountIds"] = []string{strings.Join(accountIDs, ",")}
	}
	return w.listLink(extra)
}

func (w attentionWindow) cta(p AttentionPayload, focus, other []*perAccount) (string, string) {
	ids := func(members []*perAccount) []string {
		var out []string
		for _, a := range members {
			if a.need > 0 {
				out = append(out, a.info.ID)
			}
		}
		return out
	}
	switch {
	case p.Total == 0:
		return "Open unranked issues", w.listLink(url.Values{"nbStatus": {"OPEN,ACTION_REQUIRED,DUPLICATE"}})
	case !p.Split:
		return "Open issues needing attention", w.needLink(ids(focus))
	case p.FocusTotal > 0:
		return "Open production issues", w.needLink(ids(focus))
	default:
		return "Open non-prod issues", w.needLink(ids(other))
	}
}

func p0Where(focus []*perAccount, split bool) string {
	var with []string
	for _, a := range focus {
		if a.p0 > 0 {
			with = append(with, a.info.Name)
		}
	}
	total := 0
	for _, a := range focus {
		total += a.p0
	}
	switch {
	case len(with) == 0:
		return ""
	case len(with) == 1 && total == 2:
		return "both on " + with[0]
	case len(with) == 1 && total > 2:
		return "all on " + with[0]
	case len(with) == 1:
		return "on " + with[0]
	case split:
		return fmt.Sprintf("on %d production accounts", len(with))
	default:
		return fmt.Sprintf("on %d accounts", len(with))
	}
}

func topTypes(types map[string]int) ([]AttentionType, int) {
	keys := make([]string, 0, len(types))
	for k := range types {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if types[keys[i]] != types[keys[j]] {
			return types[keys[i]] > types[keys[j]]
		}
		return keys[i] < keys[j]
	})
	out := []AttentionType{}
	for i, k := range keys {
		if i == attentionTopTypes {
			break
		}
		out = append(out, AttentionType{Label: alertTypeLabel(k), Count: types[k]})
	}
	return out, max(0, len(keys)-attentionTopTypes)
}

// noiseKey is an account and alert type in the footer's noise count.
type noiseKey struct{ account, key string }

func noisiest(noise map[noiseKey][2]int) (noiseKey, bool) {
	var best noiseKey
	found := false
	for k, v := range noise {
		if !found || v[0] > noise[best][0] || (v[0] == noise[best][0] && (v[1] > noise[best][1] ||
			(v[1] == noise[best][1] && (k.account < best.account || (k.account == best.account && k.key < best.key))))) {
			best, found = k, true
		}
	}
	return best, found
}

func accountKind(provider string) string {
	switch strings.ToLower(provider) {
	case "k8s":
		return "Kubernetes"
	case "selfhosted":
		return "Servers"
	case "aws":
		return "AWS"
	case "gcp":
		return "Google Cloud"
	case "azure":
		return "Azure"
	case "":
		return ""
	default:
		return provider
	}
}

// alertTypeLabels names the alert types the email lists most. Others are
// shown with their camel case split into words.
var alertTypeLabels = map[string]string{
	"job_failure":                     "Job Failure",
	"anomalycpu":                      "Anomaly CPU",
	"anomalyerrorrate":                "Anomaly Error Rate",
	"anomalylatency":                  "Anomaly Latency",
	"anomalymemory":                   "Anomaly Memory",
	"sloavailability":                 "SLO Availability",
	"latency":                         "Latency",
	"diskrunsoutofspace":              "Disk Runs Out Of Space",
	"diskrunsoutofspacein3days":       "Disk Runs Out Of Space In 3 Days",
	"applicationapifailures":          "Application API Failures",
	"higherrorcriticallogs":           "Critical errors detected in Log",
	"cputhrottlinghigh":               "CPU Throttling High Detected",
	"sloviolation":                    "SLO Violation",
	"anomaly":                         "Anomaly",
	"report_crash_loop":               "Crash Loop",
	"pod_restart":                     "Pod Restart",
	"node_not_ready":                  "Node Not Ready",
	"deployment_failed":               "Deployment Failed",
	"service_unavailable":             "Service Unavailable",
	"memory_limit_exceeded":           "Memory Limit Exceeded",
	"cpu_limit_exceeded":              "CPU Limit Exceeded",
	"storage_full":                    "Storage Full",
	"network_error":                   "Network Error",
	"config_error":                    "Configuration Error",
	"image_pull_backoff_reporter":     "Image Pull BackOff",
	"pod_oom_killer_enricher":         "Pod OOM Killed",
	"kubepodnotready":                 "Pod Not Ready",
	"kubepodcrashlooping":             "Crash Loop",
	"kubedeploymentrolloutstuck":      "Rollout Stuck",
	"kubedeploymentreplicasmismatch":  "Replica Mismatch",
	"kubestatefulsetreplicasmismatch": "Replica Mismatch",
	"kubecontainerwaiting":            "Container Waiting",
	"kubernetesvolumeoutofdiskspace":  "Volume Out Of Disk Space",
	"node_pressure":                   "Node Pressure",
}

func alertTypeLabel(key string) string {
	norm := strings.ToLower(strings.ReplaceAll(key, " ", ""))
	if label, ok := alertTypeLabels[norm]; ok {
		return label
	}
	return humanizeKey(key)
}

// humanizeKey turns "SomeAlertName" or "some_alert_name" into words. A key
// that is already a phrase ("Unable to connect to") only gets a capital.
func humanizeKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return "Other"
	}
	if strings.Contains(key, " ") {
		runes := []rune(key)
		runes[0] = unicode.ToUpper(runes[0])
		return string(runes)
	}
	var b strings.Builder
	prev := rune(0)
	for i, r := range key {
		if r == '_' || r == '-' {
			b.WriteRune(' ')
			prev = ' '
			continue
		}
		if i > 0 && unicode.IsUpper(r) && unicode.IsLower(prev) {
			b.WriteRune(' ')
		}
		b.WriteRune(r)
		prev = r
	}
	words := strings.Fields(b.String())
	for i, word := range words {
		runes := []rune(word)
		runes[0] = unicode.ToUpper(runes[0])
		words[i] = string(runes)
	}
	return strings.Join(words, " ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// headline is the subject's count clause, without brand or date.
func headline(p AttentionPayload) string {
	switch {
	case p.FocusTotal > 0 && p.Split:
		s := fmt.Sprintf("%d production %s attention", p.FocusTotal, plural(p.FocusTotal, "issue needs", "issues need"))
		if p.OtherTotal > 0 {
			s += fmt.Sprintf(" · %d on non-prod", p.OtherTotal)
		}
		return s
	case p.FocusTotal > 0:
		return fmt.Sprintf("%d %s attention", p.FocusTotal, plural(p.FocusTotal, "issue needs", "issues need"))
	case p.Total > 0:
		return fmt.Sprintf("Production clear · %d on non-prod", p.Total)
	case p.UnrankedTotal > 0:
		return fmt.Sprintf("%d unranked %s", p.UnrankedTotal, plural(p.UnrankedTotal, "issue", "issues"))
	default:
		return "Nothing needs attention"
	}
}

func attentionSubject(p AttentionPayload, brand, tenantName string, now time.Time) string {
	return brand + " · " + sanitizeTenantName(tenantName) + " · " + headline(p) + " - " + now.UTC().Format("2 Jan")
}

// preheader is the inbox preview: the P0s by name when there are any.
func preheader(p AttentionPayload, p0Titles []string) string {
	var s string
	switch {
	case len(p0Titles) > 0 && p.FocusTotal > 0:
		s = "P0: " + strings.Join(p0Titles, ", ") + "."
		if rest := p.FocusTotal - len(p0Titles); rest > 0 {
			s += fmt.Sprintf(" %d more need attention.", rest)
		}
	case p.FocusTotal > 0:
		s = headline(p) + "."
	case p.Total > 0:
		s = fmt.Sprintf("Production is clear. %d %s attention on non-prod accounts.", p.Total, plural(p.Total, "issue needs", "issues need"))
	case p.UnrankedTotal > 0:
		s = fmt.Sprintf("%d %s no triage rank yet. Open them to check.", p.UnrankedTotal, plural(p.UnrankedTotal, "issue has", "issues have"))
	}
	if runes := []rune(s); len(runes) > attentionPreheaderMax {
		s = string(runes[:attentionPreheaderMax-1]) + "…"
	}
	return s
}
