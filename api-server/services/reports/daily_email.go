package reports

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
	"nudgebee/services/user"

	"github.com/jmoiron/sqlx"
)

// The three daily emails. Each has its own send record, so a failure in one
// retries only that one.
const (
	ReportDailyHighlights    = "daily_highlights"
	ReportDailyAgentStatus   = "daily_agent_status"
	ReportDailyEventsSummary = "daily_events_summary"
)

const (
	dailyEmailConfigType       = "daily_email_settings"
	dailyEmailSendHourKey      = "send_hour_utc"
	dailyEmailSubjectPrefixKey = "subject_prefix"

	// DefaultDailyEmailSendHourUTC is the hour the daily emails went out before
	// tenants could choose one.
	DefaultDailyEmailSendHourUTC = 5
	// MaxDailyEmailSubjectPrefix keeps the counts in the subject visible in a
	// phone inbox.
	MaxDailyEmailSubjectPrefix = 20

	// A send slot stays due this long after its hour, so a late or missed run
	// is caught up by a later one.
	dailyEmailSlotWindow = 6 * time.Hour
	// A claim that never recorded a send is free again after this long, so a
	// run that died mid-send costs an hour, not the day.
	dailyEmailStaleClaim = 15 * time.Minute
	// DailyEmailSendNowCooldown is the minimum gap between two Send now calls.
	DailyEmailSendNowCooldown = 5 * time.Minute
)

const (
	outcomeQueued  = "queued"
	outcomeSkipped = "skipped"
	outcomeFailed  = "failed"

	skipNoConnectedClusters   = "no connected clusters"
	skipNoActiveUsers         = "no active users"
	skipNoOpenInsights        = "no open insights"
	skipNoAccounts            = "no active accounts"
	skipNothingNeedsAttention = "nothing needs attention"
	skipTooManyIssues         = "too many issues to summarise"
)

