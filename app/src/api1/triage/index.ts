import { queryGraphQL, unwrapGraphQL } from '@lib/HttpService';

// -------------------- GraphQL Mutations --------------------

export const EVENT_CLASSIFY = `
mutation EventClassify(
  $event_id: String!
  $classification: String!
  $reason_code: String!
  $reason_text: String
  $priority_direction: String
  $corrected_priority: String
  $apply_scope: String
  $apply_until_hours: Int
  $linked_event_id: String
  $apply_to_existing: Boolean
  $confirmed: Boolean
  $preserve_status: Boolean
) {
  events_update_classification(
    event_id: $event_id
    classification: $classification
    reason_code: $reason_code
    reason_text: $reason_text
    priority_direction: $priority_direction
    corrected_priority: $corrected_priority
    apply_scope: $apply_scope
    apply_until_hours: $apply_until_hours
    linked_event_id: $linked_event_id
    apply_to_existing: $apply_to_existing
    confirmed: $confirmed
    preserve_status: $preserve_status
  ) {
    success
    classification_id
    rule_created
    rule_id
    rule_expires_at
    bulk_operation {
      job_id
      events_to_update
      status
    }
  }
}
`;

export const EVENT_CLASSIFY_PREVIEW = `
mutation EventClassifyPreview(
  $event_id: String!
  $classification: String!
  $apply_scope: String
  $apply_until_hours: Int
) {
  events_dryrun_classification(
    event_id: $event_id
    classification: $classification
    apply_scope: $apply_scope
    apply_until_hours: $apply_until_hours
  ) {
    current_event {
      id
      title
      new_status
    }
    existing_events {
      count
      sample_titles
      will_be_updated
    }
    future_events {
      rule_applies
      scope_description
    }
    rule_to_create {
      rule_type
      match_criteria
      action
      expires_at
    }
  }
}
`;

export const EVENT_CREATE_TRIAGE_RULE = `
mutation EventCreateTriageRule(
  $cloud_account_id: String!
  $rule_type: String!
  $action: String!
  $match_source: String
  $match_alertname: String
  $match_namespace: String
  $match_service: String
  $match_fingerprint: String
  $match_labels: String
  $match_priority: String
  $match_finding_type: String
  $action_value: String
  $priority: Int
  $effective_until: String
  $name: String
  $description: String
  $apply_to_existing: Boolean
  $schedule: jsonb
) {
  event_create_triage_rule(
    cloud_account_id: $cloud_account_id
    rule_type: $rule_type
    action: $action
    match_source: $match_source
    match_alertname: $match_alertname
    match_namespace: $match_namespace
    match_service: $match_service
    match_fingerprint: $match_fingerprint
    match_labels: $match_labels
    match_priority: $match_priority
    match_finding_type: $match_finding_type
    action_value: $action_value
    priority: $priority
    effective_until: $effective_until
    name: $name
    description: $description
    apply_to_existing: $apply_to_existing
    schedule: $schedule
  ) {
    success
    rule {
      id
      account_id
      name
      description
      rule_type
      action
      priority
      enabled
      match_alertname
      match_namespace
      match_service
      match_fingerprint
      match_source
      match_priority
      match_labels
      match_finding_type
      match_occurrence_greater_than
      action_value
      effective_from
      effective_until
      is_editable
      is_system_rule
      is_overridden
      match_count
      apply_to_existing
      schedule
      created_at
      updated_at
    }
    bulk_operation {
      events_to_update
      status
    }
    error
  }
}
`;

export const EVENT_UPDATE_TRIAGE_RULE = `
mutation EventUpdateTriageRule(
  $cloud_account_id: String!
  $rule_id: String!
  $rule_type: String!
  $action: String!
  $match_source: String
  $match_alertname: String
  $match_namespace: String
  $match_service: String
  $match_fingerprint: String
  $match_labels: String
  $match_priority: String
  $match_finding_type: String
  $action_value: String
  $priority: Int
  $effective_until: String
  $name: String
  $description: String
  $apply_to_existing: Boolean
  $schedule: jsonb
  $enabled: Boolean
) {
  event_update_triage_rule(
    cloud_account_id: $cloud_account_id
    rule_id: $rule_id
    rule_type: $rule_type
    action: $action
    match_source: $match_source
    match_alertname: $match_alertname
    match_namespace: $match_namespace
    match_service: $match_service
    match_fingerprint: $match_fingerprint
    match_labels: $match_labels
    match_priority: $match_priority
    match_finding_type: $match_finding_type
    action_value: $action_value
    priority: $priority
    effective_until: $effective_until
    name: $name
    description: $description
    apply_to_existing: $apply_to_existing
    schedule: $schedule
    enabled: $enabled
  ) {
    success
    rule {
      id
      account_id
      name
      description
      rule_type
      action
      priority
      enabled
      match_alertname
      match_namespace
      match_service
      match_fingerprint
      match_source
      match_priority
      match_labels
      match_finding_type
      match_occurrence_greater_than
      action_value
      effective_from
      effective_until
      is_editable
      is_system_rule
      is_overridden
      match_count
      apply_to_existing
      schedule
      created_at
      updated_at
    }
    bulk_operation {
      events_to_update
      status
    }
    error
  }
}
`;

export const EVENT_PREVIEW_TRIAGE_RULE = `
mutation EventPreviewTriageRule(
  $cloud_account_id: String!
  $rule_type: String!
  $action: String!
  $match_source: String
  $match_alertname: String
  $match_namespace: String
  $match_service: String
  $match_fingerprint: String
  $match_labels: String
  $match_priority: String
  $match_finding_type: String
) {
  events_dryrun_triage_rule(
    cloud_account_id: $cloud_account_id
    rule_type: $rule_type
    action: $action
    match_source: $match_source
    match_alertname: $match_alertname
    match_namespace: $match_namespace
    match_service: $match_service
    match_fingerprint: $match_fingerprint
    match_labels: $match_labels
    match_priority: $match_priority
    match_finding_type: $match_finding_type
  ) {
    matching_events_count
    sample_events {
      id
      title
      namespace
      service
    }
    new_status
  }
}
`;

