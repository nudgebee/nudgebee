package tools

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"regexp"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/samber/lo"
)

func init() {
	core.RegisterNBToolFactory(ToolEventExecuteSql, func(accountId string) (core.NBTool, error) {
		return EventsExecuteTool{}, nil
	})
}

const ToolEventExecuteSql = "events_execute"

const eventsViewWithRanking = `select *
from (
	SELECT
	    id::text,
	    id::text as event_id,
	    created_at,
	    updated_at,
	    finding_id,
	    title,
	    description,
	    source,
	    aggregation_key,
	    failure,
	    finding_type,
	    category,
	    priority,
	    subject_type,
	    subject_name,
	    subject_namespace,
	    subject_node,
	    subject_owner,
	    subject_owner_kind,
	    ends_at,
	    starts_at,
	    fingerprint,
	    evidences::text,
	    cloud_account_id::text,
	    status,
	    labels::text,
	    nb_status,
	    urgency,
	    computed_priority,
	    computed_score,
	    score_factors::text,
	    score_confidence::float8,
	    cluster,
	    service_key,
	    snoozed_until,
	    event_count
	FROM (
	    SELECT
	        *,
	        COUNT(*) OVER (PARTITION BY aggregation_key, subject_name, subject_type, subject_namespace, fingerprint) as event_count,
	        ROW_NUMBER() OVER (PARTITION BY aggregation_key, subject_name, subject_type, subject_namespace, fingerprint ORDER BY starts_at DESC) as rn
	    FROM
	        events
		WHERE starts_at >= '__DATE_FILTER__' and cloud_account_id = '__ACCOUNT_ID__'::uuid
	) ranked_events
	WHERE ranked_events.rn = 1
) as e`

const eventsViewWithId = `
select *
from (
	SELECT
	    id::text,
	    id::text as event_id,
	    created_at,
	    updated_at,
	    finding_id,
	    title,
	    description,
	    source,
	    aggregation_key,
	    failure,
	    finding_type,
	    category,
	    priority,
	    subject_type,
	    subject_name,
	    subject_namespace,
	    subject_node,
	    subject_owner,
	    subject_owner_kind,
	    ends_at,
	    starts_at,
	    fingerprint,
	    evidences::text,
	    cloud_account_id::text,
	    status,
	    labels::text,
	    nb_status,
	    urgency,
	    computed_priority,
	    computed_score,
	    score_factors::text,
	    score_confidence::float8,
	    cluster,
	    service_key,
	    snoozed_until,
	    1 as event_count
	FROM events WHERE cloud_account_id = '__ACCOUNT_ID__'::uuid AND starts_at >= '__DATE_FILTER__'
) as e
`

// resolveEventsViewPlaceholders substitutes the __DATE_FILTER__ and
// __ACCOUNT_ID__ placeholders in an events view template. When skipDateFilter
// is true, the date filter clause is stripped entirely instead of being
// substituted (used for direct ID lookups, so older events stay accessible).
func resolveEventsViewPlaceholders(view, accountId string, skipDateFilter bool) string {
	if skipDateFilter {
		view = strings.ReplaceAll(view, " AND starts_at >= '__DATE_FILTER__'", "")
	} else if strings.Contains(view, "__DATE_FILTER__") {
		last30days := time.Now().AddDate(0, 0, -30)
		daysStr := last30days.Format("2006-01-02")
		view = strings.ReplaceAll(view, "__DATE_FILTER__", daysStr)
	}

	if accountId != "" {
		view = strings.ReplaceAll(view, "__ACCOUNT_ID__", accountId)
	}

	return view
}

type EventsExecuteTool struct {
	core.ReadOnlyTool
	// FullEvidence preserves the complete collected log body on the processed
	// row instead of gutting it to mined error lines / a 500-byte tail. Set by
	// programmatic single-event consumers (the event analyzer, the evidence
	// drill-down tool); the interactive events agent keeps the lean default so
	// query results stay scratchpad-sized.
	FullEvidence bool
}

func (m EventsExecuteTool) Name() string {
	return ToolEventExecuteSql
}

func (m EventsExecuteTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (m EventsExecuteTool) Description() string {
	return "Run a read-only SQL SELECT against the `events` table. Columns (no others exist): id, event_id, created_at, updated_at, finding_id, title, description, source, aggregation_key, failure, finding_type, category, priority, subject_type, subject_name, subject_namespace, subject_node, subject_owner, subject_owner_kind, ends_at, starts_at, fingerprint, evidences, cloud_account_id, status, labels, nb_status, urgency, computed_priority, computed_score, score_factors, score_confidence, cluster, service_key, snoozed_until, event_count. " +
		"To read an event's evidence, select it by id: SELECT evidences FROM events WHERE id = '<event id>' returns it formatted (logs, metrics, tables). Always filter by id when reading evidences; it is too large to scan across many events. " +
		"To pick out fields instead: evidences is a JSON array stored as text with items of type, title, data, e.g. jsonb_array_elements(evidences::jsonb)->>'type' in the SELECT list (an event with no evidence then returns no row). labels and score_factors are JSON objects stored as text, e.g. labels::jsonb->>'alertname'. " +
		"Only a single SELECT on events (no joins, subqueries or CTEs; FROM must be only events); results limited to the last 30 days unless filtering by id."
}

func (m EventsExecuteTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "events SQL Query to execute",
			},
		},
		Required: []string{"command"},
	}
}

// errorLogSeverities marks the log-entry severities extracted into
// ErrorLogData so error/warning lines stay available to the investigation
// prompt even when the full log body is too large to inline.
var errorLogSeverities = map[string]bool{
	"ERROR":    true,
	"CRITICAL": true,
	"FATAL":    true,
	"WARNING":  true,
	"WARN":     true,
}

// isLogPatternBreakdownCard reports whether an evidence block is the
// error-log-spike card carrying a breakdown. The action that writes it also
// runs for alerts it only enriches labels for; those cards have no breakdown
// and stay with the generic json evidence.
func isLogPatternBreakdownCard(evidence events.Evidence) bool {
	if evidence.Type != "json" {
		return false
	}
	if actionName, _ := evidence.AdditionalInfo["action_name"].(string); actionName != events.LogPatternBreakdownAction {
		return false
	}
	_, ok := events.DecodeLogPatternBreakdown(evidence.Data)
	return ok
}

