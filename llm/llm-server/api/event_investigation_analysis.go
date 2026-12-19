package api

import "encoding/json"

// investigationAnalysisDoc is what the investigation row's analysis column stores: the change plan's fields at the
// top level (unchanged, so unmarshalCodeChangePlan keeps reading them) plus the alert-playbook trial record.
type investigationAnalysisDoc struct {
	*codeChangePlan
	AlertPlaybook *alertPlaybookRecord `json:"alert_playbook,omitempty"`
}

// marshalInvestigationAnalysis stores both. Empty when neither is present, so a row without either keeps its
// existing empty value; a plan alone is stored exactly as before.
func marshalInvestigationAnalysis(plan *codeChangePlan, playbook *alertPlaybookRecord) string {
	if playbook == nil {
		return marshalCodeChangePlan(plan)
	}
	b, err := json.Marshal(investigationAnalysisDoc{codeChangePlan: plan, AlertPlaybook: playbook})
	if err != nil {
		return marshalCodeChangePlan(plan)
	}
	return string(b)
}
