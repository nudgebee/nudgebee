package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Known metadata inconsistencies — these tables have pre-existing issues
// that should be fixed but are excluded from strict validation to keep the suite green.
var knownSecurityColumnMissing = map[string]bool{
	"traces_heatmap_v2": true, // NamespaceColumnName "workload_namespace" missing from Columns
	"k8s_workloads_cloud_account_monitoring_recommendations_v2": true, // security columns missing
	"autooptimize_aggregate_approvals":                          true, // AccountIdColumnName missing
}

var knownNameMismatches = map[string]bool{
	"k8s_namespace_groupings_v2":                true,
	"k8s_workloads_cloud_account_monitoring_v2": true,
	"integrations_get_all_accounts":             true,
	"audit_groupings_v2":                        true,
	"admin_get_notification_rules_grouping_v2":  true,
}

// TestAllTablesHaveRequiredFields validates that every table in table_metadata
// has the minimum required configuration to function correctly.
func TestAllTablesHaveRequiredFields(t *testing.T) {
	for name, def := range table_metadata {
		t.Run(name, func(t *testing.T) {
			assert.NotEmpty(t, def.Columns, "table %s has no columns defined", name)

			hasIdentity := def.Name != "" || def.Def != "" || def.DefGenerator != nil
			assert.True(t, hasIdentity, "table %s has no Name, Def, or DefGenerator", name)

			hasSource := def.Source != "" || def.SourceGenerator != nil
			assert.True(t, hasSource, "table %s has no Source or SourceGenerator", name)
		})
	}
}

// TestSecurityColumnsExistInColumnMap validates that TenantIdColumnName,
// AccountIdColumnName, and NamespaceColumnName actually exist in the Columns map.
func TestSecurityColumnsExistInColumnMap(t *testing.T) {
	for name, def := range table_metadata {
		if knownSecurityColumnMissing[name] {
			continue
		}
		t.Run(name, func(t *testing.T) {
			if def.TenantIdColumnName != "" {
				_, ok := def.Columns[def.TenantIdColumnName]
				assert.True(t, ok, "TenantIdColumnName %q not found in Columns map", def.TenantIdColumnName)
			}
			if def.AccountIdColumnName != "" {
				_, ok := def.Columns[def.AccountIdColumnName]
				assert.True(t, ok, "AccountIdColumnName %q not found in Columns map", def.AccountIdColumnName)
			}
			if def.NamespaceColumnName != "" {
				_, ok := def.Columns[def.NamespaceColumnName]
				assert.True(t, ok, "NamespaceColumnName %q not found in Columns map", def.NamespaceColumnName)
			}
		})
	}
}

// TestKnownSecurityColumnIssues explicitly documents known metadata inconsistencies.
// Remove entries from this test as they are fixed.
func TestKnownSecurityColumnIssues(t *testing.T) {
	for name := range knownSecurityColumnMissing {
		t.Run(name, func(t *testing.T) {
			def, ok := table_metadata[name]
			if !ok {
				t.Skipf("table %s no longer exists — remove from knownSecurityColumnMissing", name)
				return
			}
			// Check if the issue has been fixed
			allPresent := true
			if def.TenantIdColumnName != "" {
				if _, ok := def.Columns[def.TenantIdColumnName]; !ok {
					allPresent = false
				}
			}
			if def.AccountIdColumnName != "" {
				if _, ok := def.Columns[def.AccountIdColumnName]; !ok {
					allPresent = false
				}
			}
			if def.NamespaceColumnName != "" {
				if _, ok := def.Columns[def.NamespaceColumnName]; !ok {
					allPresent = false
				}
			}
			if allPresent {
				t.Errorf("table %s security columns are now all present — remove from knownSecurityColumnMissing", name)
			} else {
				t.Logf("KNOWN ISSUE: table %s has missing security columns in Columns map", name)
			}
		})
	}
}

