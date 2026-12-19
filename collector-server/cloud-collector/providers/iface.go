package providers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/collector/cloud/security"
	"strings"
	"time"
)

// ErrCostNotConfigured reports that an account has no billing source attached
// — no AWS Cost & Usage Report, no GCP billing_data — as distinct from having
// one that failed. Both are "no spend data", but only the latter is a fault:
//
//   - Not configured is a steady state. Cost is optional at onboarding, so an
//     account can legitimately sit here forever. The cost-report consumer ACKs
//     these without dead-lettering; otherwise every such account would poison
//     one message per day, indefinitely.
//   - Failure (revoked cur:DescribeReportDefinitions, an unreadable bucket, a
//     BigQuery error) is a fault worth retrying and worth a DLQ entry, and must
//     NOT be wrapped in this sentinel.
//
// Access to cost data that the account's credential was never granted, or that
// the billing setup blocks, is also a steady state and may be wrapped here — as
// long as the credential itself still works. AWS wraps a denied CUR read; Azure
// wraps a cost query refused while the subscription stays readable (no cost
// role, Enterprise Agreement "view charges" off, unsupported offer type).
//
// Compare with errors.ErrUnsupported, which means the provider has no billing
// concept at all. Both are benign for the queue; this one is fixable by the user.
var ErrCostNotConfigured = errors.New("cost reporting is not configured for this account")

// ErrCostFetchFailedCredentialOK reports a spend fetch that failed — throttled,
// an upstream fault, or a reason the provider did not recognise — while the
// account's credential still works: either the provider checked, or the failure
// itself came after authentication succeeded (a throttled or failed request).
//
// It is NOT benign for the queue: the job still fails and is dead-lettered, and
// "Sync now" still reports the error. It only stops the failure from marking
// the whole account disconnected, since resources, events and recommendations
// keep syncing with the same credential.
var ErrCostFetchFailedCredentialOK = errors.New("cost data could not be fetched this run")

type CloudProviderContext interface {
	GetContext() context.Context
	GetLogger() *slog.Logger
	GetSecurityContext() *security.SecurityContext
}

// QueryMetricsRequest selects metrics one of two ways, and exactly one of them
// applies per request:
//
//   - The STRUCTURED selector — ServiceName plus the metric / dimension /
//     statistic fields. The provider resolves the namespace from the service.
//   - Query — a provider-native metrics query the provider runs verbatim
//     (CloudWatch Metrics Insights SQL). It names its own namespace, metrics and
//     grouping, so ServiceName and the selector fields are ignored when it is set.
//
// ServiceName therefore carries no `validate:"required"` tag: a query-only
// request legitimately has no service. The "one or the other" rule is enforced
// at the API boundary (see api/cloud.go), which can say which one is missing.
type QueryMetricsRequest struct {
	StartDate       *time.Time          `json:"start_date"`
	EndDate         *time.Time          `json:"end_date"`
	ResourceIds     []string            `json:"resource_ids"`
	ResourceType    string              `json:"resource_type"`
	ServiceName     string              `json:"service_name"`
	Region          string              `json:"region"`
	MetricNamespace string              `json:"metric_namespace"`
	MetricNames     []string            `json:"metric_names"`
	Step            time.Duration       `json:"step"`
	Dimensions      []map[string]string `json:"dimensions,omitempty"` // Added field for metric dimensions
	Statistics      []string            `json:"statistics"`
	Query           string              `json:"query,omitempty"`
	// MetricQueries carries a full CloudWatch metric-math query set (raw
	// sub-metrics plus an expression referencing them by id), for alarms where
	// MetricNamespace/MetricNames (a single metric) can't represent what the
	// alarm actually evaluates. Populated only for that case; the single-metric
	// fields above are ignored by providers when this is set.
	MetricQueries []CloudWatchMetricEntry `json:"metric_queries,omitempty"`
}

// CloudWatchMetricEntry mirrors one entry of a CloudWatch alarm's
// configuration.metrics array exactly as AWS emits it (camelCase field names)
// — either a raw metric (MetricStat set) or a math expression referencing
// other entries by Id (Expression set), never both. Kept provider-agnostic
// (no AWS SDK types) so it can live on QueryMetricsRequest; the AWS provider
// converts it to the SDK's own MetricDataQuery shape when calling GetMetricData.
type CloudWatchMetricEntry struct {
	Id         string                     `json:"id"`
	ReturnData bool                       `json:"returnData"`
	Label      string                     `json:"label,omitempty"`
	Expression string                     `json:"expression,omitempty"`
	MetricStat *CloudWatchMetricEntryStat `json:"metricStat,omitempty"`
	// Period is set at this top level only for an Expression entry with no
	// MetricStat — a Metrics Insights (SELECT ...) query has no sub-metric to
	// inherit a period from, so CloudWatch requires it here instead. A metric
	// math expression referencing other entries (e.g. "m1 - m2 - m3") doesn't
	// need this; it derives timing from the MetricStat entries it references.
	Period int `json:"period,omitempty"`
}

// CloudWatchMetricEntryStat is CloudWatchMetricEntry.MetricStat's shape,
// named (rather than inline) so callers building one — construction call
// sites, tests — don't have to repeat an anonymous struct literal type.
type CloudWatchMetricEntryStat struct {
	Stat   string                   `json:"stat"`
	Period int                      `json:"period"`
	Metric CloudWatchMetricEntryRef `json:"metric"`
}

// CloudWatchMetricEntryRef identifies one raw CloudWatch metric.
type CloudWatchMetricEntryRef struct {
	Namespace  string            `json:"namespace"`
	Name       string            `json:"name"`
	Dimensions map[string]string `json:"dimensions"`
}