export interface IncidentMember {
  incident_id: string;
  member_key: string;
  alert_name: string;
  title: string;
  subject: string;
  is_chronic: boolean;
  firing_count: number;
  first_seen_at: string;
  last_seen_at: string;
  /** The merged incident this alert came in with; '' when it joined directly. */
  merged_from_incident_id: string;
  event_id: string;
  score: number | null;
  priority: string;
  workload: string;
  namespace: string;
  investigated: boolean;
}

export interface IncidentAnalysisMember {
  member_key: string;
  alert_name: string;
  subject: string;
  verdict: 'proven' | 'possibly_related' | 'not_part' | 'not_judged';
  reason: string;
  old_report: boolean;
}

export interface IncidentAnalysis {
  cause: string;
  began_at: string;
  confidence: 'proven' | 'likely' | 'unknown';
  members: IncidentAnalysisMember[];
  other_problems: string[];
  /** other_problems with the alerts each is about; absent on analyses stored before it existed. */
  other_problem_alerts?: { title: string; member_keys: string[] }[];
  conflicts: string[];
}

export interface IncidentMergedFrom {
  id: string;
  title: string;
  reason: string;
  merged_at: string;
}

export interface IncidentSummary {
  id: string;
  cloud_account_id: string;
  status: string;
  title: string;
  started_at: string;
  closed_at: string | null;
  analysis: IncidentAnalysis | null;
  score: number | null;
  priority: string;
  priority_member_key: string;
  /** 'proven': set by a member the analysis proved part of the problem; 'members': by any member. */
  priority_basis: '' | 'proven' | 'members';
  workload: string;
  namespace: string;
  last_seen_at: string | null;
  members: IncidentMember[];
  merged_from: IncidentMergedFrom[];
}

export interface IncidentListParams {
  cloud_account_ids?: string[];
  // Only these incidents (the Triage Inbox opening one incident row).
  incident_ids?: string[];
  start_time?: number;
  end_time?: number;
  status?: '' | 'open' | 'closed';
  priorities?: string[];
  search?: string;
  sort?: 'priority' | 'recent';
  limit?: number;
  offset?: number;
}

export interface IncidentList {
  incidents: IncidentSummary[];
  total: number;
  open_count: number;
  closed_count: number;
}

const INCIDENTS_LIST = `
mutation IncidentsList(
  $cloud_account_ids: [String]
  $incident_ids: [String]
  $start_time: Float
  $end_time: Float
  $status: String
  $priorities: [String]
  $search: String
  $sort: String
  $limit: Int
  $offset: Int
) {
  incidents_list(
    cloud_account_ids: $cloud_account_ids
    incident_ids: $incident_ids
    start_time: $start_time
    end_time: $end_time
    status: $status
    priorities: $priorities
    search: $search
    sort: $sort
    limit: $limit
    offset: $offset
  ) {
    total
    open_count
    closed_count
    incidents {
      id
      cloud_account_id
      status
      title
      started_at
      closed_at
      analysis
      score
      priority
      priority_member_key
      priority_basis
      workload
      namespace
      last_seen_at
      members {
        incident_id
        member_key
        alert_name
        title
        subject
        is_chronic
        firing_count
        first_seen_at
        last_seen_at
        merged_from_incident_id
        event_id
        score
        priority
        workload
        namespace
        investigated
      }
      merged_from {
        id
        title
        reason
        merged_at
      }
    }
  }
}
`;

export const EVENT_GET_TRIAGE_RULES = `
mutation EventGetTriageRules(
  $cloud_account_id: String
  $cloud_account_ids: [String]
  $rule_type: String
  $enabled: Boolean
) {
  event_get_triage_rules(
    cloud_account_id: $cloud_account_id
    cloud_account_ids: $cloud_account_ids
    rule_type: $rule_type
    enabled: $enabled
  ) {
    rules {
      id
      account_id
      name
      description
      rule_type
      action
      action_value
      priority
      enabled
      match_alertname
      match_namespace
      match_service
      match_fingerprint
      match_source
      match_priority
      match_labels
      match_finding_type
      match_occurrence_greater_than
      effective_from
      effective_until
      is_editable
      can_override
      is_system_rule
      is_overridden
      match_count
      last_matched_at
      apply_to_existing
      schedule
      created_by
      updated_by
      created_at
      updated_at
    }
  }
}
`;

export const EVENT_LIST_TRIAGE_SOURCES = `
mutation EventListTriageSources($provider: String, $cloud_account_id: String) {
  event_list_triage_sources(provider: $provider, cloud_account_id: $cloud_account_id) {
    sources {
      label
      value
      provider
    }
  }
}
`;

// One Source option for the Create/Edit Triage Rule form (from event_list_triage_sources).
export interface TriageSource {
  label: string;
  value: string;
  provider?: string;
}

export const EVENT_DELETE_TRIAGE_RULE = `
mutation EventDeleteTriageRule(
  $cloud_account_id: String!
  $rule_id: String!
  $hard_delete: Boolean
) {
  event_delete_triage_rule(
    cloud_account_id: $cloud_account_id
    rule_id: $rule_id
    hard_delete: $hard_delete
  ) {
    success
    error
  }
}
`;

export const EVENT_TOGGLE_SYSTEM_RULE_OVERRIDE = `
mutation EventToggleSystemRuleOverride(
  $cloud_account_id: String!
  $system_rule_id: String!
  $disabled: Boolean!
) {
  events_update_rule_override(
    cloud_account_id: $cloud_account_id
    system_rule_id: $system_rule_id
    disabled: $disabled
  ) {
    success
    error
    is_overridden
  }
}
`;

export const EVENT_UPDATE_NB_STATUS = `
mutation EventUpdateNBStatus(
  $event_id: String!
  $nb_status: String!
  $snoozed_until: String
  $reason_text: String
) {
  event_update_nb_status(
    event_id: $event_id
    nb_status: $nb_status
    snoozed_until: $snoozed_until
    reason_text: $reason_text
  ) {
    success
    prev_status
    new_status
  }
}
`;