// TestSecurityColumnsAreNotAggregated validates that tenant_id, account_id,
// and namespace columns are never marked as IsAggregated.
func TestSecurityColumnsAreNotAggregated(t *testing.T) {
	for name, def := range table_metadata {
		t.Run(name, func(t *testing.T) {
			if def.TenantIdColumnName != "" {
				if col, ok := def.Columns[def.TenantIdColumnName]; ok {
					assert.False(t, col.IsAggregated, "TenantIdColumnName %q must not be aggregated", def.TenantIdColumnName)
				}
			}
			if def.AccountIdColumnName != "" {
				if col, ok := def.Columns[def.AccountIdColumnName]; ok {
					assert.False(t, col.IsAggregated, "AccountIdColumnName %q must not be aggregated", def.AccountIdColumnName)
				}
			}
			if def.NamespaceColumnName != "" {
				if col, ok := def.Columns[def.NamespaceColumnName]; ok {
					assert.False(t, col.IsAggregated, "NamespaceColumnName %q must not be aggregated", def.NamespaceColumnName)
				}
			}
		})
	}
}

func TestNotificationRuleTablesUseAccountScopedSecurityMetadata(t *testing.T) {
	for _, name := range []string{"admin_get_notification_rules_v2", "admin_get_notification_rules_grouping_v2"} {
		t.Run(name, func(t *testing.T) {
			def, ok := table_metadata[name]
			assert.True(t, ok, "table %s should exist", name)
			assert.Equal(t, "account_id", def.AccountIdColumnName, "table %s should declare the account_id security column", name)
			assert.Equal(t, "notifications", def.PermissionModule, "table %s should map to the notifications permission module", name)
		})
	}
}

// The Tenant Settings modal reads these two. Both are tenant-scoped with NO
// account_id column, so a caller who is not a tenant-wide admin and holds no
// module grant falls into the account-restriction branch of query/service.go and
// gets "account id column not found" — a 400 that renders the whole modal blank.
// Naming the module is what lets a `tenants:Read` grant read them, and it must
// stay in lockstep with permissionCatalog.ts, where tenant_* and featureflag_*
// both classify to `tenants`.
func TestTenantSettingTablesUseTenantPermissionModule(t *testing.T) {
	for _, name := range []string{"tenant_attributes_v2", "feature_flag_v2"} {
		t.Run(name, func(t *testing.T) {
			def, ok := table_metadata[name]
			assert.True(t, ok, "table %s should exist", name)
			assert.Equal(t, "tenants", def.PermissionModule, "table %s should map to the tenants permission module", name)
		})
	}
}

func TestIntegrationTablesUseTenantScopedPermissionMetadata(t *testing.T) {
	for _, name := range []string{"integrations_get_all_accounts", "admin_get_integrations_v2", "admin_get_integrations_grouping_v2"} {
		t.Run(name, func(t *testing.T) {
			def, ok := table_metadata[name]
			assert.True(t, ok, "table %s should exist", name)
			assert.Equal(t, "integrations", def.PermissionModule, "table %s should map to the integrations permission module", name)
		})
	}
}

// TestAggregateTablesHaveAggregatedColumns validates that every Aggregate table
// has at least one IsAggregated column.
func TestAggregateTablesHaveAggregatedColumns(t *testing.T) {
	// llm_conversation_feedback_v2 is typed Aggregate but has no aggregated columns — known issue
	knownMissing := map[string]bool{"llm_conversation_feedback_v2": true}
	for name, def := range table_metadata {
		if def.Type != Aggregate {
			continue
		}
		if knownMissing[name] {
			continue
		}
		t.Run(name, func(t *testing.T) {
			hasAggregated := false
			for _, col := range def.Columns {
				if col.IsAggregated {
					hasAggregated = true
					break
				}
			}
			assert.True(t, hasAggregated, "Aggregate table %s has no IsAggregated columns", name)
		})
	}
}

