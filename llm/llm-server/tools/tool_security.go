package tools

import (
	"nudgebee/llm/tools/core"
	"strings"
)

func init() {
	core.RegisterNBToolFactory(ToolSecurityExecute, func(accountId string) (core.NBTool, error) {
		return SecurityExecuteTool{}, nil
	})
}

const SecurityView = `
			with pod_container as (
				select
					cr.workload_name as workload_name ,
					cr.workload_type as workload_type ,
					cr."namespace" as "namespace" ,
					cr.cloud_account_id as cloud_account_id ,
					container ->>'image'::text as image,
					cr.tenant_id as tenant_id
				from
								k8s_pods cr ,
					lateral jsonb_array_elements(cr.meta->'config'->'containers') as container
				where cr.is_active is not false and cr.cloud_account_id is not null 
				and cr.workload_name is not null 
				and cr.workload_type is not null 
				and cr."namespace" is not null 
				group by 	
					cr.workload_name,
					cr.workload_type,
					cr."namespace",
					cr.cloud_account_id ,
					cr.tenant_id ,
					container ->>'image'::text 
			) select
					r.id::text as id,
					-- uuid, not ::text: the SQL tool filters this column by account,
					-- and a cast filter scans every account's findings (2 min on prod).
					r.cloud_account_id as cloud_account_id,
					r.severity,
					r.status,
					r.recommendation->>'image_name'::text as image,
					COALESCE(v.vuln_id, r.recommendation ->>'VulnerabilityID')::text as vulnerability_id,
					COALESCE(r.recommendation ->>'PkgID', v.details->>'pkg_id')::text as package_id,
					r.created_at as created_at,
					r.updated_at as updated_at,
					cr.workload_name,
					cr.workload_type,
					cr.namespace,
					r.rule_name as category,
					-- What securityViewProjection rebuilds recommendation from.
					r.recommendation as raw_finding,
					v.id as raw_vuln_row_id,
					v.vuln_id as raw_vuln_id,
					v.package_name as raw_vuln_package_name,
					v.severity as raw_vuln_severity,
					v.description as raw_vuln_description,
					v.details as raw_vuln_details
			from
					pod_container cr
			right outer join recommendation r on
					r.category = 'Security'
					and r.account_object_id is not null
					and r.cloud_account_id = cr.cloud_account_id
					and r.tenant_id = cr.tenant_id
					and r.recommendation->>'image_name'::text = cr.image
			left outer join vulnerabilities v on
					v.id = r.vulnerability_id
			where cr.image is not null
				-- Open findings only, as the Image Scan tab lists them: a
				-- dismissed, archived or in-progress finding is not an open CVE.
				-- image_scan_summary is the per-image scan-bookkeeping row (one
				-- per image, no CVE), so it never counts as a finding.
				and r.status = 'Open'
				and r.rule_name <> 'image_scan_summary'

		`

// securityViewProjection gives security_view its columns from SecurityView's
// rows. It is applied above the tool's OFFSET 0 (sqlBindTable), so the
// rebuilt recommendation is computed only for the rows a query keeps; built
// inside the view, it was computed for every open finding of the account and
// took most of a 10-20 s query on a large one (#44855).
const securityViewProjection = `
	id, cloud_account_id, severity, status, image, vulnerability_id, package_id,
	created_at, updated_at, workload_name, workload_type, namespace,
	-- image_scan rows had VulnerabilityID/PkgName/Severity/CVSS/etc. trimmed
	-- out of recommendation.recommendation once the vulnerabilities table
	-- was introduced (see V867 migration) — those fields now live on the
	-- linked vulnerabilities row. Reconstruct the legacy shape so this SQL
	-- tool's callers (and the LLM) still see full CVE identity; rows the
	-- migration's backfill couldn't link (no vulnerabilities row) fall back to
	-- the raw, un-reconstructed payload unchanged.
	-- TODO(vulnerabilities-cleanup): this raw_vuln_row_id IS NULL branch must
	-- outlive V867. That migration is DDL only — it backfills nothing (a bulk
	-- backfill would hold ACCESS EXCLUSIVE on recommendation for hours at
	-- production scale), so every pre-existing finding starts unlinked.
	-- Rescans converge live ones within ~a week; findings whose image or host
	-- is gone never do, and V867 leaves recommendation.recommendation
	-- untrimmed precisely so the raw payload stays their source. Do not remove.
	(CASE WHEN raw_vuln_row_id IS NULL THEN raw_finding
		ELSE raw_finding || jsonb_build_object(
			'VulnerabilityID', raw_vuln_id, 'PkgID', COALESCE(raw_finding->'PkgID', raw_vuln_details->'pkg_id'), 'PkgName', raw_vuln_package_name,
			'Severity', raw_vuln_severity, 'CVSS', raw_vuln_details->'cvss', 'Title', raw_vuln_details->'title',
			'Description', raw_vuln_description, 'CweIDs', raw_vuln_details->'cwe_ids', 'VendorIDs', raw_vuln_details->'vendor_ids',
			'References', raw_vuln_details->'references', 'PrimaryURL', raw_vuln_details->'primary_url',
			'DataSource', raw_vuln_details->'data_source', 'PublishedDate', raw_vuln_details->'published_date',
			'LastModifiedDate', raw_vuln_details->'last_modified_date', 'Status', raw_vuln_details->'status',
			'SeveritySource', raw_vuln_details->'severity_source', 'VendorSeverity', raw_vuln_details->'vendor_severity',
			'PkgIdentifier', COALESCE(raw_finding->'PkgIdentifier', raw_vuln_details->'pkg_identifier'),
			'Layer', COALESCE(raw_finding->'Layer', raw_vuln_details->'layer'))
	END)::varchar as recommendation,
	category`