export const EVENT_GET_DUPLICATES = `
mutation EventGetDuplicates($event_id: String!) {
  event_get_duplicates(event_id: $event_id) {
    duplicates {
      event_id
      fingerprint
      occurrence_number
      first_event_id
      starts_at
    }
  }
}
`;

export const EVENT_GET_DUPLICATE_SUGGESTIONS = `
mutation EventGetDuplicateSuggestions($event_id: String!) {
  event_get_duplicate_suggestions(event_id: $event_id) {
    suggestions {
      event_id
      title
      starts_at
      occurrence_number
      is_first
    }
  }
}
`;

export const EVENT_GET_TRIAGE_RULE_EVENTS = `
mutation EventGetTriageRuleEvents(
  $rule_id: String!
  $account_id: String
  $limit: Int
  $offset: Int
  $start_date: String
  $end_date: String
) {
  event_get_triage_rule_events(
    rule_id: $rule_id
    account_id: $account_id
    limit: $limit
    offset: $offset
    start_date: $start_date
    end_date: $end_date
  ) {
    events {
      id
      account_id
      title
      subject_name
      subject_namespace
      subject_type
      priority
      status
      nb_status
      starts_at
      classified_at
      classification
      fingerprint
    }
    total
    limit
    offset
  }
}
`;

export const EVENT_GET_THRESHOLD_SUGGESTION = `
mutation EventGetThresholdSuggestion($event_id: String!) {
  event_get_threshold_suggestion(event_id: $event_id) {
    available
    source
    alert_definition {
      metric_name
      metric_namespace
      operator
      current_threshold
      aggregation
      period
      evaluation_periods
      alarm_name
    }
    firing_analysis {
      total_occurrences
      time_range_days
      avg_firings_per_day
    }
    suggestion {
      suggested_threshold
      reason
      confidence
      metric_p50
      metric_p90
      metric_p95
      metric_p99
      estimated_reduction
      method
      recommendation_type
      recommendation_label
      suggested_duration
      duration_reason
      current_duration_seconds
      measured_on
      measured_on_other
      fetch_failed_at
      risk_level
      risk_warnings
    }
    alert_quality {
      classification
      recommendation
      firing_frequency
      resolution_rate
      engagement_rate
      flapping_rate
      transient_rate
      duration_p90
      instant_rate
    }
    error
  }
}
`;

export const EVENT_LIST_THRESHOLD_SUGGESTIONS = `
mutation EventListThresholdSuggestions(
  $cloud_account_id: String
  $cloud_account_ids: [String]
  $source: String
  $confidence: String
  $limit: Int
  $offset: Int
) {
  event_list_threshold_suggestions(
    cloud_account_id: $cloud_account_id
    cloud_account_ids: $cloud_account_ids
    source: $source
    confidence: $confidence
    limit: $limit
    offset: $offset
  ) {
    suggestions {
      id
      alert_rule_key
      fingerprint
      cloud_account_id
      source
      alert_name
      metric_name
      metric_namespace
      current_threshold
      operator
      suggested_threshold
      reason
      confidence
      estimated_reduction
      method
      recommendation_type
      recommendation_label
      computed_at
      event_aggregation_key
      firing_analysis
      alert_quality
      metric_stats
      query_metadata
      apply_status
      apply_method
      applied_at
      applied_by
      applied_threshold
      previous_threshold
      pr_url
      resolution_status
      resolution_message
    }
    total
  }
}
`;

export const EVENT_GET_THRESHOLD_APPLY_OPTIONS = `
mutation EventGetThresholdApplyOptions($alert_rule_key: String!, $cloud_account_id: String!) {
  event_get_threshold_apply_options(alert_rule_key: $alert_rule_key, cloud_account_id: $cloud_account_id) {
    options {
      method
      available
      reason
    }
    risk_level
    requires_override
    preview_expr
    preview_error
    current_threshold
    new_threshold
    operator
    current_duration_seconds
    current_duration_known
    new_duration_minutes
  }
}
`;

export const EVENT_APPLY_THRESHOLD_SUGGESTION = `
mutation EventApplyThresholdSuggestion(
  $alert_rule_key: String!
  $cloud_account_id: String!
  $method: String!
  $override_risk: Boolean
  $accept_value: Float
  $accept_duration: Int
  $git_provider: String
  $git_integration: String
  $git_file_path: String
  $git_org: String
  $git_repo: String
  $git_branch: String
  $reference_link: String
) {
  event_apply_threshold_suggestion(
    alert_rule_key: $alert_rule_key
    cloud_account_id: $cloud_account_id
    method: $method
    override_risk: $override_risk
    accept_value: $accept_value
    accept_duration: $accept_duration
    git_provider: $git_provider
    git_integration: $git_integration
    git_file_path: $git_file_path
    git_org: $git_org
    git_repo: $git_repo
    git_branch: $git_branch
    reference_link: $reference_link
  ) {
    status
    method
    applied_expr
    previous_threshold
    applied_threshold
    resolution_id
    error
  }
}
`;

export const EVENT_REVERT_THRESHOLD_SUGGESTION = `
mutation EventRevertThresholdSuggestion($alert_rule_key: String!, $cloud_account_id: String!) {
  event_revert_threshold_suggestion(alert_rule_key: $alert_rule_key, cloud_account_id: $cloud_account_id) {
    status
    method
    applied_expr
    previous_threshold
    applied_threshold
    error
  }
}
`;

// -------------------- Types --------------------

export interface ClassifyEventInput {
  event_id: string;
  classification: 'true_positive' | 'false_positive' | 'benign_positive' | 'duplicate';
  reason_code: string;
  reason_text?: string;
  priority_direction?: 'too_high' | 'correct' | 'too_low';
  corrected_priority?: string;
  apply_scope: 'this_event' | 'this_fingerprint' | 'time_limited';
  apply_until_hours?: number;
  linked_event_id?: string;
  apply_to_existing: boolean;
  confirmed: boolean;
  /** Keep the event's triage status (nb_status) untouched — used by pure priority corrections. */
  preserve_status?: boolean;
}