type Account struct {
	ID         string  `json:"id" mapstructure:"id"` // Nudgebee cloud account UUID
	AssumeRole *string `json:"assume_role" mapstructure:"assume_role"`
	// ExternalId is the sts:ExternalId to present when assuming AssumeRole. It
	// must be carried here, not just validated at onboarding: a trust policy
	// with an ExternalId condition rejects an assume-role call that omits it,
	// so an account would validate green and then fail every sync.
	ExternalId      *string `json:"external_id" mapstructure:"external_id"`
	AccessKey       *string `json:"access_key" mapstructure:"access_key"`
	AccessSecret    *string `json:"access_secret" mapstructure:"access_secret"`
	Region          *string `json:"region" mapstructure:"region"`
	Data            *string `json:"data" mapstructure:"data"`
	AccountNumber   string  `json:"account_number" mapstructure:"account_number" validate:"required"`
	AccountName     string  `json:"account_name" mapstructure:"account_name" validate:"required"`
	CloudProvider   string  `json:"cloud_provider" mapstructure:"cloud_provider"`
	ParentAccountId *string `json:"parent_account_id" mapstructure:"parent_account_id"`
}

type GetUsageReportResponse struct {
	Items []UsageReportItem `json:"items"`
	Dates []time.Time       `json:"dates"`
}

// UsageReportBatchSize is how many line items a streaming provider hands over
// per call to the emit callback.
const UsageReportBatchSize = 5000

// UsageReportStreamer is implemented by providers that can hand over a month's
// cost report in batches instead of returning it whole, so a large bill never
// sits in memory at once. emit is called with batches in report order and must
// not retain the slice; an error from emit stops the stream and is returned.
type UsageReportStreamer interface {
	StreamUsageReport(ctx CloudProviderContext, account Account, month time.Month, year int, emit func([]UsageReportItem) error) error
}

type UsageReportCostCategory string

type UsageReportItem struct {
	ProductCode        string                  `json:"product_code" validate:"required"`
	ProductServiceCode string                  `json:"product_service_code" validate:"required"`
	ResourceRegionCode string                  `json:"resource_region_code"`
	ResourceType       string                  `json:"resource_type" validate:"required"`
	ResourceName       string                  `json:"resource_name"`
	ResourceId         string                  `json:"resource_id"`
	ResourceArn        string                  `json:"resource_arn"`
	ResourceOperation  string                  `json:"resource_operation"`
	ResourceTags       map[string][]string     `json:"resource_tags"`
	CostCategory       UsageReportCostCategory `json:"cost_category" validate:"required"`
	CostSubCategory    string                  `json:"cost_sub_category"`
	CostCurrency       string                  `json:"cost_currency"`
	Cost               float64                 `json:"cost"`
	ChargeType         string                  `json:"charge_type"`
	PublisherType      string                  `json:"publisher_type"`
	PricingModel       string                  `json:"pricing_model"`
	StartDate          time.Time               `json:"start_date" validate:"required"`
	EndDate            time.Time               `json:"end_date" validate:"required"`
}

const (
	UsageReportItemTypeUsage   UsageReportCostCategory = "Usage"
	UsageReportItemTypeTax     UsageReportCostCategory = "Tax"
	UsageReportItemTypeUnknown UsageReportCostCategory = "Unknown"
)

type MetricItem struct {
	Name        string      `json:"name"`
	Statistics  string      `json:"statistics"`
	ResourceId  string      `json:"resource_id"`
	Values      []float64   `json:"values"`
	Timestamps  []time.Time `json:"timestamps"`
	Region      string      `json:"region"`
	ServiceName string      `json:"service_name"`
	// Labels carries the metric's own label dimensions (e.g. response_code_class for
	// Cloud Run request_count) so callers can tell otherwise-identical series apart —
	// e.g. the 5xx error series that signals an availability breach. Omitted when empty.
	Labels map[string]string `json:"labels,omitempty"`
}

type QueryMetricsResponse struct {
	Items     []MetricItem  `json:"items"`
	StartDate time.Time     `json:"start_date"`
	EndDate   time.Time     `json:"end_date"`
	Step      time.Duration `json:"step"`
}

type ResourceStatus string
type Resource struct {
	Id          string              `json:"id" mapstructure:"id" validate:"required"`
	Name        string              `json:"name" mapstructure:"name" validate:"required"`
	Type        string              `json:"type" mapstructure:"type" validate:"required"`
	Arn         string              `json:"arn" mapstructure:"arn"`
	ServiceName string              `json:"service_name" mapstructure:"service_name" validate:"required"`
	Status      ResourceStatus      `json:"status" mapstructure:"status" validate:"required"`
	Region      string              `json:"region" mapstructure:"region"`
	Tags        map[string][]string `json:"tags" mapstructure:"tags"`
	Meta        map[string]any      `json:"meta" mapstructure:"meta"`
	CreatedAt   time.Time           `json:"created_at" mapstructure:"created_at" validate:"required"`
}

const (
	ResourceStatusActive   ResourceStatus = "Active"
	ResourceStatusInactive ResourceStatus = "Inactive"
	ResourceStatusDeleted  ResourceStatus = "Deleted"
	ResourceStatusUnknown  ResourceStatus = "Unknown"
)

type RecommendationSeverity string

const (
	RecommendationSeverityCritical RecommendationSeverity = "Critical"
	RecommendationSeverityHigh     RecommendationSeverity = "High"
	RecommendationSeverityMedium   RecommendationSeverity = "Medium"
	RecommendationSeverityLow      RecommendationSeverity = "Low"
	RecommendationSeverityInfo     RecommendationSeverity = "Info"
)

func RecommendationSeverityFromString(severity string) RecommendationSeverity {
	switch strings.ToLower(severity) {
	case "critical":
		return RecommendationSeverityCritical
	case "high":
		return RecommendationSeverityHigh
	case "medium":
		return RecommendationSeverityMedium
	case "low":
		return RecommendationSeverityLow
	case "info", "informational":
		return RecommendationSeverityInfo
	default:
		return RecommendationSeverityInfo
	}
}

type RecommendationCategory string

const (
	RecommendationCategoryRightSizing   RecommendationCategory = "RightSizing"
	RecommendationCategorySecurity      RecommendationCategory = "Security"
	RecommendationCategoryInfraUpgrade  RecommendationCategory = "InfraUpgrade"
	RecommendationCategoryConfiguration RecommendationCategory = "Configuration"
)

type RecommendationAction string

const (
	RecommendationActionModify RecommendationAction = "Modify"
	RecommendationActionDelete RecommendationAction = "Delete"
)