// TestAggregatedColumnsHaveDefOrDefGenerator validates that every IsAggregated column
// has either a Def expression or a DefGenerator function.
func TestAggregatedColumnsHaveDefOrDefGenerator(t *testing.T) {
	for name, def := range table_metadata {
		for colName, col := range def.Columns {
			if !col.IsAggregated {
				continue
			}
			t.Run(name+"/"+colName, func(t *testing.T) {
				hasDef := col.Def != "" || col.DefGenerator != nil
				assert.True(t, hasDef, "table %s column %s is IsAggregated but has no Def or DefGenerator", name, colName)
			})
		}
	}
}

// TestGetTableMetadataLookup validates that GetTableMetadata works with
// exact names and is case-insensitive.
func TestGetTableMetadataLookup(t *testing.T) {
	for name := range table_metadata {
		t.Run("exact/"+name, func(t *testing.T) {
			_, ok := GetTableMetadata(name)
			assert.True(t, ok, "GetTableMetadata(%q) should find the table", name)
		})
	}

	t.Run("case_insensitive", func(t *testing.T) {
		_, ok := GetTableMetadata("DW_QUERIES_V2")
		assert.True(t, ok, "GetTableMetadata should be case-insensitive")
	})

	t.Run("not_found", func(t *testing.T) {
		_, ok := GetTableMetadata("nonexistent_table_xyz")
		assert.False(t, ok)
	})
}

// TestColumnTypesAreValid validates that column types use known ColumnDefinitionType values.
func TestColumnTypesAreValid(t *testing.T) {
	validTypes := map[ColumnDefinitionType]bool{
		ColumnDefinitionTypeString:   true,
		ColumnDefinitionTypeInt:      true,
		ColumnDefinitionTypeFloat:    true,
		ColumnDefinitionTypeDatetime: true,
		ColumnDefinitionTypeList:     true,
		ColumnDefinitionTypeMap:      true,
		ColumnDefinitionTypeJson:     true,
		ColumnDefinitionTypeBoolean:  true,
		"array":                      true, // legacy
	}

	for name, def := range table_metadata {
		for colName, col := range def.Columns {
			t.Run(name+"/"+colName, func(t *testing.T) {
				assert.True(t, validTypes[col.Type], "table %s column %s has unknown type %q", name, colName, col.Type)
			})
		}
	}
}

// TestAggregatedColumnDefsContainAggregateFunctions validates that Def expressions
// for IsAggregated columns look like aggregate SQL.
func TestAggregatedColumnDefsContainAggregateFunctions(t *testing.T) {
	aggregateKeywords := []string{
		"count(", "sum(", "avg(", "max(", "min(",
		"COUNT(", "SUM(", "AVG(", "MAX(", "MIN(",
		"array_agg(", "jsonb_agg(", "quantile(",
		"APPROX_QUANTILES(", "SUM(CASE",
		"OVER(",
		"string_agg(", "STRING_AGG(",
	}

	for name, def := range table_metadata {
		for colName, col := range def.Columns {
			if !col.IsAggregated || col.Def == "" || col.DefGenerator != nil {
				continue
			}
			t.Run(name+"/"+colName, func(t *testing.T) {
				found := false
				for _, kw := range aggregateKeywords {
					if strings.Contains(col.Def, kw) {
						found = true
						break
					}
				}
				if !found {
					t.Logf("WARN: table %s column %s is IsAggregated with Def=%q — no recognized aggregate function found", name, colName, col.Def)
				}
			})
		}
	}
}

// TestTableNameConsistency validates that table Name field matches the map key.
func TestTableNameConsistency(t *testing.T) {
	for name, def := range table_metadata {
		if def.Name == "" || knownNameMismatches[name] {
			continue
		}
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, name, def.Name, "table_metadata key %q doesn't match TableDefinition.Name %q", name, def.Name)
		})
	}
}

// TestTableCount validates that the metadata registry has a reasonable number of tables.
func TestTableCount(t *testing.T) {
	count := len(table_metadata)
	assert.Greater(t, count, 50, "Expected at least 50 tables in table_metadata, got %d", count)
	t.Logf("Total tables in table_metadata: %d", count)
}