export interface ClassifyPreviewInput {
  event_id: string;
  classification: string;
  apply_scope: string;
  apply_until_hours?: number;
}

export type TriageRuleType = 'suppression' | 'scoring' | 'classification' | 'priority_pin' | 'maintenance_window';

export type MaintenanceDay = 'mon' | 'tue' | 'wed' | 'thu' | 'fri' | 'sat' | 'sun';

/** One weekly window; an end at or before the start runs into the next day. Times are HH:MM. */
export interface MaintenanceWindow {
  days: MaintenanceDay[];
  start: string;
  end: string;
}

/** One-time window: local wall-clock times in the schedule's time zone, "YYYY-MM-DDTHH:MM" (no offset). */
export interface MaintenanceOnce {
  start: string;
  end: string;
}

/**
 * Schedule of a maintenance_window triage rule (#44131): an IANA time zone plus exactly one of
 * `windows` (repeats weekly, up to 14) or `once` (a single window of at most 14 days).
 */
export interface MaintenanceSchedule {
  timezone: string;
  windows?: MaintenanceWindow[];
  once?: MaintenanceOnce;
}

export interface CreateTriageRuleInput {
  cloud_account_id: string;
  rule_type: TriageRuleType;
  action: string;
  match_alertname?: string;
  match_namespace?: string;
  match_service?: string;
  match_fingerprint?: string;
  match_source?: string;
  match_priority?: string;
  match_labels?: string;
  match_finding_type?: string;
  action_value?: string;
  priority?: number;
  effective_until?: string;
  name?: string;
  description?: string;
  apply_to_existing?: boolean;
  /** Required for (and only allowed on) maintenance_window rules. */
  schedule?: MaintenanceSchedule;
}

export interface RulePreviewInput {
  cloud_account_id: string;
  rule_type: string;
  action: string;
  match_alertname?: string;
  match_namespace?: string;
  match_service?: string;
  match_fingerprint?: string;
  match_source?: string;
  match_priority?: string;
  match_labels?: string;
  match_finding_type?: string;
}

export interface RulePreviewResponse {
  matching_events_count: number;
  sample_events: {
    id: string;
    title: string;
    namespace?: string;
    service?: string;
  }[];
  new_status: string;
}

export interface GetTriageRulesInput {
  cloud_account_id?: string;
  cloud_account_ids?: string[];
  rule_type?: string;
  enabled?: boolean;
}

export interface DeleteTriageRuleInput {
  cloud_account_id: string;
  rule_id: string;
  hard_delete: boolean;
}

export interface UpdateTriageRuleInput {
  cloud_account_id: string;
  rule_id: string;
  rule_type: TriageRuleType;
  action: string;
  match_alertname?: string;
  match_namespace?: string;
  match_service?: string;
  match_fingerprint?: string;
  match_source?: string;
  match_priority?: string;
  match_labels?: string;
  match_finding_type?: string;
  action_value?: string;
  priority?: number;
  effective_until?: string;
  name?: string;
  description?: string;
  apply_to_existing?: boolean;
  enabled?: boolean;
  /** Required for (and only allowed on) maintenance_window rules. */
  schedule?: MaintenanceSchedule;
}

export interface UpdateNBStatusInput {
  event_id: string;
  nb_status: 'OPEN' | 'ACKNOWLEDGED' | 'INVESTIGATING' | 'ACTION_REQUIRED' | 'SNOOZED' | 'SUPPRESSED' | 'DROPPED' | 'DUPLICATE' | 'RESOLVED';
  snoozed_until?: string;
  /** Optional free-text note explaining why the status was changed; shown on the event timeline. */
  reason_text?: string;
}

export interface TriageRule {
  id: string;
  account_id?: string;
  name?: string;
  description?: string;
  rule_type: string;
  action: string;
  action_value?: string;
  priority: number;
  enabled: boolean;
  match_alertname?: string;
  match_namespace?: string;
  match_service?: string;
  match_fingerprint?: string;
  match_source?: string;
  match_priority?: string;
  match_labels?: string;
  match_finding_type?: string;
  match_occurrence_greater_than?: number;
  effective_from?: string;
  effective_until?: string;
  is_editable: boolean;
  can_override: boolean;
  is_system_rule?: boolean;
  is_overridden?: boolean;
  match_count: number;
  last_matched_at?: string;
  apply_to_existing?: boolean;
  /** Schedule of a maintenance_window rule (weekly or one-time); null on every other type. */
  schedule?: MaintenanceSchedule | null;
  created_by?: string;
  updated_by?: string;
  created_at: string;
  updated_at: string;
}

export interface ToggleSystemRuleOverrideInput {
  cloud_account_id: string;
  system_rule_id: string;
  disabled: boolean;
}

export interface ClassifyPreviewResponse {
  current_event: {
    id: string;
    title: string;
    new_status: string;
  };
  existing_events: {
    count: number;
    sample_titles: string[];
    will_be_updated: boolean;
  };
  future_events: {
    rule_applies: boolean;
    scope_description: string;
  };
  rule_to_create?: {
    rule_type: string;
    match_criteria: string;
    action: string;
    expires_at?: string;
  };
}

export interface DuplicateSuggestion {
  event_id: string;
  title: string;
  starts_at: string;
  occurrence_number: number;
  is_first: boolean;
}

export interface GetTriageRuleEventsInput {
  rule_id: string;
  account_id?: string;
  limit?: number;
  offset?: number;
  start_date?: string;
  end_date?: string;
}

export interface TriageRuleEvent {
  id: string;
  account_id: string;
  title: string;
  subject_name?: string;
  subject_namespace?: string;
  subject_type?: string;
  priority?: string;
  status?: string;
  nb_status?: string;
  starts_at?: string;
  classified_at: string;
  classification: string;
}

export interface GetTriageRuleEventsResponse {
  events: TriageRuleEvent[];
  total: number;
  limit: number;
  offset: number;
}

// -------------------- Reason Codes --------------------