// DailyEmailOutcome is what happened to one daily email for one tenant.
type DailyEmailOutcome struct {
	Report string `json:"report"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

func queuedEmail(report string) DailyEmailOutcome {
	return DailyEmailOutcome{Report: report, Status: outcomeQueued}
}

func skippedEmail(report, reason string) DailyEmailOutcome {
	return DailyEmailOutcome{Report: report, Status: outcomeSkipped, Reason: reason}
}

func (o DailyEmailOutcome) record() string {
	if o.Reason == "" {
		return o.Status
	}
	return o.Status + ": " + o.Reason
}

// DailyEmailSettings is a tenant's choice of send hour and subject prefix.
type DailyEmailSettings struct {
	SendHourUTC   int    `json:"send_hour_utc" mapstructure:"send_hour_utc"`
	SubjectPrefix string `json:"subject_prefix" mapstructure:"subject_prefix"`
}

// DailyEmailSettingsView is the settings as the app shows them, with when the
// next scheduled send is due.
type DailyEmailSettingsView struct {
	DailyEmailSettings
	NextSendAt time.Time `json:"next_send_at"`
}

func defaultDailyEmailSettings() DailyEmailSettings {
	return DailyEmailSettings{SendHourUTC: DefaultDailyEmailSendHourUTC}
}

// dailyEmailOptions shape one send: the subject prefix, and for Send now the
// markers that let notifications-server deliver past a Don't send rule, or to
// the caller alone.
type dailyEmailOptions struct {
	subjectPrefix string
	manual        bool
	onlyMeEmail   string
}

// prefixed puts the tenant's subject prefix in front of a subject.
func (o dailyEmailOptions) prefixed(subject string) string {
	if o.subjectPrefix == "" {
		return subject
	}
	return o.subjectPrefix + " " + subject
}

func (o dailyEmailOptions) apply(message map[string]interface{}) {
	if subject, ok := message["subject"].(string); ok {
		message["subject"] = o.prefixed(subject)
	}
	if o.manual {
		message["manual"] = true
	}
	if o.onlyMeEmail != "" {
		message["only_me"] = true
		message["email"] = []string{o.onlyMeEmail}
	}
}

// dailyEmailRecipients returns the tenant's active people, or the caller alone
// for an "only me" send. A non-empty reason means there is no one to send to.
func dailyEmailRecipients(context *security.RequestContext, tenantId string, opts dailyEmailOptions) ([]string, string, error) {
	if opts.onlyMeEmail != "" {
		return []string{opts.onlyMeEmail}, "", nil
	}
	users, err := user.GetUserByTenant(context, tenantId)
	if err != nil {
		return nil, "", fmt.Errorf("listing users: %w", err)
	}
	if len(users) == 0 {
		return nil, skipNoActiveUsers, nil
	}
	return getEmailsFromUsers(users), "", nil
}

type dailyEmailSender func(*security.RequestContext, models.Tenant, dailyEmailOptions) (DailyEmailOutcome, error)

var dailyEmailSenders = []struct {
	report string
	send   dailyEmailSender
}{
	{ReportDailyHighlights, sendDailyHighlights},
	{ReportDailyAgentStatus, sendDailyAgentStatus},
	{ReportDailyEventsSummary, sendDailyEventsSummary},
}

// ----------------------------------------------------------------- settings --

// SanitizeDailyEmailSubjectPrefix trims the prefix and drops control
// characters, so it cannot break the email header.
func SanitizeDailyEmailSubjectPrefix(prefix string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, prefix)
	return strings.TrimSpace(cleaned)
}

func validateDailyEmailSettings(s DailyEmailSettings) (DailyEmailSettings, error) {
	if s.SendHourUTC < 0 || s.SendHourUTC > 23 {
		return s, errors.New("send hour must be between 0 and 23")
	}
	s.SubjectPrefix = SanitizeDailyEmailSubjectPrefix(s.SubjectPrefix)
	if utf8.RuneCountInString(s.SubjectPrefix) > MaxDailyEmailSubjectPrefix {
		return s, fmt.Errorf("subject prefix must be at most %d characters", MaxDailyEmailSubjectPrefix)
	}
	return s, nil
}

func parseSendHour(value string) int {
	hour, err := strconv.Atoi(value)
	if err != nil || hour < 0 || hour > 23 {
		return DefaultDailyEmailSendHourUTC
	}
	return hour
}

// listDailyEmailSettings returns every tenant's saved settings; a tenant
// missing from the map uses the defaults.
func listDailyEmailSettings(db *sqlx.DB) (map[string]DailyEmailSettings, error) {
	var rows []struct {
		TenantId string `db:"tenant_id"`
		Key      string `db:"key"`
		Value    string `db:"value"`
	}
	err := db.Select(&rows, `
		SELECT tenant_id, key, value FROM configuration_store
		WHERE config_type = $1 AND is_active AND account_id IS NULL AND tenant_id IS NOT NULL`,
		dailyEmailConfigType)
	if err != nil {
		return nil, fmt.Errorf("listing daily email settings: %w", err)
	}
	settings := map[string]DailyEmailSettings{}
	for _, r := range rows {
		s, ok := settings[r.TenantId]
		if !ok {
			s = defaultDailyEmailSettings()
		}
		switch r.Key {
		case dailyEmailSendHourKey:
			s.SendHourUTC = parseSendHour(r.Value)
		case dailyEmailSubjectPrefixKey:
			s.SubjectPrefix = SanitizeDailyEmailSubjectPrefix(r.Value)
		}
		settings[r.TenantId] = s
	}
	return settings, nil
}

func getDailyEmailSettings(db *sqlx.DB, tenantId string) (DailyEmailSettings, error) {
	var rows []struct {
		Key   string `db:"key"`
		Value string `db:"value"`
	}
	err := db.Select(&rows, `
		SELECT key, value FROM configuration_store
		WHERE tenant_id = $1 AND config_type = $2 AND is_active AND account_id IS NULL`,
		tenantId, dailyEmailConfigType)
	if err != nil {
		return DailyEmailSettings{}, fmt.Errorf("reading daily email settings: %w", err)
	}
	s := defaultDailyEmailSettings()
	for _, r := range rows {
		switch r.Key {
		case dailyEmailSendHourKey:
			s.SendHourUTC = parseSendHour(r.Value)
		case dailyEmailSubjectPrefixKey:
			s.SubjectPrefix = SanitizeDailyEmailSubjectPrefix(r.Value)
		}
	}
	return s, nil
}

// requireTenant admits a tenant admin, a super admin or a custom role holding
// the action's tenant-wide grant, and returns the caller's tenant.
func requireTenant(context *security.RequestContext, access security.SecurityAccessType) (string, error) {
	sc := context.GetSecurityContext()
	if !sc.CanAccessTenant(access) {
		return "", common.ErrorUnauthorized("You are not allowed to manage the daily email")
	}
	tenantId := sc.GetTenantId()
	if tenantId == "" {
		return "", common.ErrorUnauthorized("Unauthorized")
	}
	return tenantId, nil
}

// GetDailyEmailSettings returns the caller's tenant's settings.
func GetDailyEmailSettings(context *security.RequestContext) (DailyEmailSettingsView, error) {
	tenantId, err := requireTenant(context, security.SecurityAccessTypeRead)
	if err != nil {
		return DailyEmailSettingsView{}, err
	}
	dbm, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return DailyEmailSettingsView{}, err
	}
	s, err := getDailyEmailSettings(dbm.Db, tenantId)
	if err != nil {
		return DailyEmailSettingsView{}, err
	}
	return dailyEmailSettingsView(dbm.Db, tenantId, s, time.Now())
}

func dailyEmailSettingsView(db *sqlx.DB, tenantId string, s DailyEmailSettings, now time.Time) (DailyEmailSettingsView, error) {
	sent, err := sentDailyEmailDates(db, tenantId, now)
	if err != nil {
		return DailyEmailSettingsView{}, err
	}
	return DailyEmailSettingsView{DailyEmailSettings: s, NextSendAt: nextDailyEmailSend(now, s.SendHourUTC, sent)}, nil
}

// UpsertDailyEmailSettings saves the caller's tenant's settings and returns
// them as stored.
func UpsertDailyEmailSettings(context *security.RequestContext, request DailyEmailSettings) (DailyEmailSettingsView, error) {
	tenantId, err := requireTenant(context, security.SecurityAccessTypeUpdate)
	if err != nil {
		return DailyEmailSettingsView{}, err
	}
	s, err := validateDailyEmailSettings(request)
	if err != nil {
		return DailyEmailSettingsView{}, err
	}
	dbm, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return DailyEmailSettingsView{}, err
	}
	tx, err := dbm.Db.Beginx()
	if err != nil {
		return DailyEmailSettingsView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// The conflict target repeats the predicate of the tenant-scoped unique
	// index on configuration_store; without it Postgres cannot match the index.
	for key, value := range map[string]string{
		dailyEmailSendHourKey:      strconv.Itoa(s.SendHourUTC),
		dailyEmailSubjectPrefixKey: s.SubjectPrefix,
	} {
		_, err = tx.Exec(`
			INSERT INTO configuration_store (config_type, key, value, tenant_id, created_by)
			VALUES ($1, $2, $3, $4, NULLIF($5, '')::uuid)
			ON CONFLICT (tenant_id, config_type, key) WHERE is_active AND account_id IS NULL
			DO UPDATE SET value = EXCLUDED.value`,
			dailyEmailConfigType, key, value, tenantId, context.GetSecurityContext().GetUserId())
		if err != nil {
			return DailyEmailSettingsView{}, fmt.Errorf("saving daily email settings: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return DailyEmailSettingsView{}, err
	}
	return dailyEmailSettingsView(dbm.Db, tenantId, s, time.Now())
}

// ----------------------------------------------------------------- dispatch --

// dueSlotDate returns the UTC date of the tenant's send slot that is due at
// now: today's or yesterday's hour, reached less than dailyEmailSlotWindow ago.
func dueSlotDate(now time.Time, sendHourUTC int) (time.Time, bool) {
	now = now.UTC()
	for daysBack := 0; daysBack <= 1; daysBack++ {
		slot := time.Date(now.Year(), now.Month(), now.Day()-daysBack, sendHourUTC, 0, 0, 0, time.UTC)
		if !now.Before(slot) && now.Sub(slot) < dailyEmailSlotWindow {
			return time.Date(slot.Year(), slot.Month(), slot.Day(), 0, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

// sentDailyEmailDates returns the slot dates, from yesterday on, whose
// scheduled emails have gone out (or been skipped). Other reports share the
// table, so only the daily emails' rows count.
func sentDailyEmailDates(db *sqlx.DB, tenantId string, now time.Time) (map[string]bool, error) {
	var dates []string
	err := db.Select(&dates, `
		SELECT DISTINCT to_char(report_date, 'YYYY-MM-DD') FROM report_dispatch_log
		WHERE tenant_id = $1 AND kind = 'scheduled' AND sent_at IS NOT NULL AND report_date >= $2
		  AND report IN ($3, $4, $5)`,
		tenantId, now.UTC().AddDate(0, 0, -1).Format("2006-01-02"),
		ReportDailyHighlights, ReportDailyAgentStatus, ReportDailyEventsSummary)
	if err != nil {
		return nil, fmt.Errorf("reading sent daily emails: %w", err)
	}
	sent := make(map[string]bool, len(dates))
	for _, d := range dates {
		sent[d] = true
	}
	return sent, nil
}

// nextDailyEmailSend is when the next scheduled send happens: the first slot,
// from yesterday's on, that has not gone out. A slot still in its catch-up
// window goes out at the next hourly run; one whose window has passed is
// skipped for that day, as the dispatch does.
func nextDailyEmailSend(now time.Time, sendHourUTC int, sent map[string]bool) time.Time {
	now = now.UTC()
	for days := -1; ; days++ {
		slot := time.Date(now.Year(), now.Month(), now.Day()+days, sendHourUTC, 0, 0, 0, time.UTC)
		if sent[slot.Format("2006-01-02")] {
			continue
		}
		if slot.After(now) {
			return slot
		}
		if now.Sub(slot) < dailyEmailSlotWindow {
			return now.Truncate(time.Hour).Add(time.Hour)
		}
	}
}

type dispatchClaim struct {
	Id        string    `db:"id"`
	CreatedAt time.Time `db:"created_at"`
}

// claimDailyEmail takes the scheduled send of one report for one tenant and
// day. It succeeds for a new slot, or for a claim that never recorded a send
// and is older than dailyEmailStaleClaim; otherwise ok is false.
func claimDailyEmail(db *sqlx.DB, tenantId, report string, reportDate time.Time) (dispatchClaim, bool, error) {
	var claim dispatchClaim
	// The conflict target repeats the partial unique index's predicate, and the
	// table is aliased so the WHERE below cannot be read as EXCLUDED's columns.
	err := db.Get(&claim, `
		INSERT INTO report_dispatch_log AS d (tenant_id, report, report_date, kind)
		VALUES ($1, $2, $3, 'scheduled')
		ON CONFLICT (tenant_id, report, report_date) WHERE kind = 'scheduled'
		DO UPDATE SET created_at = now()
		WHERE d.sent_at IS NULL AND d.created_at < now() - make_interval(secs => $4)
		RETURNING d.id, d.created_at`,
		tenantId, report, reportDate.Format("2006-01-02"), dailyEmailStaleClaim.Seconds())
	if errors.Is(err, sql.ErrNoRows) {
		return dispatchClaim{}, false, nil
	}
	if err != nil {
		return dispatchClaim{}, false, fmt.Errorf("claiming %s: %w", report, err)
	}
	return claim, true, nil
}

// completeDailyEmail records the outcome of a claimed send. created_at fences
// the row, so a run that lost its claim to a later run changes nothing.
func completeDailyEmail(db *sqlx.DB, claim dispatchClaim, outcome DailyEmailOutcome) error {
	_, err := db.Exec(`
		UPDATE report_dispatch_log SET sent_at = now(), outcome = $3
		WHERE id = $1 AND created_at = $2`,
		claim.Id, claim.CreatedAt, outcome.record())
	return err
}

// releaseDailyEmail frees a claim whose send failed, so the next run retries.
func releaseDailyEmail(db *sqlx.DB, claim dispatchClaim) error {
	_, err := db.Exec(`
		DELETE FROM report_dispatch_log
		WHERE id = $1 AND created_at = $2 AND sent_at IS NULL`,
		claim.Id, claim.CreatedAt)
	return err
}

// RunDailyEmailDispatch is the hourly entry point: for every tenant whose send
// slot is due, it claims and sends each daily email not yet sent for that slot.
func RunDailyEmailDispatch(context *security.RequestContext, now time.Time) error {
	dbm, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return err
	}
	tenants, err := tenant.ListTenantsWithActiveAccounts(context, false)
	if err != nil {
		return fmt.Errorf("listing tenants: %w", err)
	}
	settings, err := listDailyEmailSettings(dbm.Db)
	if err != nil {
		return err
	}

	var queued, skipped, failed int
	for _, t := range tenants {
		s, ok := settings[t.Id]
		if !ok {
			s = defaultDailyEmailSettings()
		}
		reportDate, due := dueSlotDate(now, s.SendHourUTC)
		if !due {
			continue
		}
		opts := dailyEmailOptions{subjectPrefix: s.SubjectPrefix}
		for _, sender := range dailyEmailSenders {
			claim, claimed, err := claimDailyEmail(dbm.Db, t.Id, sender.report, reportDate)
			if err != nil {
				context.GetLogger().Error("daily email: claim failed", "tenant", t.Id, "report", sender.report, "error", err)
				failed++
				continue
			}
			if !claimed {
				continue
			}
			outcome, err := sender.send(context, t, opts)
			if err != nil {
				context.GetLogger().Error("daily email: send failed, will retry", "tenant", t.Id, "report", sender.report, "error", err)
				failed++
				if err := releaseDailyEmail(dbm.Db, claim); err != nil {
					context.GetLogger().Error("daily email: releasing claim failed", "tenant", t.Id, "report", sender.report, "error", err)
				}
				continue
			}
			if outcome.Status == outcomeQueued {
				queued++
			} else {
				skipped++
			}
			if err := completeDailyEmail(dbm.Db, claim, outcome); err != nil {
				context.GetLogger().Error("daily email: recording send failed", "tenant", t.Id, "report", sender.report, "error", err)
			}
		}
	}
	context.GetLogger().Info("daily email dispatch done", "hour_utc", now.UTC().Hour(), "tenants", len(tenants), "queued", queued, "skipped", skipped, "failed", failed)
	return nil
}

// ----------------------------------------------------------------- send now --

// SendNowRequest is the Send now action's input.
type SendNowRequest struct {
	OnlyMe bool `json:"only_me" mapstructure:"only_me"`
}

// reserveSendNow holds the tenant's Send now slot: it refuses a call within
// DailyEmailSendNowCooldown of the last one, then writes one manual row per
// email. The advisory lock makes two quick clicks take turns.
func reserveSendNow(db *sqlx.DB, tenantId, userId string, now time.Time) (map[string]string, error) {
	tx, err := db.Beginx()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext($1))`, "daily_email_send_now:"+tenantId); err != nil {
		return nil, err
	}
	var last sql.NullTime
	if err := tx.Get(&last, `SELECT max(created_at) FROM report_dispatch_log WHERE tenant_id = $1 AND kind = 'manual'`, tenantId); err != nil {
		return nil, err
	}
	if last.Valid {
		if wait := DailyEmailSendNowCooldown - now.Sub(last.Time); wait > 0 {
			return nil, sendNowCooldownError(wait)
		}
	}
	ids := map[string]string{}
	for _, sender := range dailyEmailSenders {
		var id string
		if err := tx.Get(&id, `
			INSERT INTO report_dispatch_log (tenant_id, report, report_date, kind, created_at, created_by)
			VALUES ($1, $2, $3, 'manual', $4, NULLIF($5, '')::uuid) RETURNING id`,
			tenantId, sender.report, now.UTC().Format("2006-01-02"), now, userId); err != nil {
			return nil, err
		}
		ids[sender.report] = id
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// sendNowCooldownError is the refusal shown in the Send now dialog, in whole
// minutes rounded up.
func sendNowCooldownError(wait time.Duration) error {
	minutes := int(math.Ceil(wait.Minutes()))
	unit := "minutes"
	if minutes == 1 {
		unit = "minute"
	}
	return common.ErrorBadRequest(fmt.Sprintf("The daily email was just sent. Try again in %d %s.", minutes, unit))
}

// SendDailyEmailNow sends the three daily emails for the caller's tenant now,
// whatever its schedule or Don't send rule, to its usual recipients or to the
// caller alone. It returns what happened to each email.
func SendDailyEmailNow(context *security.RequestContext, request SendNowRequest) ([]DailyEmailOutcome, error) {
	tenantId, err := requireTenant(context, security.SecurityAccessTypeUpdate)
	if err != nil {
		return nil, err
	}
	userId := context.GetSecurityContext().GetUserId()
	dbm, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, err
	}
	t, err := tenant.GetTenant(context, tenantId)
	if err != nil {
		return nil, fmt.Errorf("reading tenant: %w", err)
	}
	settings, err := getDailyEmailSettings(dbm.Db, tenantId)
	if err != nil {
		return nil, err
	}
	opts := dailyEmailOptions{subjectPrefix: settings.SubjectPrefix, manual: true}
	if request.OnlyMe {
		if userId == "" {
			return nil, errors.New("a signed-in user is required to send to yourself")
		}
		caller, err := user.GetUserById(context, userId)
		if err != nil {
			return nil, fmt.Errorf("reading user: %w", err)
		}
		opts.onlyMeEmail = caller.Username
	}

	rows, err := reserveSendNow(dbm.Db, tenantId, userId, time.Now())
	if err != nil {
		return nil, err
	}

	outcomes := make([]DailyEmailOutcome, 0, len(dailyEmailSenders))
	for _, sender := range dailyEmailSenders {
		outcome, err := sender.send(context, t, opts)
		if err != nil {
			context.GetLogger().Error("daily email send now failed", "tenant", tenantId, "report", sender.report, "error", err)
			outcome = DailyEmailOutcome{Report: sender.report, Status: outcomeFailed, Reason: "could not be queued"}
		}
		if _, err := dbm.Db.Exec(`UPDATE report_dispatch_log SET sent_at = now(), outcome = $2 WHERE id = $1`,
			rows[sender.report], outcome.record()); err != nil {
			context.GetLogger().Error("daily email send now: recording outcome failed", "tenant", tenantId, "report", sender.report, "error", err)
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}
