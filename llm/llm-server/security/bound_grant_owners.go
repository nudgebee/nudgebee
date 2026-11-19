package security

// BoundGrantOwners names, for each llm-server action actions.yaml flags
// account_enforced or account_agnostic, the package (path under llm-server)
// whose bound-grant test pins it. The gateway admits a grant bound to one
// account for a custom-handler action only when it carries one of those flags
// (app/src/lib/rpcGateway.ts), so removing a handler's account check without
// removing the flag would widen a bound role to the whole tenant. Each owning
// package's TestBoundGrantActionsNameATest requires a test for every action it
// owns: refused for a grant bound to another account (account_enforced), or
// admitted for one (account_agnostic). TestBoundGrantOwnersCoverTheLedgers
// keeps this map and the flags in step.
var BoundGrantOwners = map[string]string{
	// Handler checks (api/authz_test.go).
	"ai_cancel_investigation":               "api",
	"ai_cancel_watch":                       "api",
	"ai_delete_conversation_queued_message": "api",
	"ai_delete_memory":                      "api",
	"ai_execute_investigation":              "api",
	"ai_execute_queued_message":             "api",
	"ai_generate_dashboard":                 "api",
	"ai_generate_log_query":                 "api",
	"ai_generate_metrics_query":             "api",
	"ai_generate_remediation_plan":          "api",
	"ai_generate_workflow":                  "api",
	"ai_get_agent_defaults":                 "api",
	"ai_get_followup_response":              "api",
	"ai_get_kb_document_source":             "api",
	"ai_get_kb_document_plan":               "api",
	"ai_get_kb_limits":                      "api",
	"ai_get_model_config":                   "api",
	"ai_get_rca":                            "api",
	"ai_get_rcaformat":                      "api",
	"ai_get_recommendation":                 "api",
	"ai_list_agents":                        "api",
	"ai_list_conversation_suggestions":      "api",
	"ai_list_kb_retrieval":                  "api",
	"ai_list_memory":                        "api",
	"ai_list_models":                        "api",
	"ai_list_references":                    "api",
	"ai_list_sop_reviews":                   "api",
	"ai_list_tools":                         "api",
	"ai_list_watches_by_conversation":       "api",
	"ai_remediation_generate":               "api",
	"ai_remediation_get":                    "api",
	"ai_update_agent_extension":             "api",
	"ai_update_conversation_queued_message": "api",
	"ai_upsert_rcaformat":                   "api",

	// Knowledge bases, guardrails and agent-KB mappings (knowledge/account_grants_test.go).
	"ai_create_gc":                   "knowledge",
	"ai_create_kb":                   "knowledge",
	"ai_create_kb_mapping":           "knowledge",
	"ai_create_rag":                  "knowledge",
	"ai_delete_gc":                   "knowledge",
	"ai_delete_kb":                   "knowledge",
	"ai_delete_kb_mapping":           "knowledge",
	"ai_get_gc":                      "knowledge",
	"ai_get_kb":                      "knowledge",
	"ai_get_kb_document":             "knowledge",
	"ai_get_kb_load_history":         "knowledge",
	"ai_list_agent_kbs":              "knowledge",
	"ai_list_agents_with_kb_counts":  "knowledge",
	"ai_list_gc":                     "knowledge",
	"ai_list_kb":                     "knowledge",
	"ai_list_kb_agents":              "knowledge",
	"ai_list_kb_documents":           "knowledge",
	"ai_list_kb_run_documents":       "knowledge",
	"ai_sync_kb":                     "knowledge",
	"ai_update_gc":                   "knowledge",
	"ai_update_kb":                   "knowledge",
	"ai_update_kb_enabled":           "knowledge",
	"ai_upsert_kb_document_category": "knowledge",

	// Cost and conversation analytics (analytics/analytics_grants_test.go).
	"ai_aggregate_tool_usage":             "analytics",
	"ai_aggregate_usage_metrics":          "analytics",
	"ai_get_conversation_agent":           "analytics",
	"ai_get_conversation_time_aggregates": "analytics",
	"ai_get_conversation_tree":            "analytics",
	"ai_get_conversation_usage_metrics":   "analytics",
	"ai_get_usage_filters":                "analytics",
	"ai_list_agent_costs":                 "analytics",
	"ai_list_conversation_costs":          "analytics",
	"ai_list_tool_calls":                  "analytics",

	// Custom agents (agents/core).
	"ai_create_agent":                  "agents/core",
	"ai_create_agent_extension":        "agents/core",
	"ai_delete_agent":                  "agents/core",
	"ai_update_agent":                  "agents/core",
	"ai_update_agent_account_override": "agents/core",

	// Custom tools (tools/core).
	"ai_create_tool":                  "tools/core",
	"ai_delete_tool":                  "tools/core",
	"ai_update_tool":                  "tools/core",
	"ai_update_tool_account_override": "tools/core",
}