export const REASON_CODES = {
  true_positive: [
    { value: 'correct_severity', label: 'Correct Severity' },
    { value: 'wrong_service_tier', label: 'Wrong Service Tier' },
    { value: 'missing_dependency', label: 'Missing Dependency' },
  ],
  false_positive: [
    { value: 'known_noise', label: 'Known Noise' },
    { value: 'threshold_too_sensitive', label: 'Threshold Too Sensitive' },
    { value: 'test_alert', label: 'Test Alert' },
    { value: 'wrong_environment', label: 'Wrong Environment' },
  ],
  benign_positive: [
    { value: 'maintenance_window', label: 'Maintenance Window' },
    { value: 'expected_behavior', label: 'Expected Behavior' },
    { value: 'batch_job', label: 'Batch Job' },
    { value: 'deployment', label: 'Deployment' },
  ],
  duplicate: [{ value: 'duplicate_incident', label: 'Duplicate Incident' }],
};

export const NB_STATUS_OPTIONS = [
  { value: 'OPEN', label: 'Open' },
  { value: 'ACTION_REQUIRED', label: 'Action Required' },
  { value: 'SNOOZED', label: 'Snoozed' },
  { value: 'SUPPRESSED', label: 'Suppressed' },
  { value: 'DROPPED', label: 'Dropped' },
  { value: 'DUPLICATE', label: 'Duplicate' },
  { value: 'RESOLVED', label: 'Resolved' },
  // ACKNOWLEDGED and INVESTIGATING removed from UI but kept in backend for backwards compatibility
];

/** Info tooltip on the Triage Score column. Deliberately brand-neutral — it
 *  describes the score, and naming the product added nothing but a white-label
 *  leak on partner tenants. Shared so the four tables that show the column
 *  cannot drift apart. */
export const TRIAGE_SCORE_INFO =
  'Triage Score is a context-aware triage score/level, computed using multiple signals beyond raw thresholds such as service criticality, customer/user impact, recurrence frequency, dependency (upstream/downstream) blast radius, and the nature of the service/workload.';

/** What "Source Severity" means, for the investigation panel, where it sits next to the
 *  triage priority and the two can differ. The events tables carry the same sentence on their
 *  column header. */
export const SOURCE_SEVERITY_INFO =
  "The original urgency level assigned by the source monitoring/alerting system, based on that tool's built-in rules or your configured thresholds";

export const TRIAGE_STATUS_INFO =
  'Where your team is with this event: not reviewed yet, needs action, snoozed, or resolved. It is separate from State, so an alert that has stopped firing can still be Open here until someone reviews it.';

export const TRIAGE_STATUS_TOOLTIPS: Record<string, string> = {
  OPEN: 'No triage done yet. Awaiting review.',
  ACTION_REQUIRED: 'Triaged. Waiting on action from your team.',
  SNOOZED: 'Events paused temporarily. Will resume after the set duration.',
  SUPPRESSED: 'Events from this issue will not trigger alerts.',
  DROPPED: 'Issue dismissed and excluded from triage.',
  DUPLICATE: 'Automatically identified as a duplicate.',
  RESOLVED: 'Marked as fixed, or as needing no further action.',
};

export function getTriageStatusTooltip(status: string, snoozedUntil?: string): string {
  if (status === 'SNOOZED' && snoozedUntil) {
    const formatted = new Date(snoozedUntil).toLocaleString(undefined, {
      month: 'short',
      day: 'numeric',
      hour: 'numeric',
      minute: '2-digit',
    });
    return `Snoozed until ${formatted}`;
  }
  return TRIAGE_STATUS_TOOLTIPS[status] || '';
}

export const CLASSIFICATION_OPTIONS = [
  {
    value: 'true_positive',
    label: 'True Positive',
    description: 'This alert correctly identifies an issue that needs attention',
  },
  {
    value: 'false_positive',
    label: 'False Positive',
    description: 'This alert was triggered incorrectly - no actual issue exists',
  },
  {
    value: 'benign_positive',
    label: 'Benign Positive',
    description: 'This alert is correct but represents expected/acceptable behavior',
  },
  {
    value: 'duplicate',
    label: 'Duplicate',
    description: 'This is a duplicate of another event/incident',
  },
];

export const APPLY_SCOPE_OPTIONS = [
  {
    value: 'this_event',
    label: 'This Event Only',
    description: 'Apply classification to this specific event only',
  },
  {
    value: 'this_fingerprint',
    label: 'All Similar Events',
    description: 'Apply to all events with the same fingerprint (past and future)',
  },
  {
    value: 'time_limited',
    label: 'Time Limited',
    description: 'Apply to future events for a limited time period',
  },
];

// -------------------- API Functions --------------------

