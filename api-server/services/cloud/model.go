package cloud

import (
	"strings"
	"time"
)

type CloudExecuteCliCommandRequest struct {
	AccountID string `json:"account_id" validate:"required"`
	Command   string `json:"command" validate:"required"`
}

type QueryMetricsRequest struct {
	AccountId string       `json:"account_id" validate:"required"`
	Query     MetricsQuery `json:"query" validate:"required"`
}
type MetricsQuery struct {
	StartDate    *time.Time `json:"start_date"`
	EndDate      *time.Time `json:"end_date"`
	ResourceIds  []string   `json:"resource_ids"`
	ResourceType string     `json:"resource_type"`
	// Neither is required on a query-only request: a provider-native query (see
	// Query below) names its own namespace, and the region falls back to the
	// account's. QueryMetrics enforces the "selector or query" rule itself.
	ServiceName     string              `json:"service_name"`
	Region          string              `json:"region"`
	MetricNames     []string            `json:"metric_names"`
	Step            time.Duration       `json:"step"`
	Dimensions      []map[string]string `json:"dimensions,omitempty"`
	Statistics      []string            `json:"statistics"`
	MetricNamespace string              `json:"metric_namespace"`
	Query           string              `json:"query"`
	// MetricQueries is an exact CloudWatch query set, each entry naming its own
	// namespace, metric, dimensions and statistic. The collector runs it as given
	// and ignores the selector fields above.
	MetricQueries []CloudWatchMetricEntry `json:"metric_queries,omitempty"`
}

// CloudWatchMetricEntry mirrors one entry of a CloudWatch alarm's
// configuration.metrics array, as the collector's QueryMetricsRequest accepts it:
// a raw metric (MetricStat set) or a math expression over other entries' ids.
type CloudWatchMetricEntry struct {
	Id         string                     `json:"id"`
	ReturnData bool                       `json:"returnData"`
	Label      string                     `json:"label,omitempty"`
	Expression string                     `json:"expression,omitempty"`
	MetricStat *CloudWatchMetricEntryStat `json:"metricStat,omitempty"`
	Period     int                        `json:"period,omitempty"`
}

type CloudWatchMetricEntryStat struct {
	Stat   string                   `json:"stat"`
	Period int                      `json:"period"`
	Metric CloudWatchMetricEntryRef `json:"metric"`
}

type CloudWatchMetricEntryRef struct {
	Namespace  string            `json:"namespace"`
	Name       string            `json:"name"`
	Dimensions map[string]string `json:"dimensions"`
}

type QueryMetricsResponse struct {
	Items     []MetricItem  `json:"items"`
	StartDate time.Time     `json:"start_date"`
	EndDate   time.Time     `json:"end_date"`
	Step      time.Duration `json:"step"`
}

type MetricItem struct {
	Name        string            `json:"name"`
	Statistics  string            `json:"statistics"`
	ResourceId  string            `json:"resource_id"`
	Values      []float64         `json:"values"`
	Timestamps  []time.Time       `json:"timestamps"`
	Region      string            `json:"region"`
	ServiceName string            `json:"service_name"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type ListMetricsRequest struct {
	ServiceName  string `json:"service_name"`
	ResourceType string `json:"resource_type"`
	Region       string `json:"region"`
}

type ListMetricsResponse struct {
	Metrics []MetricListItem `json:"metrics"`
}

type MetricListItem struct {
	Name       string            `json:"name"`
	Namespace  string            `json:"namespace"`
	Statistics []string          `json:"statistics,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
	// Dimensions holds the deduped dimension sets observed for this metric
	// (each a name->value map), populated by the dynamic CloudWatch lister.
	Dimensions []map[string]string `json:"dimensions,omitempty"`
}

type ListNotificationTargetsRequest struct {
	AccountId string `json:"account_id" validate:"required"`
	// Region scopes the listing for providers with regional targets (AWS SNS
	// topics). Ignored by GCP and Azure.
	Region string `json:"region"`
	// ResourceId lets the server resolve Region from the resource the alarm is
	// for when the client does not know it; the Optimise listing does not carry
	// a region column, so the AWS picker could otherwise never load.
	ResourceId string `json:"resource_id"`
}