type Recommendation struct {
	CategoryName        RecommendationCategory `json:"category_name" valdiate:"required"`
	RuleName            string                 `json:"rule_name" valdiate:"required"`
	Severity            RecommendationSeverity `json:"severity" valdiate:"required"`
	Savings             float64                `json:"savings"`
	Action              RecommendationAction   `json:"action"`
	Data                map[string]any         `json:"data"`
	ResourceServiceName string                 `json:"resource_service_name"  valdiate:"required"`
	ResourceId          string                 `json:"resource_id"  valdiate:"required"`
	ResourceType        string                 `json:"resource_type"  valdiate:"required"`
	ResourceRegion      string                 `json:"resource_region"  valdiate:"required"`
	ExternalResourceId  string                 `json:"external_resource_id,omitempty"` // Optional: actual resource's external_resource_id for linking to cloud_resourses
	DedupeGroup         string                 `json:"dedupe_group,omitempty"`         // Optional: collapses alternative recommendations for the same opportunity in aggregations (e.g. 8 Savings Plan variants for one workload)
	// Unevaluated marks a placeholder, not a recommendation: the rule RuleName could
	// not be evaluated for this resource in this run — its usage could not be read,
	// or the run's work limit was reached first. Nothing is stored for it; it only
	// tells the store step to leave a row this rule raised earlier for the resource
	// as it is, since "could not check" must not read as "no longer applies".
	Unevaluated bool `json:"unevaluated,omitempty"`
	// UnevaluatedChildren widens an Unevaluated placeholder from ResourceId itself to
	// every resource under it, for a rule that raises rows on a resource's children
	// (Cosmos DB databases and containers under their account) and could not even
	// list them this run.
	UnevaluatedChildren bool `json:"unevaluated_children,omitempty"`
}

type ListRecommendationsRequest struct {
	ServiceName string `json:"service_name"`
	// SkipDiskPerformance leaves out the disk performance rule, which reads up to
	// 30 days of usage per disk from the cloud's metrics API. The read-only list
	// path sets it: only the store step needs the rule's result. Not settable
	// from a request body.
	SkipDiskPerformance bool `json:"-"`
	// SkipCosmosThroughput leaves out the Cosmos DB throughput rule, which reads 14
	// days of usage per database and container. Set by the read-only list path, like
	// SkipDiskPerformance. Not settable from a request body.
	SkipCosmosThroughput bool `json:"-"`
}

type ListSupportedRecommendationsResponse struct {
	ServiceName  string `json:"service_name"`
	CategoryName string `json:"category_name" validate:"required"`
	RuleName     string `json:"rule_name" validate:"required"`
}

type ListEventRequest struct {
	ServiceNames  []string   `json:"service_names"`
	StartDate     *time.Time `json:"start_date"`
	EndDate       *time.Time `json:"end_date"`
	ResourceIds   []string   `json:"resource_ids"`
	ExcludeEvents []string   `json:"exclude_events"`
}

type EventStatus string

const (
	EventStatusFiring   EventStatus = "FIRING"
	EventStatusResolved EventStatus = "RESOLVED"
	EventStatusClosed   EventStatus = "CLOSED"
)

type EventSeverity string

const (
	EventSeverityDebug  EventSeverity = "DEBUG"
	EventSeverityInfo   EventSeverity = "INFO"
	EventSeverityLow    EventSeverity = "LOW"
	EventSeverityMedium EventSeverity = "MEDIUM"
	EventSeverityHigh   EventSeverity = "HIGH"
)

func EventStatusFromString(status string) EventStatus {
	switch strings.ToUpper(status) {
	case "FIRING", "OPEN", "ACTIVE":
		return EventStatusFiring
	case "RESOLVED":
		return EventStatusResolved
	case "CLOSED", "CLOSE":
		return EventStatusClosed
	default:
		return EventStatusClosed
	}
}

func EventSeverityFromString(severity string) EventSeverity {
	switch strings.ToUpper(severity) {
	case "CRITICAL":
		return EventSeverityHigh
	case "ERROR", "HIGH":
		return EventSeverityHigh
	case "WARNING", "MEDIUM":
		return EventSeverityMedium
	case "INFO", "INFORMATIONAL":
		return EventSeverityInfo
	case "LOW":
		return EventSeverityLow
	case "DEBUG":
		return EventSeverityDebug
	default:
		return EventSeverityInfo // Default or handle as unknown
	}
}

type EventEvidenceType string

const (
	EventEvidenceTypeJson     EventEvidenceType = "json"
	EventEvidenceTypeMarkdown EventEvidenceType = "mmarkdown"
	EventEvidenceTypeTable    EventEvidenceType = "table"
	EventEvidenceTypeGz       EventEvidenceType = "gz"
	EventEvidenceTypeSvg      EventEvidenceType = "svg"
	EventEvidenceTypeLog      EventEvidenceType = "log"
	EventEvidenceTypeText     EventEvidenceType = "text"
	EventEvidenceTypeHtml     EventEvidenceType = "html"
	EventEvidenceTypeCsv      EventEvidenceType = "csv"
	EventEvidenceTypePdf      EventEvidenceType = "pdf"
)

type EventEvidence struct {
	Type           EventEvidenceType `json:"type"`
	Insight        []string          `json:"insight"`
	Data           string            `json:"data"`
	AdditionalInfo map[string]string `json:"additional_info"`
}