const apiTriage = {
  /**
   * Preview the impact of classifying an event before confirming
   */
  async classifyPreview(data: ClassifyPreviewInput) {
    try {
      const response = await queryGraphQL(EVENT_CLASSIFY_PREVIEW, 'EventClassifyPreview', {
        event_id: data.event_id,
        classification: data.classification,
        apply_scope: data.apply_scope,
        apply_until_hours: data.apply_until_hours,
      });
      return response?.data?.data?.events_dryrun_classification;
    } catch (error) {
      console.error('Failed to preview classification:', error);
      throw error;
    }
  },

  /**
   * Classify an event as TP/FP/BP/Duplicate
   */
  async classifyEvent(data: ClassifyEventInput) {
    try {
      const response = await queryGraphQL(EVENT_CLASSIFY, 'EventClassify', {
        event_id: data.event_id,
        classification: data.classification,
        reason_code: data.reason_code,
        reason_text: data.reason_text,
        priority_direction: data.priority_direction,
        corrected_priority: data.corrected_priority,
        apply_scope: data.apply_scope,
        apply_until_hours: data.apply_until_hours,
        linked_event_id: data.linked_event_id,
        apply_to_existing: data.apply_to_existing,
        confirmed: data.confirmed,
        preserve_status: data.preserve_status,
      });
      return response?.data?.data?.events_update_classification;
    } catch (error) {
      console.error('Failed to classify event:', error);
      throw error;
    }
  },

  /**
   * List incidents for the Incidents tab.
   */
  async listIncidents(data: IncidentListParams): Promise<IncidentList> {
    const response = await queryGraphQL(INCIDENTS_LIST, 'IncidentsList', data);
    const out = response?.data?.data?.incidents_list;
    return { incidents: out?.incidents ?? [], total: out?.total ?? 0, open_count: out?.open_count ?? 0, closed_count: out?.closed_count ?? 0 };
  },

  /**
   * Get triage rules for an account
   */
  async getTriageRules(data: GetTriageRulesInput) {
    try {
      if (data.cloud_account_id === 'demo') return null;
      const response = await queryGraphQL(EVENT_GET_TRIAGE_RULES, 'EventGetTriageRules', {
        cloud_account_id: data.cloud_account_id,
        cloud_account_ids: data.cloud_account_ids,
        rule_type: data.rule_type,
        enabled: data.enabled,
      });
      return response?.data?.data?.event_get_triage_rules;
    } catch (error) {
      console.error('Failed to get triage rules:', error);
      throw error;
    }
  },

  // List the Source options for the Create/Edit Triage Rule form, from the account's own sources.
  async listTriageSources(provider?: string, cloudAccountId?: string): Promise<TriageSource[]> {
    try {
      const response = await queryGraphQL(EVENT_LIST_TRIAGE_SOURCES, 'EventListTriageSources', {
        provider: provider || undefined,
        cloud_account_id: cloudAccountId || undefined,
      });
      return response?.data?.data?.event_list_triage_sources?.sources ?? [];
    } catch (error) {
      console.error('Failed to list triage sources:', error);
      return [];
    }
  },

  /**
   * Create a new triage rule
   */
  async createTriageRule(data: CreateTriageRuleInput) {
    try {
      if (data.cloud_account_id === 'demo') {
        return {
          data: {
            rule_id: null,
            error: 'Creation of triage rules is not supported for Demo account.',
          },
        };
      }
      const response = await queryGraphQL(EVENT_CREATE_TRIAGE_RULE, 'EventCreateTriageRule', {
        cloud_account_id: data.cloud_account_id,
        rule_type: data.rule_type,
        action: data.action,
        match_source: data.match_source,
        match_alertname: data.match_alertname,
        match_namespace: data.match_namespace,
        match_service: data.match_service,
        match_fingerprint: data.match_fingerprint,
        match_labels: data.match_labels,
        match_priority: data.match_priority,
        match_finding_type: data.match_finding_type,
        action_value: data.action_value,
        priority: data.priority,
        effective_until: data.effective_until,
        name: data.name,
        description: data.description,
        apply_to_existing: data.apply_to_existing,
        schedule: data.schedule,
      });
      return unwrapGraphQL(response, 'Failed to create triage rule')?.event_create_triage_rule;
    } catch (error) {
      // Log the message, not the Error object — Next's dev overlay promotes any
      // console.error(Error) to a blocking runtime-error screen, even for an
      // expected validation failure the caller already handles and displays.
      console.error('Failed to create triage rule:', error instanceof Error ? error.message : error);
      throw error;
    }
  },

  /**
   * Preview how many existing events would match a rule's criteria
   */
  async previewTriageRule(data: RulePreviewInput): Promise<RulePreviewResponse | null> {
    try {
      if (data.cloud_account_id === 'demo') return null;
      const response = await queryGraphQL(EVENT_PREVIEW_TRIAGE_RULE, 'EventPreviewTriageRule', {
        cloud_account_id: data.cloud_account_id,
        rule_type: data.rule_type,
        action: data.action,
        match_source: data.match_source,
        match_alertname: data.match_alertname,
        match_namespace: data.match_namespace,
        match_service: data.match_service,
        match_fingerprint: data.match_fingerprint,
        match_labels: data.match_labels,
        match_priority: data.match_priority,
        match_finding_type: data.match_finding_type,
      });
      return response?.data?.data?.events_dryrun_triage_rule;
    } catch (error) {
      console.error('Failed to preview triage rule:', error);
      throw error;
    }
  },

  /**
   * Delete (or disable) a triage rule
   */
  async deleteTriageRule(data: DeleteTriageRuleInput) {
    try {
      if (data.cloud_account_id === 'demo') {
        return {
          success: false,
          error: 'Deletion of triage rules is not supported for Demo account.',
        };
      }
      const response = await queryGraphQL(EVENT_DELETE_TRIAGE_RULE, 'EventDeleteTriageRule', {
        cloud_account_id: data.cloud_account_id,
        rule_id: data.rule_id,
        hard_delete: data.hard_delete,
      });
      return response?.data?.data?.event_delete_triage_rule;
    } catch (error) {
      console.error('Failed to delete triage rule:', error);
      throw error;
    }
  },

  /**
   * Toggle system rule override for an account (enable/disable a system rule for specific account)
   */
  async toggleSystemRuleOverride(data: ToggleSystemRuleOverrideInput) {
    try {
      if (data.cloud_account_id === 'demo') {
        return {
          success: false,
          error: 'System rule overrides are not supported for Demo account.',
        };
      }
      const response = await queryGraphQL(EVENT_TOGGLE_SYSTEM_RULE_OVERRIDE, 'EventToggleSystemRuleOverride', {
        cloud_account_id: data.cloud_account_id,
        system_rule_id: data.system_rule_id,
        disabled: data.disabled,
      });
      return response?.data?.data?.events_update_rule_override;
    } catch (error) {
      console.error('Failed to toggle system rule override:', error);
      throw error;
    }
  },

  /**
   * Update an existing triage rule
   */
  async updateTriageRule(data: UpdateTriageRuleInput) {
    try {
      if (data.cloud_account_id === 'demo') {
        return {
          success: false,
          error: 'Updating triage rules is not supported for Demo account.',
        };
      }
      const response = await queryGraphQL(EVENT_UPDATE_TRIAGE_RULE, 'EventUpdateTriageRule', {
        cloud_account_id: data.cloud_account_id,
        rule_id: data.rule_id,
        rule_type: data.rule_type,
        action: data.action,
        match_source: data.match_source,
        match_alertname: data.match_alertname,
        match_namespace: data.match_namespace,
        match_service: data.match_service,
        match_fingerprint: data.match_fingerprint,
        match_labels: data.match_labels,
        match_priority: data.match_priority,
        match_finding_type: data.match_finding_type,
        action_value: data.action_value,
        priority: data.priority,
        effective_until: data.effective_until,
        name: data.name,
        description: data.description,
        apply_to_existing: data.apply_to_existing,
        schedule: data.schedule,
        enabled: data.enabled,
      });
      return unwrapGraphQL(response, 'Failed to update triage rule')?.event_update_triage_rule;
    } catch (error) {
      // See the matching comment in createTriageRule: log the message, not the
      // Error object, to avoid Next's dev overlay treating a handled validation
      // failure as a runtime crash.
      console.error('Failed to update triage rule:', error instanceof Error ? error.message : error);
      throw error;
    }
  },

  /**
   * Update the NB status of an event
   */
  async updateNBStatus(data: UpdateNBStatusInput) {
    try {
      const response = await queryGraphQL(EVENT_UPDATE_NB_STATUS, 'EventUpdateNBStatus', {
        event_id: data.event_id,
        nb_status: data.nb_status,
        snoozed_until: data.snoozed_until,
        reason_text: data.reason_text,
      });
      return response?.data?.data?.event_update_nb_status;
    } catch (error) {
      console.error('Failed to update NB status:', error);
      throw error;
    }
  },

  /**
   * Get duplicate suggestions for an event
   */
  async getDuplicates(eventId: string) {
    try {
      const response = await queryGraphQL(EVENT_GET_DUPLICATE_SUGGESTIONS, 'EventGetDuplicateSuggestions', {
        event_id: eventId,
      });
      return response?.data?.data?.event_get_duplicate_suggestions;
    } catch (error) {
      console.error('Failed to get duplicates:', error);
      throw error;
    }
  },

  /**
   * Get events that matched a specific triage rule
   */
  async getTriageRuleEvents(data: GetTriageRuleEventsInput): Promise<GetTriageRuleEventsResponse | null> {
    try {
      if (data.account_id === 'demo') {
        return {
          events: [],
          total: 0,
          limit: 0,
          offset: 0,
        };
      }
      const response = await queryGraphQL(EVENT_GET_TRIAGE_RULE_EVENTS, 'EventGetTriageRuleEvents', {
        rule_id: data.rule_id,
        account_id: data.account_id,
        limit: data.limit,
        offset: data.offset,
        start_date: data.start_date,
        end_date: data.end_date,
      });
      return response?.data?.data?.event_get_triage_rule_events;
    } catch (error) {
      console.error('Failed to get triage rule events:', error);
      throw error;
    }
  },

  /**
   * Get threshold suggestion for a single event
   */
  async getThresholdSuggestion(eventId: string): Promise<ThresholdSuggestionResponse | null> {
    try {
      const response = await queryGraphQL(EVENT_GET_THRESHOLD_SUGGESTION, 'EventGetThresholdSuggestion', {
        event_id: eventId,
      });
      return response?.data?.data?.event_get_threshold_suggestion;
    } catch (error) {
      console.error('Failed to get threshold suggestion:', error);
      return null;
    }
  },

  /**
   * List all cached threshold suggestions
   */
  async listThresholdSuggestions(data: ListThresholdSuggestionsInput): Promise<ListThresholdSuggestionsResponse | null> {
    try {
      if (data.cloud_account_id === 'demo') {
        return {
          suggestions: [],
          total: 0,
        };
      }
      const response = await queryGraphQL(EVENT_LIST_THRESHOLD_SUGGESTIONS, 'EventListThresholdSuggestions', {
        cloud_account_id: data.cloud_account_id,
        cloud_account_ids: data.cloud_account_ids,
        source: data.source,
        confidence: data.confidence,
        limit: data.limit,
        offset: data.offset,
      });
      return response?.data?.data?.event_list_threshold_suggestions;
    } catch (error) {
      console.error('Failed to list threshold suggestions:', error);
      return null;
    }
  },

  /**
   * Get the available apply methods (direct / PR), risk, and a dry-run preview of the
   * rewritten rule for a cached threshold suggestion.
   */
  async getThresholdApplyOptions(data: { alert_rule_key: string; cloud_account_id: string }): Promise<ThresholdApplyOptions | null> {
    try {
      if (data.cloud_account_id === 'demo') {
        return null;
      }
      const response = await queryGraphQL(EVENT_GET_THRESHOLD_APPLY_OPTIONS, 'EventGetThresholdApplyOptions', {
        alert_rule_key: data.alert_rule_key,
        cloud_account_id: data.cloud_account_id,
      });
      return response?.data?.data?.event_get_threshold_apply_options ?? null;
    } catch (error) {
      console.error('Failed to get threshold apply options:', error);
      return null;
    }
  },

  /**
   * Apply a threshold suggestion to the source alert rule (direct write-back or GitOps PR).
   */
  async applyThresholdSuggestion(data: ApplyThresholdInput): Promise<ThresholdApplyResult | null> {
    if (data.cloud_account_id === 'demo') {
      return null;
    }
    const response = await queryGraphQL(EVENT_APPLY_THRESHOLD_SUGGESTION, 'EventApplyThresholdSuggestion', {
      alert_rule_key: data.alert_rule_key,
      cloud_account_id: data.cloud_account_id,
      method: data.method,
      override_risk: data.override_risk,
      accept_value: data.accept_value,
      accept_duration: data.accept_duration,
      git_provider: data.git_provider,
      git_integration: data.git_integration,
      git_file_path: data.git_file_path,
      git_org: data.git_org,
      git_repo: data.git_repo,
      git_branch: data.git_branch,
      reference_link: data.reference_link,
    });
    const result = response?.data?.data?.event_apply_threshold_suggestion;
    if (result) {
      return result;
    }
    const message = response?.data?.errors?.[0]?.message;
    return message ? { status: 'failed', error: message } : null;
  },

  /**
   * Revert a previously applied direct threshold change.
   */
  async revertThresholdSuggestion(data: { alert_rule_key: string; cloud_account_id: string }): Promise<ThresholdApplyResult | null> {
    if (data.cloud_account_id === 'demo') {
      return null;
    }
    const response = await queryGraphQL(EVENT_REVERT_THRESHOLD_SUGGESTION, 'EventRevertThresholdSuggestion', {
      alert_rule_key: data.alert_rule_key,
      cloud_account_id: data.cloud_account_id,
    });
    const result = response?.data?.data?.event_revert_threshold_suggestion;
    if (result) {
      return result;
    }
    const message = response?.data?.errors?.[0]?.message;
    return message ? { status: 'failed', error: message } : null;
  },
};