// NotificationTarget is a provider-side notification destination an alarm can
// be wired to at creation time: an SNS topic (AWS), a notification channel
// (GCP), or an action group (Azure).
type NotificationTarget struct {
	Id   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type ListNotificationTargetsResponse struct {
	Targets []NotificationTarget `json:"targets"`
}

type QueryResourceRequest struct {
	AccountId   string   `json:"account_id,omitempty"`
	ServiceName string   `json:"service_name" validate:"required"`
	ResourceIds []string `json:"resource_ids"`
	Regions     []string `json:"regions"`
}

type QueryResourceResponse struct {
	Items []Resource `json:"items"`
}

type CloudServiceSyncRequest struct {
	AccountId   string   `json:"account_id" validate:"required"`
	ServiceName string   `json:"service_name" validate:"required"`
	Regions     []string `json:"regions"`
}

type CloudServiceSyncResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

type ResourceStatus string

const (
	ResourceStatusActive   ResourceStatus = "Active"
	ResourceStatusInactive ResourceStatus = "Inactive"
	ResourceStatusDeleted  ResourceStatus = "Deleted"
	ResourceStatusUnknown  ResourceStatus = "Unknown"
)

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
	// RowId is the cloud_resourses row id when the resource was read from the
	// inventory table; empty when it came from the provider's API. Not part of
	// the evidence shown on the resource card.
	RowId string `json:"-" mapstructure:"-"`
}

type QueryLogsRequest struct {
	AccountId string   `json:"account_id" validate:"required"`
	Query     LogQuery `json:"query" validate:"required"`
}

type QueryDatabasePerformanceRequest struct {
	AccountId          string     `json:"account_id" validate:"required"`
	DatabaseIdentifier string     `json:"database_identifier" validate:"required"`
	Region             string     `json:"region" validate:"required"`
	StartTime          *time.Time `json:"start_time"`
	EndTime            *time.Time `json:"end_time"`
	GranularitySeconds int32      `json:"granularity_seconds"`
	IncludeTopQueries  bool       `json:"include_top_queries"`
	IncludeWaitEvents  bool       `json:"include_wait_events"`
	IncludeTopUsers    bool       `json:"include_top_users"`
	IncludeTopHosts    bool       `json:"include_top_hosts"`
	TopN               int        `json:"top_n"`
}

type QueryDatabasePerformanceResponse struct {
	DatabaseIdentifier string                 `json:"database_identifier"`
	Provider           string                 `json:"provider"`
	PerformanceEnabled bool                   `json:"performance_enabled"`
	LoadMetrics        []PerformanceMetric    `json:"load_metrics"`
	ResourceMetrics    []PerformanceMetric    `json:"resource_metrics"`
	TopQueries         []PerformanceQuery     `json:"top_queries"`
	WaitEvents         []PerformanceWaitEvent `json:"wait_events"`
	TopUsers           []PerformanceUser      `json:"top_users,omitempty"`
	TopHosts           []PerformanceHost      `json:"top_hosts,omitempty"`
	Metadata           map[string]interface{} `json:"metadata"`
}

type PerformanceMetric struct {
	Name       string    `json:"name"`
	Unit       string    `json:"unit"`
	Timestamps []int64   `json:"timestamps"`
	Values     []float64 `json:"values"`
}

type PerformanceQuery struct {
	QueryID          string   `json:"query_id"`
	QueryText        string   `json:"query_text"`
	DatabaseLoad     float64  `json:"database_load"`
	ExecutionCount   int64    `json:"execution_count"`
	TotalDuration    float64  `json:"total_duration"`
	AvgDuration      float64  `json:"avg_duration"`
	MinDuration      *float64 `json:"min_duration,omitempty"`
	MaxDuration      *float64 `json:"max_duration,omitempty"`
	AvgCPUTime       *float64 `json:"avg_cpu_time,omitempty"`
	AvgRowsProcessed *int64   `json:"avg_rows_processed,omitempty"`
	CacheHitRatio    *float64 `json:"cache_hit_ratio,omitempty"`
}

type PerformanceWaitEvent struct {
	EventType     string   `json:"event_type"`
	EventName     string   `json:"event_name"`
	DatabaseLoad  float64  `json:"database_load"`
	Percentage    float64  `json:"percentage"`
	WaitCount     *int64   `json:"wait_count,omitempty"`
	TotalWaitTime *float64 `json:"total_wait_time,omitempty"`
	AvgWaitTime   *float64 `json:"avg_wait_time,omitempty"`
}

type PerformanceUser struct {
	UserName     string  `json:"user_name"`
	DatabaseLoad float64 `json:"database_load"`
	Percentage   float64 `json:"percentage"`
}

type PerformanceHost struct {
	HostName     string  `json:"host_name"`
	DatabaseLoad float64 `json:"database_load"`
	Percentage   float64 `json:"percentage"`
}