type Event struct {
	Title               string            `json:"title"`
	Description         string            `json:"description"`
	EventName           string            `json:"event_name"`
	Date                time.Time         `json:"date"`
	Username            string            `json:"username"`
	EventSource         string            `json:"event_source"`
	EventId             string            `json:"event_id"`
	FindingId           string            `json:"finding_id,omitempty"` // Source-native per-firing ID; if empty, computed from EventId+Date
	EventStatus         EventStatus       `json:"status"`
	EventSeverity       EventSeverity     `json:"severity"`
	ResourceType        string            `json:"resource_type"`
	ResourceId          string            `json:"resource_id"`
	ResourceRegion      string            `json:"resource_region"`
	ResourceServiceName string            `json:"resource_service_name"`
	Raw                 map[string]any    `json:"raw_event"`
	AdditionalContext   []EventEvidence   `json:"evidences,omitempty"`
	Labels              map[string]string `json:"labels,omitempty"`
	// OngoingScope is set when the event is a condition that stays on until its
	// source says it ended (an alarm in ALARM), to the scope a poll lists it
	// under. Such an event is stored open only when a poll has listed that scope,
	// because the poll is what ends it when no resolve arrives (see
	// OngoingSnapshot). Left empty, as it is for every notification, the event is
	// stored as a moment that has already passed.
	OngoingScope string `json:"ongoing_scope,omitempty"`
	// ResourceLookupIds are other ids the inventory stores for this same
	// resource, where its id differs from the one the event names it by: an
	// alarm names a load balancer by its metric dimension (app/name/id) while the
	// inventory stores its ARN. Used only to find the resource's row; it is not
	// a general alias list, and it is never stored on the event.
	ResourceLookupIds []string `json:"resource_lookup_ids,omitempty"`
	// EndsAt is set for a condition that had already ended when it was read
	// (an alarm that entered and left ALARM between two polls); it is stored with
	// that end time.
	EndsAt *time.Time `json:"ends_at,omitempty"`
	// LegacyFindingId is the finding_id this firing was stored under before its
	// source changed finding_id format. Polling treats a row under it as the same
	// firing, so a still-open alert is neither closed nor stored a second time
	// when the format changes. Transitional: remove once no open
	// Azure_Monitor_Alert event carries a resource-scoped finding_id.
	LegacyFindingId string `json:"legacy_finding_id,omitempty"`
}

// FiringFindingID is the per-firing identity of an event: what makes two
// reports of the same occurrence the same row. events carries a unique index on
// (tenant, cloud_account_id, finding_id), so agreeing here is what collapses
// them — there is no separate dedup step to fall back on.
//
// It exists because one alarm reached us twice. CloudWatch state changes arrive
// both by EventBridge push and by the alarm poller, and both already keyed on
// the same two facts — the alarm ARN and the transition timestamp — but printed
// them differently:
//
//	arn:...:alarm:order-down-1788602696            (push, via this fallback)
//	arn:...:alarm:order-down/2026-09-05T10:04:56Z  (poll, its own format)
//
// Same alarm, same instant, two rows. The index cannot match them, so every
// alarm was stored twice and every firing advanced its dedup chain by two.
//
// A method on Event rather than a loose helper: the three call sites in
// etl_events.go each had their own copy of this expression, which is how the
// formats were free to drift in the first place.
func (e Event) FiringFindingID() string {
	if e.FindingId != "" {
		return e.FindingId
	}
	return fmt.Sprintf("%s-%d", e.EventId, e.Date.Unix())
}

// StoredFindingIDs are the finding_ids this firing may already be stored
// under: FiringFindingID, and LegacyFindingId while a format change rolls out.
func (e Event) StoredFindingIDs() []string {
	ids := []string{e.FiringFindingID()}
	if e.LegacyFindingId != "" && e.LegacyFindingId != ids[0] {
		ids = append(ids, e.LegacyFindingId)
	}
	return ids
}

// RecordOnlyLabel marks an event that is stored and counted but not acted on:
// the event service runs triage on it (repeat counts, grouping, alert tuning
// see it) and sends no notification, starts no investigation and runs no
// workflow. The event service reads the same label name.
const RecordOnlyLabel = "nb_record_only"

// ClearedFiring turns the resolve a poll read for a firing into the record of
// that firing, for when no earlier read stored it. A resolve only ends a stored
// row, so a firing that started and ended between two polls would otherwise
// leave nothing. The poll sends both: the store drops the record if the firing
// is already stored, and the resolve finds nothing to end if it is not.
//
// start is when the firing began; the resolve's Date is when it ended. It
// returns false when the source gave no end after the start.
func (e Event) ClearedFiring(start time.Time) (Event, bool) {
	end := e.Date
	if e.EventStatus != EventStatusResolved || !end.After(start) {
		return Event{}, false
	}
	record := e
	record.Date = start
	record.EndsAt = &end
	record.EventStatus = EventStatusClosed
	record.Labels = make(map[string]string, len(e.Labels)+1)
	for k, v := range e.Labels {
		record.Labels[k] = v
	}
	record.Labels[RecordOnlyLabel] = "true"
	return record, true
}

type ListResourcesResponse struct {
	Items []Resource `json:"items"`
	// SkippedRegions lists regions that were requested but not actually
	// observed this run — unreachable endpoints, rate-limited regions, or
	// regions disabled for the account. Absence of items from these regions
	// says nothing about whether resources exist there, so callers that
	// archive resources missing from the result MUST exclude these regions
	// from the archival scope.
	SkippedRegions []string `json:"skipped_regions,omitempty"`
	// Incomplete is set when a list call failed partway and the provider returned
	// what it had anyway (see CrawlTracker). Items are still valid to upsert, but
	// their absence says nothing, so callers MUST NOT archive on this result.
	Incomplete        bool     `json:"incomplete,omitempty"`
	IncompleteReasons []string `json:"incomplete_reasons,omitempty"`
}

type ListRecommendationsResponse struct {
	Items []Recommendation `json:"items"`
}

type ListEventResponse struct {
	Items   []Event        `json:"items"`
	Summary []EventSummary `json:"summaries"`
	// Ongoing is nil when the poll listed no conditions that are still on.
	Ongoing *OngoingSnapshot `json:"-"`
}

// OngoingSnapshot is what one poll saw of the conditions that are on right now.
// The store ends the stored firings that are no longer on from it: a poll-only
// account has no other way to learn that an alarm cleared, and where a resolve
// is pushed it can be lost.
//
// It speaks only for the scopes it lists. A scope the poll could not list
// completely is left out, and a firing in a scope that is not listed is never
// ended: not listed means unknown.
type OngoingSnapshot struct {
	// Sources are the event sources whose stored firings the snapshot covers.
	Sources []string
	// FingerprintLike is a SQL LIKE pattern for the fingerprints Identify accepts,
	// so the store reads back only firings the snapshot can speak for.
	FingerprintLike string
	// ListedAt is taken before the listing starts. A firing that began after it
	// can be missing from the listing without having ended.
	ListedAt time.Time
	// Scopes are the scopes listed completely.
	Scopes []string
	// Since maps each condition that is on to when its current firing began. A
	// zero time means it is on but the source did not say since when.
	Since map[string]time.Time
	// Identify maps a stored fingerprint to its scope and its key in Since. ok is
	// false for a fingerprint the snapshot cannot place.
	Identify func(fingerprint string) (scope, key string, ok bool)
}