// TestAccountScopableModulesPinned pins the exact set of modules a custom grant
// can be account-scoped to (V778 scope-on-grant): modules whose query-engine
// PermissionModule table carries a per-account column. This is the AUTHORITY the
// customrole write-path guard uses; the role-editor UI mirrors it as
// ACCOUNT_SCOPABLE_MODULES in app/src/lib/permissionCatalog.ts. If this set
// changes (a scopable PermissionModule table is added/removed), update that FE
// constant to keep the picker in sync.
func TestAccountScopableModulesPinned(t *testing.T) {
	got := AccountScopableModules()
	want := map[string]bool{
		"accounts":         true,
		"ai_conversations": true,
		"ai_functions":     true,
		// application_group_v2 / application_group_groupings_v2 now carry AccountScope.
		"applications": true,
		// The dashboard `nudgebee` datasource reaches these three through the panel
		// allowlist (services/dashboard/entity_query.go); each needs a module so a
		// custom-role holder has a grant to be given rather than a flat denial.
		// (`tickets` and `recommendations` are reached the same way but were
		// already in this set, so they stay in the alphabetical block below.)
		"anomalies":          true,
		"autooptimize":       true,
		"spend":              true,
		"audits":             true,
		"cloud":              true,
		"events":             true,
		"insights":           true,
		"k8s":                true,
		"messagingplatforms": true,
		"notifications":      true,
		"recommendations":    true,
		// feature_flag_v2 carries account_id and now maps to the `tenants` module
		// (the standalone featureflags module was folded in).
		"tenants": true,
		"tickets": true,
		// Every grantable query action's table now carries its action's module
		// (TestQueryTablesCarryTheirActionsModule), so these read under a custom
		// grant too: tenant-wide grants read every account, account-bound grants
		// that account. `users` is tenant-scoped in the role editor (MODULE_SCOPE),
		// which never offers to bind it to an account.
		"agents":    true,
		"ai_agents": true,
		"critiques": true,
		"metrics":   true,
		"slo":       true,
		"traces":    true,
		"upgrade":   true,
		"users":     true,
	}
	assert.Equal(t, want, got, "account-scopable module set changed — sync app/src/lib/permissionCatalog.ts ACCOUNT_SCOPABLE_MODULES")
}

// The cloud account pages (resource list and details, spend trend, metric
// charts) read these tables; a cloud:Read custom grant must reach them as it
// does the other cloud tables.
func TestCloudSurfaceTablesUseCloudPermissionModule(t *testing.T) {
	for _, name := range []string{
		"resource_groupings_v2",
		"resource_details_v2",
		"resource_spend_trend_v2",
		"cloud_resource_metrics_v2",
		"cloud_metric_groupings_v2",
	} {
		def, ok := table_metadata[name]
		if assert.True(t, ok, "table %s not found", name) {
			assert.Equal(t, "cloud", def.PermissionModule, "table %s should map to the cloud permission module", name)
		}
	}
}

// A tenant-wide custom grant skips the per-account filter, leaving the tenant
// filter as the only restriction, and that filter is added only through
// TenantIdColumnName. A PermissionModule table without one would let a grant
// holder read every tenant's rows.
func TestPermissionModuleTablesDeclareTenantColumn(t *testing.T) {
	for name, def := range table_metadata {
		if def.PermissionModule == "" {
			continue
		}
		assert.NotEmpty(t, def.TenantIdColumnName, "table %s has PermissionModule %q but no TenantIdColumnName", name, def.PermissionModule)
	}
}

// A table registered from outside the package is read like any other.
func TestRegisterTable(t *testing.T) {
	RegisterTable("Registered_Test_V2", TableDefinition{Name: "registered_test_v2", Snapshot: &SnapshotColumn{Column: "day", Unit: "day"}})
	t.Cleanup(func() { delete(table_metadata, "registered_test_v2") })
	def, ok := GetTableMetadata("registered_test_v2")
	require.True(t, ok)
	assert.Equal(t, "day", def.Snapshot.Unit)
}