// -------------------- Threshold Suggestion Types --------------------

export interface ThresholdSuggestionResponse {
  available: boolean;
  source: string;
  alert_definition?: {
    metric_name: string;
    metric_namespace: string;
    operator: string;
    current_threshold: number;
    aggregation: string;
    period: number;
    evaluation_periods: number;
    alarm_name: string;
  };
  firing_analysis?: {
    total_occurrences: number;
    time_range_days: number;
    avg_firings_per_day: number;
  };
  suggestion?: {
    suggested_threshold: number;
    reason: string;
    confidence: string;
    metric_p50: number;
    metric_p90: number;
    metric_p95: number;
    metric_p99: number;
    estimated_reduction: number;
    method?: string;
    recommendation_type?: string;
    /** Server wording for recommendation_type; every screen shows this rather than its own. */
    recommendation_label?: string;
    suggested_duration?: number;
    duration_reason?: string;
    /** The rule's wait before firing today; meaningful when suggested_duration is set. */
    current_duration_seconds?: number;
    /** The instance whose metric was analysed, and whether it is another one than this alert's. */
    measured_on?: string;
    measured_on_other?: boolean;
    /** When the last attempt to read the rule's metric failed; the verdict is then from an earlier run. */
    fetch_failed_at?: string;
    risk_level?: string;
    risk_warnings?: string[];
  };
  alert_quality?: {
    classification: string;
    recommendation: string;
    firing_frequency: number;
    resolution_rate: number;
    engagement_rate: number;
    flapping_rate: number;
    transient_rate: number;
    duration_p90: number;
    instant_rate: number;
  };
  error?: string;
}