type ListEventRules struct {
	Items []EventRule `json:"items"`
}

type EventDefinitionSeverity string

const (
	EventDefinitionSeverityWarning  EventDefinitionSeverity = "warning"
	EventDefinitionSeverityCritical EventDefinitionSeverity = "critical"
)

type EventRule struct {
	Name        string                  `json:"name" validate:"required"`
	Description string                  `json:"description"`
	Summary     string                  `json:"summary" validate:"required"`
	Expr        string                  `json:"expr" validate:"required"`
	Source      string                  `json:"source" validate:"required"`
	Category    string                  `json:"category"`
	Duration    time.Duration           `json:"duration"`
	Labels      map[string]string       `json:"labels"`
	Severity    EventDefinitionSeverity `json:"severity" validate:"required"`
	// ExternalID is the provider's own id for the rule (AWS alarm ARN, GCP
	// policy resource name, Azure ARM id); api-server writes back through it.
	ExternalID string `json:"external_id,omitempty"`
	// Disabled is true when the rule exists upstream but does not evaluate.
	// The zero value keeps providers that cannot tell reporting "enabled".
	Disabled bool `json:"disabled,omitempty"`
}

type EventSummary struct {
	ServiceName      string `json:"service_name"`
	Region           string `json:"region"`
	ResourcesCreated int    `json:"resources_created"`
	ResourceDeleted  int    `json:"resources_deleted"`
	ResourceUpdated  int    `json:"resources_updated"`
}

type ApplyCommandRequest struct {
	ServiceName string         `json:"service_name" validate:"required"`
	Region      string         `json:"region" validate:"required"`
	ResourceId  string         `json:"resource_id" validate:"required"`
	Command     string         `json:"command" validate:"required"`
	Args        map[string]any `json:"args"`
}

type ApplyCommandResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// AsyncInitiatedError is returned by a provider's ApplyRecommendation when the apply
// successfully KICKED OFF an asynchronous operation that completes in the background
// (e.g. an AWS EBS ModifyVolume). It is not a failure: the account layer treats it as
// success and surfaces Message to the user. Using a typed error lets a provider report
// "initiated, not complete" over the error-only ApplyRecommendation contract without a
// signature change or the generic dispatch layer knowing any provider-specific rule name.
type AsyncInitiatedError struct{ Message string }

func (e *AsyncInitiatedError) Error() string { return e.Message }

// ApplyStatus is where an apply that returned AsyncInitiatedError has got to.
type ApplyStatus string

const (
	ApplyStatusInProgress ApplyStatus = "InProgress"
	ApplyStatusSucceeded  ApplyStatus = "Succeeded"
	ApplyStatusFailed     ApplyStatus = "Failed"
)

type ApplyStatusResult struct {
	Status  ApplyStatus `json:"status"`
	Message string      `json:"message"`
}

// ApplyStatusChecker is implemented by providers and services whose ApplyRecommendation
// can return AsyncInitiatedError, so the outcome of the background operation can be
// polled. It is optional: anything that does not implement it, or returns
// errors.ErrUnsupported for a rule, has no asynchronous applies to report on.
type ApplyStatusChecker interface {
	GetApplyStatus(ctx CloudProviderContext, account Account, recommendation Recommendation) (ApplyStatusResult, error)
}

// QueryLogsRequest defines the input for querying logs.
type QueryLogsRequest struct {
	Region        string     `json:"region"`
	LogGroupName  string     `json:"log_group_name"`
	ServiceName   string     `json:"service_name"`
	ResourceId    string     `json:"resource_id"`
	QueryString   string     `json:"query_string"`
	StartTime     *time.Time `json:"start_time"`
	EndTime       *time.Time `json:"end_time"`
	Limit         *int64     `json:"limit"`
	LogMetricName string     `json:"log_metric_name"` // GCP: log-based metric ID whose filter to resolve and apply
	FilterPattern string     `json:"filter_pattern"`  // AWS: CloudWatch metric filter pattern for FilterLogEvents API

	// GCP generic-scope context. When the per-service / log-metric resolution above
	// scopes nothing (SLO alerts, unmapped resource types), these let the collector
	// resolve the query scope from the monitored resource via GCP's own APIs
	// (services.get / metrics.get / alertPolicies.get) instead of per-service code.
	// Provider-agnostic; AWS/Azure ignore them.
	ResourceType   string            `json:"resource_type"`   // gcp_event_resource_type
	ResourceLabels map[string]string `json:"resource_labels"` // resource.labels (prefix stripped)
	MetricType     string            `json:"metric_type"`     // gcp_metric_type (SLO expr / log-based metric)
	AlertType      string            `json:"alert_type"`      // gcp_alert_type: metric | log
	PolicyID       string            `json:"policy_id"`       // gcp_policy_id (projects/N/alertPolicies/ID)
}

// LogLabel represents a single field in a log event.
type LogLabel struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

type LogMessage struct {
	Message   string     `json:"message"`
	Timestamp int64      `json:"timestamp"`
	Labels    []LogLabel `json:"labels"`
	// Attributes carries the full structured log record (provider-agnostic, OTel-style
	// keys) so downstream consumers aren't limited to the hand-picked Message/Labels.
	// Optional and omitted when empty to stay backward-compatible with existing consumers.
	Attributes map[string]any `json:"attributes,omitempty"`
}

// LogQueryStatistics provides statistics about the executed log query.
type LogQueryStatistics struct {
	RecordsMatched float64 `json:"records_matched"`
	RecordsScanned float64 `json:"records_scanned"`
	BytesScanned   float64 `json:"bytes_scanned"`
}