type LogQuery struct {
	Region        string     `json:"region"`
	LogGroupName  string     `json:"log_group_name"`
	ServiceName   string     `json:"service_name"`
	ResourceId    string     `json:"resource_id"`
	QueryString   string     `json:"query_string"`
	StartTime     *time.Time `json:"start_time"`
	EndTime       *time.Time `json:"end_time"`
	Limit         *int64     `json:"limit"`
	LogMetricName string     `json:"log_metric_name"`
	FilterPattern string     `json:"filter_pattern"`
	// GCP generic-scope context (forwarded to the collector's scope resolver when the
	// per-service / log-metric path scopes nothing — SLO alerts, unmapped resources).
	ResourceType   string            `json:"resource_type"`
	ResourceLabels map[string]string `json:"resource_labels"`
	MetricType     string            `json:"metric_type"`
	AlertType      string            `json:"alert_type"`
	PolicyID       string            `json:"policy_id"`
}

type QueryLogResponse struct {
	QueryId    string             `json:"query_id"` // ID of the query that was run
	Results    []LogMessage       `json:"results"`
	Status     string             `json:"status"` // e.g., Complete, Failed, Cancelled, Running, Scheduled
	Statistics LogQueryStatistics `json:"statistics"`
	// Where the collector read the results from, when it resolved that itself.
	LogGroupName    string `json:"log_group_name,omitempty"`
	LogStreamPrefix string `json:"log_stream_prefix,omitempty"`
}

type LogMessage struct {
	Message    string         `json:"message"`
	Timestamp  int64          `json:"timestamp"`
	Labels     []LogLabel     `json:"labels"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

type LogLabel struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

type LogQueryStatistics struct {
	RecordsMatched float64 `json:"records_matched"`
	RecordsScanned float64 `json:"records_scanned"`
	BytesScanned   float64 `json:"bytes_scanned"`
}

type DeploymentDiffQuery struct {
	Region      string `json:"region"`
	ServiceName string `json:"service_name"`
	Limit       *int32 `json:"limit"`
}

type QueryDeploymentDiffRequest struct {
	AccountId string              `json:"account_id" validate:"required"`
	Query     DeploymentDiffQuery `json:"query" validate:"required"`
}

type DeploymentRevisionItem struct {
	Name       string `json:"name"`
	CreateTime int64  `json:"create_time"` // unix millis
	Creator    string `json:"creator"`
	SpecYAML   string `json:"spec_yaml"`
}

type QueryDeploymentDiffResponse struct {
	Revisions []DeploymentRevisionItem `json:"revisions"`
	Status    string                   `json:"status"`
}

type QueryServiceMapResourceRequest struct {
	ServiceName string `json:"service_name"`
	Resource    string `json:"resource"`
}

type QueryServiceMapRequest struct {
	AccountId string `json:"account_id"`
	Query     QueryServiceMapQuery
}
type QueryServiceMapQuery struct {
	Region    string `json:"region"`
	Resources []QueryServiceMapResourceRequest
}

type ServiceApplicationLink struct {
	Id ServiceApplicationId `json:"Id"`
}

type ServiceApplicationId struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
}

// Key returns the string representation of the ServiceApplicationId in K8s format "namespace:kind:name"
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

// UpstreamLink represents an upstream dependency with string ID (K8s format)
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

// DownstreamLink represents a downstream dependency with object ID (K8s format)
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

type ServiceMapApplication struct {
	Id          ServiceApplicationId `json:"Id"`
	Upstreams   []UpstreamLink       `json:"Upstreams"`
	Downstreams []DownstreamLink     `json:"Downstreams"`
	Status      string               `json:"Status"`
}

type QueryServiceMapResponse struct {
	Applications []ServiceMapApplication `json:"applications"`
}

type TriggerCloudSyncRequest struct {
	AccountId string `json:"account_id" validate:"required"`
}

type TriggerCloudSyncResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

type ApplyCommandRequest struct {
	AccountId   string                 `json:"account_id" validate:"required"`
	ServiceName string                 `json:"service_name" validate:"required"`
	Region      string                 `json:"region" validate:"required"`
	ResourceId  string                 `json:"resource_id" validate:"required"`
	Command     string                 `json:"command" validate:"required"`
	Args        map[string]interface{} `json:"args"`
}

type ApplyCommandResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

type ExecuteCloudCommandRequest struct {
	AccountId        string   `json:"account_id" validate:"required"`
	Commands         []string `json:"commands" validate:"required,min=1"`
	RecommendationId string   `json:"recommendation_id"`
	ResolutionId     string   `json:"resolution_id"`
}

type CommandResult struct {
	Command string `json:"command"`
	Status  string `json:"status"` // SUCCESS | FAILED | NOT_EXECUTED
	Output  string `json:"output,omitempty"`
	Error   string `json:"error,omitempty"`
}

type ExecuteCloudCommandResponse struct {
	Results []CommandResult `json:"results"`
}