const cisScanView = `
		SELECT
			CAST(r.cloud_account_id AS TEXT) AS cloud_account_id,
			CAST(r.tenant_id AS TEXT) AS tenant_id,
			r.severity AS severity,
			r.severity_weight AS severity_weight,
			r.recommendation ->> 'Id' AS rule_id,
			r.recommendation ->> 'Name' AS rule_name,
			r.recommendation ->> 'Description' AS rule_description,
			COUNT(*) AS count,
			'cis_scan' AS category, 
			r.status AS status,
			MAX(r.updated_at) AS updated_at
		FROM (
			SELECT
				r.*,
				CASE
					WHEN r.severity = 'Critical' THEN 10
					WHEN r.severity = 'High' THEN 8
					WHEN r.severity = 'Medium' THEN 5
					WHEN r.severity = 'Low' THEN 2
					WHEN r.severity = 'Info' THEN 1
					ELSE 0
				END AS severity_weight
			FROM
				recommendation r
			WHERE
				r.rule_name like 'k8s-cis%'
		) AS r
		JOIN cloud_accounts ca ON r.cloud_account_id = ca.id
		JOIN tenant t ON r.tenant_id = t.id
		WHERE
			ca.account_name IS NOT NULL
		GROUP BY
			r.cloud_account_id,
			r.tenant_id,
			r.severity,
			r.severity_weight,
			r.recommendation ->> 'Id',
			r.recommendation ->> 'Name',
			r.recommendation ->> 'Description',
			r.updated_at,
			r.status
		ORDER BY
			r.severity_weight DESC
		
	`
const ToolSecurityExecute = "security_execute"

type SecurityExecuteTool struct {
	core.ReadOnlyTool
}

func (m SecurityExecuteTool) Name() string {
	return ToolSecurityExecute
}

func (m SecurityExecuteTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (m SecurityExecuteTool) Description() string {
	return "Executes a read-only SQL SELECT (in 'command') against the security findings view, which holds open image findings only (dismissed, archived and in-progress ones are left out, so every image finding's status is 'Open'). Columns: workload_name, namespace, severity, status, image, vulnerability_id, package_id, category, recommendation. If the query references 'cis_scan', CIS-benchmark results are returned instead."
}

func (m SecurityExecuteTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "security_view SQL Query to execute",
			},
		},
		Required: []string{"command"},
	}
}

func (m SecurityExecuteTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbRequestContext = nbRequestContext.ForTarget()
	// check if input has security_view or cis_scan
	if strings.Contains(input.Command, "cis_scan") {
		resp, _, err := sqlToolCall(nbRequestContext, input.Command, "security_view", cisScanView, 10, nil)
		if err == nil {
			resp.References = []core.NBToolResponseReference{
				core.GetNudgebeeUIReferenceForClusterDetails(nbRequestContext, []string{"security", "cis-scan"}, "CIS Scan Details", nil, ""),
			}
		}
		return resp, err
	}
	resp, _, err := sqlToolCallProjected(nbRequestContext, input.Command, "security_view", SecurityView, securityViewProjection, 10, nil)
	if err == nil {
		resp.References = []core.NBToolResponseReference{
			core.GetNudgebeeUIReferenceForClusterDetails(nbRequestContext, []string{"security", "image-scan"}, "Image Scan Details", nil, ""),
		}
	}
	return resp, err
}