// QueryLogsResponse defines the output from querying logs.
type QueryLogsResponse struct {
	QueryId    string             `json:"query_id"` // ID of the query that was run
	Results    []LogMessage       `json:"results"`
	Status     string             `json:"status"` // e.g., Complete, Failed, Cancelled, Running, Scheduled
	Statistics LogQueryStatistics `json:"statistics"`
	// LogGroupName and LogStreamPrefix say where the results were read from,
	// when the provider resolved that itself (a group detected from the
	// resource, read through the resource's own streams).
	LogGroupName    string `json:"log_group_name,omitempty"`
	LogStreamPrefix string `json:"log_stream_prefix,omitempty"`
}

// QueryDeploymentDiffRequest defines the input for fetching a resource's recent
// deployment revisions so the two most recent can be diffed (the "what changed"
// signal for a deploy-driven incident). Provider-agnostic; only providers that
// version desired-state snapshots (GCP Cloud Run revisions) implement it.
type QueryDeploymentDiffRequest struct {
	Region      string `json:"region"`
	ServiceName string `json:"service_name"`
	// Limit caps the number of most-recent revisions returned (default 2 — enough
	// for a before/after diff). Older revisions are dropped.
	Limit *int32 `json:"limit"`
}

// DeploymentRevisionItem is one immutable desired-state snapshot (e.g. a Cloud Run
// revision). SpecYAML is a normalized, status-stripped YAML of the deploy-relevant
// spec so the api-server can diff two revisions without re-modeling provider types.
type DeploymentRevisionItem struct {
	Name       string `json:"name"`
	CreateTime int64  `json:"create_time"` // unix millis
	Creator    string `json:"creator"`     // principal that created the revision, when available
	SpecYAML   string `json:"spec_yaml"`
}

// QueryDeploymentDiffResponse returns the most-recent revisions (newest first).
type QueryDeploymentDiffResponse struct {
	Revisions []DeploymentRevisionItem `json:"revisions"`
	Status    string                   `json:"status"` // e.g., Complete, Failed
}

// QueryTracesRequest defines the input for querying distributed traces. Selection is
// generic: scope by time window (+ optional service / provider-native filter), no
// incident-type assumptions baked in.
type QueryTracesRequest struct {
	ServiceName string     `json:"service_name"` // optional resource scope hint
	Filter      string     `json:"filter"`       // optional provider-native filter (generic passthrough)
	TraceId     string     `json:"trace_id"`     // when set, fetch this single trace's spans (heatmap/gantt drilldown)
	StartTime   *time.Time `json:"start_time"`
	EndTime     *time.Time `json:"end_time"`
	Limit       *int64     `json:"limit"`      // max traces to return
	OrderBy     string     `json:"order_by"`   // Cloud Trace ListTraces order_by (trace_id|name|duration|start [desc]); empty = "start desc"
	RootsOnly   bool       `json:"roots_only"` // "By Traces" view: return only root spans (ListTraces View=ROOTSPAN)
}

// TraceSpanItem is a single span, flattened across the returned traces (so the whole
// span tree is captured, not a hand-picked subset).
type TraceSpanItem struct {
	TraceId      string            `json:"trace_id"`
	SpanId       string            `json:"span_id"`
	ParentSpanId string            `json:"parent_span_id"`
	Name         string            `json:"name"`
	Kind         string            `json:"kind"`
	StartTime    int64             `json:"start_time"` // unix ms
	DurationMs   float64           `json:"duration_ms"`
	Labels       map[string]string `json:"labels"`
}

// QueryTracesResponse defines the output from querying traces.
type QueryTracesResponse struct {
	Spans      []TraceSpanItem `json:"spans"`
	TraceCount int             `json:"trace_count"`
	Status     string          `json:"status"`
}

// TraceProvider is an optional capability: providers that can fetch distributed traces
// implement it. Kept separate from CloudProvider so non-supporting providers (AWS,
// Azure, …) need no stub.
type TraceProvider interface {
	QueryTraces(ctx CloudProviderContext, account Account, query QueryTracesRequest) (QueryTracesResponse, error)
}

type ListResourceRequest struct {
	ServiceName string            `json:"service_name"`
	ResourceIds []string          `json:"resource_ids"`
	Regions     []string          `json:"regions"`
	Labels      map[string]string `json:"labels"`
}

type QueryServiceMapResourceRequest struct {
	ServiceName string `json:"service_name"`
	Resource    string `json:"resource"`
}

type QueryServiceMapRequest struct {
	Region    string `json:"region"`
	Resources []QueryServiceMapResourceRequest
}

type ServiceApplicationLink struct {
	Id            ServiceApplicationId `json:"Id"`
	Status        int                  `json:"Status,omitempty"`
	Latency       float64              `json:"Latency,omitempty"`
	RequestCount  float64              `json:"RequestCount,omitempty"`
	FailureCount  float64              `json:"FailureCount,omitempty"`
	Protocol      string               `json:"Protocol,omitempty"`
	BytesSent     float64              `json:"BytesSent,omitempty"`
	BytesReceived float64              `json:"BytesReceived,omitempty"`
}

// Key returns the string representation in K8s format "namespace:kind:name"
// For ARNs, extracts the resource identifier to avoid colon conflicts
func (a ServiceApplicationLink) Key() string {
	name := a.Id.Name

	// Extract resource identifier from ARN (strip arn:aws:service:region:account:resource/ prefix)
	if strings.HasPrefix(name, "arn:") {
		parts := strings.SplitN(name, ":", 6)
		if len(parts) == 6 {
			// parts[5] contains "loadbalancer/app/Demo-Frontend-ALB/9ef0c75b824fa80c"
			// or "targetgroup/Demo-Frontend-TG/6d4076c4e9596e84"
			name = parts[5]
		}
	}

	return strings.Join([]string{a.Id.Namespace, a.Id.Kind, name}, ":")
}

// ToUpstreamLink converts ServiceApplicationLink to UpstreamLink with string Id (K8s format)
func (s ServiceApplicationLink) ToUpstreamLink() UpstreamLink {
	return UpstreamLink{
		Id:            s.Id.Key(), // Convert to string format "name:kind:namespace"
		Status:        s.Status,
		Latency:       s.Latency,
		RequestCount:  s.RequestCount,
		FailureCount:  s.FailureCount,
		Protocol:      s.Protocol,
		BytesSent:     s.BytesSent,
		BytesReceived: s.BytesReceived,
	}
}