// appendLogCoverageNote adds what a log card says about its own coverage to
// note: the span its lines actually cover, and what it kept when the window
// held more lines than the card can. The card states both in additional_info;
// until this read them, a card that was full read as the whole window.
func appendLogCoverageNote(note string, additionalInfo map[string]any) string {
	var parts []string
	start, _ := additionalInfo["log_window_start"].(string)
	end, _ := additionalInfo["log_window_end"].(string)
	if strings.TrimSpace(start) != "" && strings.TrimSpace(end) != "" {
		parts = append(parts, fmt.Sprintf("The collected log lines span %s to %s.", strings.TrimSpace(start), strings.TrimSpace(end)))
	}
	if truncated, _ := additionalInfo["log_truncated"].(bool); truncated {
		if truncationNote, _ := additionalInfo["log_truncation_note"].(string); strings.TrimSpace(truncationNote) != "" {
			parts = append(parts, strings.TrimSpace(truncationNote))
		}
	}
	// Last: readers cut this note from the end, and the span and truncation
	// sentences say more about what the lines can show.
	if group, _ := additionalInfo["log_group_name"].(string); strings.TrimSpace(group) != "" {
		source := fmt.Sprintf("The collected log lines were read from log group %s", strings.TrimSpace(group))
		if prefix, _ := additionalInfo["log_stream_prefix"].(string); strings.TrimSpace(prefix) != "" {
			source += fmt.Sprintf(", streams starting with %s", strings.TrimSpace(prefix))
		}
		parts = append(parts, source+".")
	}
	if len(parts) == 0 {
		return note
	}
	if note == "" {
		return strings.Join(parts, " ")
	}
	return note + " " + strings.Join(parts, " ")
}

// formatErrorLogLine renders a log-evidence entry as
// "<timestamp>\t<SEVERITY>\t<message>" when its severity marks it as an
// error/warning line; the bool reports whether it did.
func formatErrorLogLine(entry map[string]any, message string) (string, bool) {
	sev, _ := entry["severity"].(string)
	sev = strings.ToUpper(strings.TrimSpace(sev))
	if !errorLogSeverities[sev] {
		return "", false
	}
	ts, _ := entry["timestamp"].(string)
	return strings.TrimSpace(ts) + "\t" + sev + "\t" + message, true
}

// anomalyCurrentLabel reads the event's anomaly_current label; labels arrive as a
// JSON string from SQL or as a decoded map.
func anomalyCurrentLabel(labels any) string {
	m, ok := labels.(map[string]any)
	if !ok {
		if str, isStr := labels.(string); isStr && str != "" {
			_ = json.Unmarshal([]byte(str), &m)
		}
	}
	v, _ := m["anomaly_current"].(string)
	return v
}