export interface ThresholdSuggestionItem {
  id: string;
  alert_rule_key: string;
  fingerprint: string;
  cloud_account_id: string;
  source: string;
  alert_name?: string;
  metric_name?: string;
  metric_namespace?: string;
  current_threshold?: number;
  operator?: string;
  suggested_threshold?: number;
  reason?: string;
  confidence?: string;
  estimated_reduction?: number;
  method?: string;
  recommendation_type?: string;
  /** Server wording for recommendation_type; every screen shows this rather than its own. */
  recommendation_label?: string;
  computed_at?: string;
  event_aggregation_key?: string;
  firing_analysis?: {
    total_occurrences: number;
    time_range_days: number;
    avg_firings_per_day: number;
    metric_values_at_firing: number[];
  };
  alert_quality?: {
    classification: string;
    recommendation: string;
    firing_frequency: number;
    resolution_rate: number;
    engagement_rate: number;
    flapping_rate: number;
    transient_rate: number;
    duration_p90: number;
    instant_rate: number;
  };
  metric_stats?: {
    p50: number;
    p90: number;
    p95: number;
    p99: number;
    median: number;
    mad: number;
    recommendation_type?: string;
    suggested_duration?: number;
    duration_reason?: string;
    current_duration_seconds?: number;
    measured_on?: string;
    measured_on_other?: boolean;
    last_fetch_failed_at?: string;
    last_fetch_error?: string;
    risk_level?: string;
    risk_warnings?: string[];
  };
  query_metadata?: {
    metric_provider: string;
    service_name?: string;
    region?: string;
    metric_names?: string[];
    metric_namespace?: string;
    dimensions?: Array<Record<string, string>>;
    statistics?: string[];
    resource_ids?: string[];
    promql?: string;
  };
  apply_status?: string;
  apply_method?: string;
  applied_at?: string;
  applied_by?: string;
  applied_threshold?: number;
  previous_threshold?: number;
  pr_url?: string | null;
  resolution_status?: string | null;
  resolution_message?: string | null;
}

export interface ThresholdApplyOption {
  method: string;
  available: boolean;
  reason?: string;
}

export interface ThresholdApplyOptions {
  options: ThresholdApplyOption[];
  risk_level?: string;
  requires_override?: boolean;
  preview_expr?: string;
  preview_error?: string;
  current_threshold?: number;
  new_threshold?: number;
  operator?: string;
  /** The rule's wait today (seconds) and the wait this suggestion would set (minutes; 0 = unchanged). */
  current_duration_seconds?: number;
  current_duration_known?: boolean;
  new_duration_minutes?: number;
}

export interface ApplyThresholdInput {
  alert_rule_key: string;
  cloud_account_id: string;
  method: 'direct' | 'pr';
  override_risk?: boolean;
  accept_value?: number;
  accept_duration?: number;
  git_provider?: string;
  git_integration?: string;
  git_file_path?: string;
  git_org?: string;
  git_repo?: string;
  git_branch?: string;
  reference_link?: string;
}

export interface ThresholdApplyResult {
  status: string;
  method?: string;
  applied_expr?: string;
  previous_threshold?: number;
  applied_threshold?: number;
  resolution_id?: string;
  error?: string;
}

export interface ListThresholdSuggestionsInput {
  cloud_account_id?: string;
  cloud_account_ids?: string[];
  source?: string;
  confidence?: string;
  limit?: number;
  offset?: number;
}

export interface ListThresholdSuggestionsResponse {
  suggestions: ThresholdSuggestionItem[];
  total: number;
}

export default apiTriage;