// ToDownstreamLink converts ServiceApplicationLink to DownstreamLink with object Id (K8s format)
func (s ServiceApplicationLink) ToDownstreamLink() DownstreamLink {
	return DownstreamLink(s)
}

// UpstreamLink represents an upstream dependency with Id as string (K8s format)
type UpstreamLink struct {
	Id            string  `json:"Id"`
	Status        int     `json:"Status,omitempty"`
	Latency       float64 `json:"Latency,omitempty"`
	RequestCount  float64 `json:"RequestCount,omitempty"`
	FailureCount  float64 `json:"FailureCount,omitempty"`
	Protocol      string  `json:"Protocol,omitempty"`
	BytesSent     float64 `json:"BytesSent,omitempty"`
	BytesReceived float64 `json:"BytesReceived,omitempty"`
}

// DownstreamLink represents a downstream dependency with Id as object (K8s format)
type DownstreamLink struct {
	Id            ServiceApplicationId `json:"Id"`
	Status        int                  `json:"Status,omitempty"`
	Latency       float64              `json:"Latency,omitempty"`
	RequestCount  float64              `json:"RequestCount,omitempty"`
	FailureCount  float64              `json:"FailureCount,omitempty"`
	Protocol      string               `json:"Protocol,omitempty"`
	BytesSent     float64              `json:"BytesSent,omitempty"`
	BytesReceived float64              `json:"BytesReceived,omitempty"`
}

type ServiceApplicationId struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
}

// Key returns the string representation in K8s format "namespace:kind:name"
// For ARNs, extracts the resource identifier to avoid colon conflicts
func (a ServiceApplicationId) Key() string {
	name := a.Name

	// Extract resource identifier from ARN (strip arn:aws:service:region:account:resource/ prefix)
	if strings.HasPrefix(name, "arn:") {
		parts := strings.SplitN(name, ":", 6)
		if len(parts) == 6 {
			// parts[5] contains "loadbalancer/app/Demo-Frontend-ALB/9ef0c75b824fa80c"
			// or "targetgroup/Demo-Frontend-TG/6d4076c4e9596e84"
			name = parts[5]
		}
	}

	return strings.Join([]string{a.Namespace, a.Kind, name}, ":")
}

type ServiceMapApplication struct {
	Id          ServiceApplicationId `json:"Id"`
	Upstreams   []UpstreamLink       `json:"Upstreams"`
	Downstreams []DownstreamLink     `json:"Downstreams"`
	Status      string               `json:"Status"`
}

type QueryServiceMapResponse struct {
	Applications []ServiceMapApplication `json:"applications"`
	Errors       []string                `json:"errors"`
}

type ListMetricsRequest struct {
	ServiceName  string `json:"service_name" validate:"required"`
	ResourceType string `json:"resource_type"`
	Region       string `json:"region"`
	ResourceId   string `json:"resource_id"` // Optional: used by Azure for dynamic metric discovery
}

type ListMetricsResponse struct {
	Metrics []AvailableMetric `json:"metrics"`
}