func (m EventsExecuteTool) processRowWithMessages(data map[string]any, i, c int, messagesMap map[string][]map[string]string) map[string]any {
	investigateData := events.InvestigateData{}
	if data["evidences"] != nil {
		evidencesStr, ok := data["evidences"].(string)
		if !ok {
			slog.Warn("evidence: evidences field is not a string, skipping", "event_id", data["id"], "actual_type", fmt.Sprintf("%T", data["evidences"]))
		}
		evidences := []events.Evidence{}
		if ok {
			if err := common.UnmarshalJson([]byte(evidencesStr), &evidences); err != nil {
				slog.Error("unmarshaling JSON", "error", err)
			}
		}
		for _, evidence := range evidences {

			if events.IsAnomalyRecord(evidence) {
				if summary, ok := events.SummarizeAnomalyRecord(evidence); ok {
					summary.SetLabelValue(anomalyCurrentLabel(data["labels"]))
					investigateData.AnomalyDetection = &summary
				} else {
					slog.Warn("evidence: unreadable anomaly reference_value, skipping", "event_id", data["id"])
				}
				continue
			}

			if evidence.Type == "diff" {
				evidenceData, ok := evidence.Data.(map[string]any)
				if !ok {
					slog.Warn("evidence: skipping malformed evidence", "type", evidence.Type, "event_id", data["id"], "actual_type", fmt.Sprintf("%T", evidence.Data))
					continue
				}
				//for now we dont wantt to diff data as its normally very large
				// keep only insights for now
				if evidenceData["data"] != nil {
					delete(evidenceData, "data")
				}
				evidenceData["start_at"] = evidence.StartAt
				investigateData.Deployment = events.InvestigateDataInsight{
					Data:           evidenceData,
					Insight:        evidence.Insights,
					AdditionalInfo: evidence.AdditionalInfo,
					Title:          evidence.Type,
				}
			} else if evidence.Type == "markdown" && evidence.AdditionalInfo != nil && evidence.AdditionalInfo["type"] == "nubi_enricher" && evidence.LLMResponse != nil && evidence.LLMResponse["session_id"] != nil {
				// add response from Nubi Enricher
				sessionId, ok := evidence.LLMResponse["session_id"].(string)
				if !ok {
					// session_id keyed the messages join; the markdown content + insights
					// on evidence.Data are still usable — fall through to plain markdown.
					slog.Warn("evidence: nubi_enricher has non-string session_id, falling back to plain markdown", "event_id", data["id"], "actual_type", fmt.Sprintf("%T", evidence.LLMResponse["session_id"]))
					investigateData.Markdowns = append(investigateData.Markdowns, events.InvestigateDataInsight{
						Data:           evidence.Data,
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
					continue
				}
				var messages []map[string]string
				if val, ok := messagesMap[sessionId]; ok {
					messages = val
				}

				for _, msg := range messages {
					investigateData.Markdowns = append(investigateData.Markdowns, events.InvestigateDataInsight{
						Data: map[string]any{
							"message":  msg["message"],
							"response": msg["response"],
						},
						Insight: []events.Insight{
							{
								Message:  msg["response"],
								Severity: "info",
							},
						},
						Type: evidence.Type,
					})
				}
			} else if evidence.Type == "markdown" {
				investigateData.Markdowns = append(investigateData.Markdowns, events.InvestigateDataInsight{
					Data:           evidence.Data,
					Insight:        evidence.Insights,
					AdditionalInfo: evidence.AdditionalInfo,
					Title:          evidence.Type,
				})
			} else if evidence.Type == "table" {
				evidenceTable := []map[string]any{}

				evidenceData, ok := evidence.Data.(map[string]any)
				if !ok {
					slog.Warn("evidence: skipping malformed evidence", "type", evidence.Type, "event_id", data["id"], "actual_type", fmt.Sprintf("%T", evidence.Data))
					continue
				}
				rows, okRows := evidenceData["rows"].([]any)
				headers, okHeaders := evidenceData["headers"].([]any)
				if okRows && okHeaders {
					for _, rowAny := range rows {
						row, ok := rowAny.([]any)
						if !ok {
							continue
						}
						rowMap := make(map[string]any)
						for i, headerAny := range headers {
							header, ok := headerAny.(string)
							if !ok {
								continue
							}
							if len(row) > i {
								rowMap[header] = row[i]
							} else {
								rowMap[header] = ""
							}
						}
						evidenceTable = append(evidenceTable, rowMap)
					}
				}
				switch evidenceData["table_name"] {
				case "*Alert labels*":
					investigateData.AlertLabels.Data = evidenceTable
					investigateData.AlertLabels.Insight = evidence.Insights
				case "*Job information*":
					investigateData.JobInformation.Data = evidenceTable
					investigateData.JobInformation.Insight = evidence.Insights
					investigateData.JobInformation.AdditionalInfo = evidence.AdditionalInfo
					investigateData.JobInformation.Title = evidence.Type
				case "*Related Events*":
					investigateData.RelatedEvents.Data = evidenceTable
					investigateData.RelatedEvents.Insight = evidence.Insights
					investigateData.RelatedEvents.AdditionalInfo = evidence.AdditionalInfo
					investigateData.RelatedEvents.Title = evidence.Type
				case "*Job events:*":
					investigateData.JobEvents.Data = evidenceTable
					investigateData.JobEvents.Insight = evidence.Insights
					investigateData.JobEvents.AdditionalInfo = evidence.AdditionalInfo
					investigateData.JobEvents.Title = evidence.Type
				case "*Pod events:*":
					eventData := make([]any, len(evidenceTable))
					for i, v := range evidenceTable {
						eventData[i] = v
					}
					investigateData.PodEvents = append(investigateData.PodEvents, events.InvestigateDataInsight{
						Data:           eventData,
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
				case "*Node events:*":
					eventData := make([]any, len(evidenceTable))
					for i, v := range evidenceTable {
						eventData[i] = v
					}
					investigateData.NodeEvents = append(investigateData.NodeEvents, events.InvestigateDataInsight{
						Data:           eventData,
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
				case "*Job pod events:*":
					investigateData.JobPodEvents.Data = evidenceTable
					investigateData.JobPodEvents.Insight = evidence.Insights
					investigateData.JobPodEvents.AdditionalInfo = evidence.AdditionalInfo
					investigateData.JobPodEvents.Title = evidence.Type
				case "*StatefulSet events:*", "*DaemonSet events:*", "*Deployment events:*":
					// K8s resource events — store alongside pod events
					eventData := make([]any, len(evidenceTable))
					for i, v := range evidenceTable {
						eventData[i] = v
					}
					investigateData.PodEvents = append(investigateData.PodEvents, events.InvestigateDataInsight{
						Data:           eventData,
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidenceData["table_name"].(string),
					})
				case "*Pod and Node OOMKilled data*":
					// OOMKilled data — store alongside pod events for context
					eventData := make([]any, len(evidenceTable))
					for i, v := range evidenceTable {
						eventData[i] = v
					}
					investigateData.PodEvents = append(investigateData.PodEvents, events.InvestigateDataInsight{
						Data:           eventData,
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          "*Pod and Node OOMKilled data*",
					})
				default:
					investigateData.Others = append(investigateData.Others, events.InvestigateDataInsight{
						Data:           evidence.Data,
						Insight:        evidence.Insights,
						Type:           evidence.Type,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
				}
			} else if evidence.Type == "gz" && (strings.Contains(evidence.Filename, "log.gz") || strings.Contains(evidence.Filename, "txt.gz")) {
				dataStr, ok := evidence.Data.(string)
				if !ok {
					slog.Warn("evidence: skipping malformed evidence", "type", evidence.Type, "event_id", data["id"], "actual_type", fmt.Sprintf("%T", evidence.Data))
					continue
				}
				evidenceData := dataStr // fallback: use raw data if decompression fails
				encodedString := strings.TrimSpace(dataStr)
				switch {
				case strings.HasPrefix(encodedString, "b'") && strings.HasSuffix(encodedString, "'"):
					encodedString = strings.TrimSuffix(strings.TrimPrefix(encodedString, "b'"), "'")
				case strings.HasPrefix(encodedString, `b"`) && strings.HasSuffix(encodedString, `"`):
					encodedString = strings.TrimSuffix(strings.TrimPrefix(encodedString, `b"`), `"`)
				}
				decodedData, err := base64.StdEncoding.DecodeString(encodedString)
				if err != nil {
					slog.Error("decoding Base64 string", "error", err)
				} else {
					reader := bytes.NewReader(decodedData)
					gzipReader, err := gzip.NewReader(reader)
					if err != nil {
						slog.Error("creating gzip reader", "error", err)
					} else {
						var buf bytes.Buffer
						_, err = io.Copy(&buf, gzipReader)
						if err != nil {
							slog.Error("decompressing data", "error", err)
						} else {
							evidenceData = buf.String()
						}
						if err := gzipReader.Close(); err != nil {
							slog.Error("closing gzip reader", "error", err)
						}
					}
				}
				if investigateData.LogData != "" {
					investigateData.LogData = investigateData.LogData + "\n" + evidenceData
				} else {
					investigateData.LogData = evidenceData
				}

			} else if evidence.Type == "json" && evidence.AdditionalInfo != nil && (evidence.AdditionalInfo["action_name"] == "signoz_logs_enricher" || evidence.AdditionalInfo["action_name"] == "logs_enricher" || evidence.AdditionalInfo["action_name"] == "cloud_logs" || evidence.AdditionalInfo["action_name"] == "logs") {
				dataStr, ok := evidence.Data.(string)
				if !ok {
					// evidence.Data is already a parsed object (map), try to marshal it back to JSON
					jsonBytes, marshalErr := json.Marshal(evidence.Data)
					if marshalErr != nil {
						slog.Warn("evidence: skipping malformed evidence (json type, cannot marshal)", "type", evidence.Type, "event_id", data["id"], "actual_type", fmt.Sprintf("%T", evidence.Data))
						continue
					}
					dataStr = string(jsonBytes)
				}
				jsonString := strings.TrimSpace(dataStr)
				decodedDataMap := map[string]any{}
				err := common.UnmarshalJson([]byte(jsonString), &decodedDataMap)
				if err != nil {
					slog.Error("decoding json string", "error", err)
					investigateData.LogData = investigateData.LogData + "\n" + dataStr
				} else {
					if dataAny, ok := decodedDataMap["data"]; ok {
						if dataMap, ok := dataAny.(map[string]any); ok && dataMap["result"] != nil {
							if resultArray, ok := dataMap["result"].([]any); ok {
								for _, result := range resultArray {
									if resultMap, ok := result.(map[string]any); ok && resultMap["list"] != nil {
										listAny, _ := resultMap["list"].([]any)
										for _, logMessageAny := range listAny {
											if logMessageMap, ok := logMessageAny.(map[string]any); ok {
												if dataAny, ok := logMessageMap["data"]; ok {
													if dataMap, ok := dataAny.(map[string]any); ok && dataMap["body"] != nil {
														if bodyStr, ok := dataMap["body"].(string); ok {
															investigateData.LogData = investigateData.LogData + "\n" + bodyStr
														}
													}
												}
											}
										}
									}
								}

							}

						} else if resultArray, ok := dataAny.([]any); ok {
							for _, result := range resultArray {
								if dataMap, ok := result.(map[string]any); ok && dataMap["message"] != nil {
									if bodyStr, ok := dataMap["message"].(string); ok {
										investigateData.LogData = investigateData.LogData + "\n" + bodyStr
										// Same bound the raw-text miner honours, so listing
										// queries (many rows) stay scratchpad-sized.
										if len(investigateData.ErrorLogData) < config.Config.LLMServerAgentMaxLogLines {
											if errorLine, isError := formatErrorLogLine(dataMap, bodyStr); isError {
												investigateData.ErrorLogData = append(investigateData.ErrorLogData, errorLine)
											}
										}
									}
								}
							}

						}

					}

				}
				// Carry the enricher's pattern digest (top log templates with
				// counts + level breakdown) so the investigation prompt can
				// surface it — it is far denser signal than the raw log body.
				if summary, ok := evidence.AdditionalInfo["log_summary"]; ok && summary != nil {
					investigateData.LogSummary = summary
				}
				investigateData.LogCoverageNote = appendLogCoverageNote(investigateData.LogCoverageNote, evidence.AdditionalInfo)

			} else if evidence.Type == "api_traces_enricher_v2" || (evidence.Type == "json" && evidence.AdditionalInfo != nil && evidence.AdditionalInfo["action_name"] == "traces") {
				investigateData.Traces.Data = evidence.Data
				if stringData, ok := evidence.Data.(string); ok {
					tracesMap := map[string]any{}
					if err := common.UnmarshalJson([]byte(stringData), &tracesMap); err != nil {
						investigateData.Traces.Data = map[string]any{}
					} else {
						investigateData.Traces.Data = tracesMap
					}
				}
				investigateData.Traces.Insight = evidence.Insights
				investigateData.Traces.AdditionalInfo = evidence.AdditionalInfo
				investigateData.Traces.Title = evidence.Type
			} else if actionName, ok := evidence.AdditionalInfo["action_name"].(string); evidence.Type == "json" && ok && actionName == "pod_enricher" {
				// pod_enricher's payload is a JSON array, not an object — the
				// generic json branch below would fail to match it and drop it
				// into Others. Route it to PodData directly instead.
				var podData any
				if stringData, ok := evidence.Data.(string); ok {
					if err := common.UnmarshalJson([]byte(stringData), &podData); err != nil {
						slog.Error("unmarshaling pod_enricher JSON", "error", err)
						podData = nil
					}
				} else {
					podData = evidence.Data
				}
				investigateData.PodData.Data = podData
				investigateData.PodData.Insight = evidence.Insights
				investigateData.PodData.AdditionalInfo = evidence.AdditionalInfo
				investigateData.PodData.Title = evidence.Type
			} else if isLogPatternBreakdownCard(evidence) {
				// The error-log-spike card gets its own field rather than a slot
				// in Others: the investigation prompt renders it, and Others can
				// be dropped wholesale when the evidence is over budget.
				var cardData any
				if stringData, ok := evidence.Data.(string); ok {
					parsed, err := common.UnmarshalJsonAsMap([]byte(stringData))
					if err != nil {
						slog.Error("unmarshaling log pattern breakdown JSON", "error", err)
					} else {
						cardData = parsed
					}
				} else {
					cardData = evidence.Data
				}
				investigateData.LogPatternBreakdown = events.InvestigateDataInsight{
					Data:           cardData,
					Insight:        evidence.Insights,
					Type:           evidence.Type,
					AdditionalInfo: evidence.AdditionalInfo,
					Title:          evidence.Type,
				}
			} else if evidence.Type == "json" {
				evidenceDataJson := map[string]any{}
				additionalInfo := evidence.AdditionalInfo
				if evidenceStr, ok := evidence.Data.(string); ok {
					parsed, err := common.UnmarshalJsonAsMap([]byte(evidenceStr))
					if err != nil {
						slog.Error("unmarshaling JSON", "error", err, "evidence-data", evidence.Data)
					} else {
						evidenceDataJson = parsed
					}
				} else if evidenceMap, ok := evidence.Data.(map[string]any); ok {
					evidenceDataJson = evidenceMap
				}
				if evidenceDataJson["name"] == "pod_details" {
					if podData, ok := evidenceDataJson["data"].(map[string]any); ok {
						investigateData.PodData.Data = podData
					}
					investigateData.PodData.Insight = evidence.Insights
					investigateData.PodData.AdditionalInfo = evidence.AdditionalInfo
					investigateData.PodData.Title = evidence.Type
				} else if (func() bool {
					if name, ok := evidenceDataJson["name"].(string); ok {
						return strings.Contains(name, "api_failure_enricher")
					}
					return false
				}()) || additionalInfo["title"] == "Nginx Ingress Controller Request" || additionalInfo["title"] == "Kong Request Count for 5xx Error Metrics" {
					investigateData.ApiFailures = append(investigateData.ApiFailures, events.InvestigateDataInsight{
						Data:           evidenceDataJson,
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
				} else if evidenceDataJson["name"] == "noisy_neighbours" {
					investigateData.NoisyNeighbours = append(investigateData.NoisyNeighbours, events.InvestigateDataInsight{
						Data:           evidenceDataJson,
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
				} else if evidenceDataJson["name"] == "node_metric" || additionalInfo["title"] == "Memory Usage Percentage By Nodes" || additionalInfo["title"] == "CPU Usage By Nodes (Core)" {
					investigateData.NodeMetrics = append(investigateData.NodeMetrics, events.InvestigateDataInsight{
						Data:           evidenceDataJson["data"],
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
				} else if evidenceDataJson["name"] == "pod_metric" {
					query, _ := metricCardQuery(evidence.Metadata)
					investigateData.PodMetrics = append(investigateData.PodMetrics, events.InvestigateDataInsight{
						Data:           evidenceDataJson,
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
						Query:          query,
						Unit:           utilisationUnit(evidence.Metadata),
					})
				} else if evidenceDataJson["name"] == "container_metric" {
					investigateData.ContainerMetrics.Data = evidenceDataJson
					investigateData.ContainerMetrics.Insight = evidence.Insights
					investigateData.ContainerMetrics.AdditionalInfo = evidence.AdditionalInfo
					investigateData.ContainerMetrics.Title = evidence.Type
				} else if evidenceDataJson["name"] == "api_traces_enricher" {
					investigateData.Traces.Data = evidenceDataJson
					investigateData.Traces.Insight = evidence.Insights
					investigateData.Traces.AdditionalInfo = evidence.AdditionalInfo
					investigateData.Traces.Title = evidence.Type
				} else if evidenceDataJson["type"] == "database_query_response" {
					investigateData.RDBMSQueryData = append(investigateData.RDBMSQueryData, events.InvestigateDataInsight{
						Data:           evidenceDataJson,
						Type:           evidenceDataJson["type"].(string),
						Insight:        evidence.Insights,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
				} else if evidenceDataJson["type"] == "pod_script_run_enricher" {
					investigateData.UserActions = append(investigateData.UserActions, events.InvestigateDataInsight{
						Data: map[string]any{
							"command":  evidenceDataJson["command"],
							"response": evidenceDataJson["response"],
						},
						Insight:        evidence.Insights,
						Type:           evidence.Type,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					})
				} else if data["source"] == "AWS_CloudWatch_Alarm" && evidenceDataJson["AlarmArn"] != nil {
					investigateData.AlertData = events.InvestigateDataInsight{
						Data:           evidenceDataJson,
						Insight:        evidence.Insights,
						Type:           "AWS_CloudWatch_Alarm",
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					}
				} else {
					other := events.InvestigateDataInsight{
						Data:           evidenceDataJson,
						Insight:        evidence.Insights,
						Type:           evidence.Type,
						AdditionalInfo: evidence.AdditionalInfo,
						Title:          evidence.Type,
					}
					// The workload `metrics` action's card has no section of its own.
					if additionalInfo["action_name"] == "metrics" {
						other.Query, _ = metricCardQuery(evidence.Metadata)
						other.Unit = utilisationUnit(evidence.Metadata)
					}
					investigateData.Others = append(investigateData.Others, other)
				}
			} else if evidence.Type == "prometheus" {
				query, unit := metricCardQuery(evidence.Metadata)
				investigateData.MetricsData = append(investigateData.MetricsData, events.InvestigateDataInsight{
					Data:           evidence.Data,
					Insight:        evidence.Insights,
					AdditionalInfo: evidence.AdditionalInfo,
					Title:          evidence.Type,
					Query:          query,
					Unit:           unit,
				})
			} else if evidence.Type == "service_map" {
				investigateData.ServiceMap = events.InvestigateDataInsight{
					Data:           evidence.Data,
					Insight:        evidence.Insights,
					Type:           evidence.Type,
					AdditionalInfo: evidence.AdditionalInfo,
					Title:          evidence.Type,
				}
			} else if evidence.Type == "metric-anomaly" {
				// Structured anomaly detection result with PromQL query
				investigateData.MetricsData = append(investigateData.MetricsData, events.InvestigateDataInsight{
					Data:           evidence.Data,
					Insight:        evidence.Insights,
					AdditionalInfo: evidence.AdditionalInfo,
					Title:          "metric-anomaly",
				})
			} else if evidence.Type == "file" {
				investigateData.LogCoverageNote = appendLogCoverageNote(investigateData.LogCoverageNote, evidence.AdditionalInfo)
				// Base64 gzipped data — decode like gz type
				if dataStr, ok := evidence.Data.(string); ok {
					encodedString := strings.TrimSpace(dataStr)
					switch {
					case strings.HasPrefix(encodedString, "b'") && strings.HasSuffix(encodedString, "'"):
						encodedString = strings.TrimSuffix(strings.TrimPrefix(encodedString, "b'"), "'")
					case strings.HasPrefix(encodedString, `b"`) && strings.HasSuffix(encodedString, `"`):
						encodedString = strings.TrimSuffix(strings.TrimPrefix(encodedString, `b"`), `"`)
					}
					decodedData, err := base64.StdEncoding.DecodeString(encodedString)
					if err == nil {
						reader := bytes.NewReader(decodedData)
						gzipReader, err := gzip.NewReader(reader)
						if err == nil {
							var buf bytes.Buffer
							_, err = io.Copy(&buf, gzipReader)
							if err == nil {
								if investigateData.LogData != "" {
									investigateData.LogData = investigateData.LogData + "\n" + buf.String()
								} else {
									investigateData.LogData = buf.String()
								}
							}
							_ = gzipReader.Close()
						}
					}
				}
			}
		}

		if investigateData.AnomalyDetection != nil {
			investigateData.AnomalyDetection.NoteWindowCard(investigateData.MetricsData)
		}

		// Per-entry severity extraction (formatErrorLogLine) already filled
		// ErrorLogData when the evidence carried structured severities; only
		// fall back to mining the raw text when it did not.
		if investigateData.LogData != "" && len(investigateData.ErrorLogData) == 0 {
			investigateData.ErrorLogData = GetErrorLinesFromLogStringOrDefault(investigateData.LogData, true)
		}

		// only send full data if overall count is 1, else use error lines as normally this results in very huge data
		if !m.FullEvidence {
			if c != 1 || len(investigateData.ErrorLogData) > 0 {
				investigateData.LogData = ""
			}

			if c == 1 && len(investigateData.LogData) > 0 && len(investigateData.LogData) > 500 {
				investigateData.LogData = lo.Substring(investigateData.LogData, -500, 500)
			}
		}

		data["evidences"] = investigateData
	}

	return data
}

// isValidSQL performs basic validation to check if input looks like SQL
func isValidSQL(input string) bool {
	input = strings.TrimSpace(strings.ToLower(input))

	// Empty input
	if input == "" {
		return false
	}

	// Check if it starts with SQL keywords
	validSQLStarters := []string{"select", "with", "desc", "describe", "show"}
	for _, starter := range validSQLStarters {
		if strings.HasPrefix(input, starter+" ") || input == starter {
			return true
		}
	}

	return false
}

// isDescriptiveText detects if input is descriptive text rather than SQL
func isDescriptiveText(input string) bool {
	input = strings.ToLower(input)

	// Common descriptive phrases that indicate non-SQL input
	descriptivePhrases := []string{
		"the user is asking",
		"i need to use",
		"i will use",
		"this query should",
		"the sql query should",
		"i need to query",
		"let me query",
		"i want to",
	}

	for _, phrase := range descriptivePhrases {
		if strings.Contains(input, phrase) {
			return true
		}
	}

	return false
}

// idLookupPredicateRe extracts the UUID literal out of a single `id = '<uuid>'`
// (or `id='<uuid>'`) equality predicate.
var idLookupPredicateRe = regexp.MustCompile(`(?i)\bid\s*=\s*'([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})'`)

// injectIdPredicate pushes an id-lookup's uuid literal into the view's inner
// WHERE, typed as ::uuid. Without this the id filter only lands in the outer
// wrapper against the view's id::text output column, which defeats
// events_pkey and (combined with the unbounded date range for id lookups)
// falls back to a full BRIN scan of the account's event history. Only
// applies for a single unambiguous id equality; anything else (IN-lists,
// multiple ids) is left unoptimized rather than risk mis-scoping it.
func injectIdPredicate(resolvedView, command string) string {
	matches := idLookupPredicateRe.FindAllStringSubmatch(command, -1)
	if len(matches) != 1 {
		return resolvedView
	}
	return strings.Replace(resolvedView, "FROM events WHERE cloud_account_id",
		"FROM events WHERE id = '"+matches[0][1]+"'::uuid AND cloud_account_id", 1)
}

// bareTimestampRe matches ISO 8601 timestamps that are NOT already inside single quotes.
// Captures: optional comparison operator + bare timestamp like 2025-01-25T13:00:00Z or 2025-01-25 13:00:00
var bareTimestampRe = regexp.MustCompile(`([><=!]+\s*)(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?)`)

// fixBareTimestamps wraps unquoted ISO timestamps in single quotes to prevent
// "trailing junk after numeric literal" errors in PostgreSQL.
func fixBareTimestamps(sql string) string {
	return bareTimestampRe.ReplaceAllStringFunc(sql, func(match string) string {
		// Don't double-quote if already quoted
		idx := strings.Index(sql, match)
		if idx > 0 && sql[idx-1] == '\'' {
			return match
		}
		// Extract the operator and timestamp parts
		parts := bareTimestampRe.FindStringSubmatch(match)
		if len(parts) < 3 {
			return match
		}
		return parts[1] + "'" + parts[2] + "'"
	})
}

// quotedIsoTimestampRe matches a single-quoted ISO 8601 timestamp literal
// (date + time, optional fractional seconds, optional Z/offset). Duration
// literals like '24 hours' don't match because they lack the date+time shape.
var quotedIsoTimestampRe = regexp.MustCompile(`'\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}(?::?\d{2})?)?'`)

// intervalPrefixRe detects an INTERVAL keyword immediately preceding a literal,
// so a timestamp-shaped string used (incorrectly) as an interval is left alone.
var intervalPrefixRe = regexp.MustCompile(`(?i)\binterval\s+$`)

// castIsoTimestampLiterals appends ::timestamp to single-quoted ISO 8601
// timestamp literals so PostgreSQL types them explicitly. Without it, a literal
// used in arithmetic like `'<ts>' - INTERVAL '1 hour'` stays an untyped string
// and PostgreSQL mis-resolves the operator to interval arithmetic, failing with
// "invalid input syntax for type interval" (SQLSTATE 22007).
//
// timestamp (not timestamptz) is used because the primary event time column
// (events.starts_at) is `timestamp without time zone`, so a timestamp-to-
// timestamp comparison needs no session-timezone conversion. Already-cast
// literals (next chars "::") and timestamp-shaped values directly after an
// INTERVAL keyword are skipped.
func castIsoTimestampLiterals(sql string) string {
	locs := quotedIsoTimestampRe.FindAllStringIndex(sql, -1)
	if locs == nil {
		return sql
	}
	var b strings.Builder
	b.Grow(len(sql) + len(locs)*len("::timestamp"))
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		b.WriteString(sql[last:start])
		b.WriteString(sql[start:end])
		if !strings.HasPrefix(sql[end:], "::") && !intervalPrefixRe.MatchString(sql[:start]) {
			b.WriteString("::timestamp")
		}
		last = end
	}
	b.WriteString(sql[last:])
	return b.String()
}

func (m EventsExecuteTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	// A lookup of one event by id runs on the account the event belongs to.
	if matches := idLookupPredicateRe.FindAllStringSubmatch(input.Command, -1); len(matches) == 1 {
		return onEventAccount(nbRequestContext, matches[0][1], func(c core.NbToolContext) (core.NBToolResponse, error) {
			return m.call(c, input)
		})
	}
	return m.call(nbRequestContext, input)
}

func (m EventsExecuteTool) call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbRequestContext = nbRequestContext.ForTarget()
	// Validate that the input is actually SQL, not descriptive text
	if isDescriptiveText(input.Command) {
		return core.NBToolResponse{
			Data:   "Error: Please provide a valid SQL query, not a description. Example: 'SELECT * FROM events WHERE id = 'your-event-id'' or 'SELECT * FROM events ORDER BY starts_at DESC LIMIT 5'",
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	if !isValidSQL(input.Command) {
		return core.NBToolResponse{
			Data:   "Error: Invalid SQL query. Please provide a valid SQL SELECT statement. Example: 'SELECT * FROM events WHERE priority = 'high''",
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	// check only for last 30 days data
	eventsView1 := eventsViewWithRanking
	upperCmd := strings.ToUpper(input.Command)
	isIdLookup := strings.Contains(input.Command, "id = '") || strings.Contains(input.Command, "id='")
	isAggregate := strings.Contains(upperCmd, "GROUP BY") || strings.Contains(upperCmd, "COUNT(") ||
		strings.Contains(upperCmd, "COUNT (") || strings.Contains(upperCmd, "SUM(") ||
		strings.Contains(upperCmd, "AVG(")
	if isIdLookup || isAggregate {
		eventsView1 = eventsViewWithId
	}

	eventsView1 = resolveEventsViewPlaceholders(eventsView1, nbRequestContext.AccountId, isIdLookup)
	if isIdLookup {
		eventsView1 = injectIdPredicate(eventsView1, input.Command)
	}

	input.Command = strings.TrimSuffix(input.Command, ";")
	input.Command = fixBareTimestamps(input.Command)
	input.Command = castIsoTimestampLiterals(input.Command)

	resp, data, err := sqlToolCall(nbRequestContext, input.Command, "events", eventsView1, 0, nil)
	if err != nil {
		return resp, err
	}

	references := []core.NBToolResponseReference{}
	if len(data) > 0 {
		m.enrichData(nbRequestContext, data)
		enriched, marshalErr := sqlResultData(resp, data)
		if marshalErr != nil {
			slog.Error("events: failed to marshal enriched data", "error", marshalErr)
			return core.NBToolResponse{}, marshalErr
		}
		resp.Data = enriched

		for _, e := range data {
			if idStr, ok := e["id"].(string); ok {
				references = append(references, core.GetNudgebeeUIReference(nbRequestContext, "investigate", "Investigate - "+idStr, map[string]string{
					"id":        idStr,
					"accountId": nbRequestContext.AccountId,
				}, ""))
			}
		}
	}
	// Always include the generic Event Details reference so users can investigate
	// further, even when the query returned no rows.
	references = append(references, core.GetNudgebeeUIReferenceForClusterDetails(nbRequestContext, []string{"events", "summary"}, "Event Details", nil, ""))
	resp.References = references

	return resp, nil
}

// ConversationVisibleTo is agents/core's visibility rule, which this package
// cannot import. agents/core sets it at init; unset, nothing is readable.
var ConversationVisibleTo = func(*security.SecurityContext, string) (bool, error) {
	return false, errors.New("events: conversation visibility is not wired")
}

// reportConversationSources mirror agents/core's alert investigation and
// automation sources (can't import it). These runs may carry a person's context
// but write a report others read, so they read as the event, not as that person.
var reportConversationSources = map[string]struct{}{
	"Investigation": {},
	"Automation":    {},
}

// conversationReadable returns the check on whose messages this call may show.
// Every run but a report's reads as its caller: a person in the app, the CLI or
// a Slack/Teams thread is held to the rule, and a system run passes it.
func conversationReadable(nbCtx core.NbToolContext) func(conversationId string) bool {
	if _, report := reportConversationSources[nbCtx.Source]; report {
		return func(string) bool { return true }
	}
	readable := map[string]bool{}
	return func(conversationId string) bool {
		visible, checked := readable[conversationId]
		if !checked {
			var err error
			if visible, err = ConversationVisibleTo(nbCtx.Ctx.GetSecurityContext(), conversationId); err != nil {
				slog.Error("events: unable to check conversation visibility", "error", err, "conversation_id", conversationId)
				visible = false
			}
			readable[conversationId] = visible
		}
		return visible
	}
}

// enricherMessage is one completed turn of a nubi_enricher evidence's conversation.
type enricherMessage struct {
	conversationId, sessionId, message, response string
}

func (m EventsExecuteTool) enrichData(nbCtx core.NbToolContext, data []map[string]any) {
	// 1. Collect session IDs
	sessionIds := []string{}
	parsedEvidences := make([][]events.Evidence, len(data))

	for i, row := range data {
		if row["evidences"] != nil {
			evidenceStr, ok := row["evidences"].(string)
			if ok {
				evs := []events.Evidence{}
				if err := common.UnmarshalJson([]byte(evidenceStr), &evs); err == nil {
					parsedEvidences[i] = evs
					for _, ev := range evs {
						if ev.Type == "markdown" && ev.AdditionalInfo != nil && ev.AdditionalInfo["type"] == "nubi_enricher" && ev.LLMResponse != nil && ev.LLMResponse["session_id"] != nil {
							if sid, ok := ev.LLMResponse["session_id"].(string); ok {
								sessionIds = append(sessionIds, sid)
							}
						}
					}
				}
			}
		}
	}

	// 2. Batch fetch messages
	messagesMap := make(map[string][]map[string]string) // sessionId -> []{message, response}
	if len(sessionIds) > 0 {
		sessionIds = lo.Uniq(sessionIds)
		dbms, err := common.GetDatabaseManager(common.Metastore)
		if err == nil {
			query, args, err := sqlx.In("select lc.id::text, lc.session_id, lcm.message, lcm.response from llm_conversation_messages lcm join llm_conversations lc on lc.id = lcm.conversation_id where lc.session_id IN (?) and lcm.status = 'COMPLETED' and lcm.agent_name != 'router'", sessionIds)
			if err == nil {
				query = dbms.Db.Rebind(query)
				rows, err := dbms.Query(query, args...)
				if err == nil {
					defer func() {
						if err := rows.Close(); err != nil {
							slog.Error("events: failed to close rows", "error", err)
						}
					}()
					fetched := []enricherMessage{}
					for rows.Next() {
						var msg enricherMessage
						if err := rows.Scan(&msg.conversationId, &msg.sessionId, &msg.message, &msg.response); err == nil {
							fetched = append(fetched, msg)
						}
					}
					// After the cursor is drained: the check takes its own connection.
					readable := conversationReadable(nbCtx)
					for _, msg := range fetched {
						if readable(msg.conversationId) {
							messagesMap[msg.sessionId] = append(messagesMap[msg.sessionId], map[string]string{"message": msg.message, "response": msg.response})
						}
					}
				}
			}
		}
	}

	// 3. Process rows
	// Check if any row has parseable evidence — if none do, this is likely an
	// aggregated query (COUNT/GROUP BY) and we should skip evidence processing entirely.
	hasAnyEvidence := false
	for _, evs := range parsedEvidences {
		if len(evs) > 0 {
			hasAnyEvidence = true
			break
		}
	}
	if !hasAnyEvidence {
		// Aggregated query results — remove raw evidence strings, keep other columns intact
		for _, row := range data {
			delete(row, "evidences")
		}
		return
	}

	c := len(data)
	for i, row := range data {
		if c > manifestThreshold {
			// For large result sets, produce lightweight manifests instead of full evidence
			m.buildEvidenceManifest(row, parsedEvidences[i])
		} else {
			m.processRowWithMessages(row, i, c, messagesMap)
		}
	}
}

// manifestThreshold is the number of events above which we produce evidence manifests
// instead of full evidence data. This keeps the response small for the LLM to reason over.
// The LLM can then use get_event_evidence to drill into specific events.
const manifestThreshold = 3

// buildEvidenceManifest replaces the raw evidence JSONB with a lightweight manifest
// listing available evidence types and key insights, without the full raw data.
func (m EventsExecuteTool) buildEvidenceManifest(data map[string]any, evidences []events.Evidence) {
	availableTypes := []string{}
	insights := []string{}
	hasLogs := false
	hasMetrics := false
	hasTraces := false
	hasDeployment := false
	errorSummary := ""

	for _, ev := range evidences {
		// Collect insights from all evidence types
		for _, insight := range ev.Insights {
			if insight.Message != "" {
				insights = append(insights, insight.Message)
			}
		}

		switch ev.Type {
		case "diff":
			hasDeployment = true
			availableTypes = append(availableTypes, "deployment")
		case "gz":
			if strings.Contains(ev.Filename, "log.gz") || strings.Contains(ev.Filename, "txt.gz") {
				hasLogs = true
				availableTypes = append(availableTypes, "logs")
			}
		case "json":
			if ev.AdditionalInfo == nil {
				availableTypes = append(availableTypes, "json_other")
				continue
			}
			actionName, _ := ev.AdditionalInfo["action_name"].(string)
			switch {
			case actionName == "signoz_logs_enricher" || actionName == "logs_enricher" || actionName == "cloud_logs" || actionName == "logs":
				hasLogs = true
				availableTypes = append(availableTypes, "logs")
			case actionName == "pod_details", actionName == "pod_enricher":
				availableTypes = append(availableTypes, "pod_data")
			case strings.Contains(actionName, "api_failure_enricher"):
				availableTypes = append(availableTypes, "api_failures")
			case actionName == "noisy_neighbours":
				availableTypes = append(availableTypes, "noisy_neighbours")
			case actionName == "node_metric":
				hasMetrics = true
				availableTypes = append(availableTypes, "node_metrics")
			case actionName == "pod_metric":
				hasMetrics = true
				availableTypes = append(availableTypes, "pod_metrics")
			case actionName == "container_metric":
				hasMetrics = true
				availableTypes = append(availableTypes, "container_metrics")
			case actionName == "api_traces_enricher":
				hasTraces = true
				availableTypes = append(availableTypes, "traces")
			case actionName == "database_query_response":
				availableTypes = append(availableTypes, "rdbms_query_response")
			case actionName == "pod_script_run_enricher":
				availableTypes = append(availableTypes, "user_actions")
			case isLogPatternBreakdownCard(ev):
				availableTypes = append(availableTypes, "log_pattern_breakdown")
			default:
				title, _ := ev.AdditionalInfo["title"].(string)
				switch title {
				case "Nginx Ingress Controller Request", "Kong Request Count for 5xx Error Metrics":
					availableTypes = append(availableTypes, "api_failures")
				case "Memory Usage Percentage By Nodes", "CPU Usage By Nodes (Core)":
					hasMetrics = true
					availableTypes = append(availableTypes, "node_metrics")
				default:
					availableTypes = append(availableTypes, "json_other")
				}
			}
		case "api_traces_enricher_v2":
			hasTraces = true
			availableTypes = append(availableTypes, "traces")
		case "prometheus":
			hasMetrics = true
			availableTypes = append(availableTypes, "metrics_data")
		case "table":
			evidenceData, ok := ev.Data.(map[string]any)
			if ok {
				tableName, _ := evidenceData["table_name"].(string)
				switch tableName {
				case "*Alert labels*":
					availableTypes = append(availableTypes, "alert_labels")
				case "*Pod events:*":
					availableTypes = append(availableTypes, "pod_events")
				case "*Node events:*":
					availableTypes = append(availableTypes, "node_events")
				case "*Related Events*":
					availableTypes = append(availableTypes, "related_events")
				case "*Job information*":
					availableTypes = append(availableTypes, "job_information")
				default:
					availableTypes = append(availableTypes, "table_other")
				}
			}
		case "markdown":
			availableTypes = append(availableTypes, "markdowns")
		case "service_map":
			availableTypes = append(availableTypes, "service_map")
		case "metric-anomaly":
			hasMetrics = true
			availableTypes = append(availableTypes, "metric_anomaly")
		}
	}

	// Deduplicate available types
	seen := map[string]bool{}
	dedupTypes := []string{}
	for _, t := range availableTypes {
		if !seen[t] {
			seen[t] = true
			dedupTypes = append(dedupTypes, t)
		}
	}

	// Limit insights to first 5 to keep manifest small
	if len(insights) > 5 {
		insights = insights[:5]
	}

	// Extract first error line as summary if we have log insights
	if hasLogs && errorSummary == "" {
		for _, insight := range insights {
			lower := strings.ToLower(insight)
			if strings.Contains(lower, "error") || strings.Contains(lower, "exception") || strings.Contains(lower, "fatal") || strings.Contains(lower, "oom") {
				errorSummary = insight
				break
			}
		}
	}

	manifest := map[string]any{
		"available_evidence_types": dedupTypes,
		"insights":                 insights,
		"has_logs":                 hasLogs,
		"has_metrics":              hasMetrics,
		"has_traces":               hasTraces,
		"has_deployment":           hasDeployment,
		"evidence_count":           len(evidences),
	}
	if errorSummary != "" {
		manifest["error_summary"] = errorSummary
	}

	data["evidences"] = manifest
}