type AvailableMetric struct {
	Name       string            `json:"name"`
	Namespace  string            `json:"namespace"`
	Statistics []string          `json:"statistics,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
	// Dimensions holds the deduped dimension sets observed for this metric
	// (each a name->value map). Populated by the dynamic CloudWatch lister so
	// the metric-query builder can discover dimension keys/values; capped to
	// keep the response bounded for high-cardinality metrics.
	Dimensions []map[string]string `json:"dimensions,omitempty"`
}

// NotificationTarget is an existing provider-side notification destination an
// alarm can be wired to at creation time: an SNS topic (AWS), a notification
// channel (GCP), or an action group (Azure).
type NotificationTarget struct {
	Id   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type ListNotificationTargetsRequest struct {
	// Region scopes the listing for providers with regional targets (AWS SNS
	// topics). Ignored by GCP (project-wide) and Azure (subscription-wide).
	Region string `json:"region"`
}

type ListNotificationTargetsResponse struct {
	Targets []NotificationTarget `json:"targets"`
}

type CloudProvider interface {
	Name() string
	QueryServiceMap(ctx CloudProviderContext, account Account, query QueryServiceMapRequest) (QueryServiceMapResponse, error)
	QueryLogs(ctx CloudProviderContext, account Account, query QueryLogsRequest) (QueryLogsResponse, error)
	GetUsageReport(ctx CloudProviderContext, account Account, month time.Month, year int) (GetUsageReportResponse, error)
	QueryMetrices(ctx CloudProviderContext, account Account, qury QueryMetricsRequest) (QueryMetricsResponse, error)
	ListMetrics(ctx CloudProviderContext, account Account, request ListMetricsRequest) (ListMetricsResponse, error)
	ListResources(ctx CloudProviderContext, account Account, query ListResourceRequest) (ListResourcesResponse, error)
	ListSupportedRecommendations(ctx CloudProviderContext) []ListSupportedRecommendationsResponse
	ListRecommendations(ctx CloudProviderContext, account Account, filter ListRecommendationsRequest, existingResources []Resource) (ListRecommendationsResponse, error)
	ListEvents(ctx CloudProviderContext, account Account, query ListEventRequest) (ListEventResponse, error)
	ApplyRecommendation(ctx CloudProviderContext, account Account, recommendation Recommendation) error
	ApplyCommand(ctx CloudProviderContext, account Account, command ApplyCommandRequest) (ApplyCommandResponse, error)
	ExecuteCliCommand(ctx CloudProviderContext, account Account, command string) (string, error)
	ListEventRules(ctx CloudProviderContext, account Account) (ListEventRules, error)
	// QueryDatabasePerformance fetches database performance insights (AWS RDS, GCP Cloud SQL, Azure SQL Database)
	QueryDatabasePerformance(ctx CloudProviderContext, account Account, request DatabasePerformanceRequest) (DatabasePerformanceResponse, error)
}

// CliExecutionResult is the process-level result returned by the v2 cloud
// CLI invocation. A non-zero exit is a completed execution, not a transport
// error, so callers can preserve ordinary shell semantics.
type CliExecutionResult struct {
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	ExitCode        int    `json:"exit_code"`
	TimedOut        bool   `json:"timed_out"`
	OutputTruncated bool   `json:"output_truncated"`
}

// CliV2Executor is an optional provider capability for workspace shims.
// Implementations execute exactly one provider CLI process: shell pipelines,
// redirects, loops, and local processing remain inside the workspace.
type CliV2Executor interface {
	ExecuteCliCommandV2(ctx CloudProviderContext, account Account, command string) (CliExecutionResult, error)
}

// CliCredentialsRequest asks for credentials that authenticate a process as the
// account. Duration is what the caller needs them for; a provider clamps it to
// what its credential type allows.
type CliCredentialsRequest struct {
	Duration time.Duration
}

// CliCredentials is an environment that authenticates any CLI or SDK as the
// account — the same shape the collector builds for its own CLI processes.
type CliCredentials struct {
	Env map[string]string
	// ExpiresAt is nil for credentials that cannot expire: a stored access key
	// or an Azure service principal. Callers surface that difference, because
	// a credential handed to customer-authored code is very different when it
	// cannot be revoked by waiting.
	ExpiresAt *time.Time
}

// CliCredentialProvider is an optional capability for providers that can hand a
// caller credentials for an account rather than running the command themselves.
// It exists so credential resolution — assume-role chains, external ids, key
// decryption, token minting — stays in this service and is not reimplemented by
// every caller that needs to run something as an account.
type CliCredentialProvider interface {
	CliCredentials(ctx CloudProviderContext, account Account, request CliCredentialsRequest) (CliCredentials, error)
}

// NotificationTargetLister is an optional capability: providers whose alarms can
// carry notification targets at creation time (AWS, GCP, Azure) implement it.
// Kept off CloudProvider so providers without alarm support need no stub.
type NotificationTargetLister interface {
	ListNotificationTargets(ctx CloudProviderContext, account Account, request ListNotificationTargetsRequest) (ListNotificationTargetsResponse, error)
}

// DeploymentDiffProvider is an optional capability implemented only by providers
// that version desired-state snapshots (GCP Cloud Run revisions). It is kept off
// CloudProvider so providers without revision history (AWS, Azure) don't need a stub.
type DeploymentDiffProvider interface {
	// QueryDeploymentDiff returns the most-recent revisions for a service (newest
	// first), each as a normalized spec snapshot, so callers can diff the top two.
	QueryDeploymentDiff(ctx CloudProviderContext, account Account, query QueryDeploymentDiffRequest) (QueryDeploymentDiffResponse, error)
}

// UsageReportPeriod identifies a single billing period (month) for which a
// usage/cost report is available.
type UsageReportPeriod struct {
	Month time.Month
	Year  int
}

// UsageReportPeriodDiscoverer is an optional capability implemented only by
// providers that can enumerate the historical billing periods already present
// in their usage-report storage (e.g. AWS CUR folders in S3). It is kept
// separate from CloudProvider so providers without this capability (Azure, GCP)
// don't need to implement it.
type UsageReportPeriodDiscoverer interface {
	// GetAvailableUsageReportPeriods returns the billing periods that have data
	// available, limited to at most the last maxMonths trailing months
	// (including the current month).
	GetAvailableUsageReportPeriods(ctx CloudProviderContext, account Account, maxMonths int) ([]UsageReportPeriod, error)
}

// ProcessedEventHandler defines an interface for components that handle events
// after they have been processed by a provider (e.g., from SQS).
type ProcessedEventHandler interface {
	// ProcessEvent handles the storage and notification of a processed event.
	ProcessEvent(pCtx CloudProviderContext, event Event, originatingAccount Account) error
	// GetAccountFromCloudProviderAccountId fetches the account details (including credentials/role for actions)
	// for a given cloud provider account number (e.g., AWS Account ID).
	GetAccountFromCloudProviderAccountId(pCtx CloudProviderContext, awsAccountNumber string) (Account, error)
	// GetAccountFromExternalId fetches the account details using external_id (nudgebeeAccountToken) and account number
	// This provides tenant-safe account resolution for events with token-based routing (GCP, Azure)
	GetAccountFromExternalId(pCtx CloudProviderContext, externalId string, accountNumber string) (Account, error)
}

// AlertRuleChange is one write to an existing provider alert rule. Nil / zero
// fields are left as they are upstream.
type AlertRuleChange struct {
	Threshold *float64
	// DurationMinutes is a requested evaluation window; providers map it onto
	// what they support (AWS evaluation periods, Azure window sizes).
	DurationMinutes int
	// Enabled switches the rule on or off where the provider has such a switch.
	Enabled *bool
	// Restore carries the exact provider values a previous write returned, so a
	// revert puts back what was there rather than an approximation of it.
	Restore map[string]any
}

// IsEmpty reports whether the change would write nothing.
func (c AlertRuleChange) IsEmpty() bool {
	return c.Threshold == nil && c.DurationMinutes <= 0 && c.Enabled == nil && len(c.Restore) == 0
}

// Validate rejects a change that mixes a restore with explicit values: which one
// should win is ambiguous, and applying either silently would hide the other.
func (c AlertRuleChange) Validate() error {
	if c.IsEmpty() {
		return fmt.Errorf("%w: nothing to change (no threshold, duration, enabled switch or restore)", ErrAlertRuleChangeUnsupported)
	}
	if len(c.Restore) > 0 && (c.Threshold != nil || c.DurationMinutes > 0 || c.Enabled != nil) {
		return fmt.Errorf("%w: restore cannot be combined with other changes", ErrAlertRuleChangeUnsupported)
	}
	return nil
}

// RestoreNumber reads a numeric value from a Restore map. Values normally arrive
// through JSON as float64, but a caller building the map in Go may use ints.
func RestoreNumber(m map[string]any, key string) (float64, bool) {
	switch v := m[key].(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
}

// ErrAlertRuleChangeUnsupported marks a change the provider rule cannot take;
// it is a request problem, not a transient failure.
var ErrAlertRuleChangeUnsupported = errors.New("alert rule change not supported")
