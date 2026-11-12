package services

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"nudgebee/tickets-server/database"
	"nudgebee/tickets-server/models"
	ticketmgr "nudgebee/tickets-server/services/ticket"

	"github.com/gin-gonic/gin"
)

var (
	jiraKeyPattern    = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_]*)-(\d+)$`)
	serviceNowSysID   = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	decimalTicketID   = regexp.MustCompile(`^\+?\d+$`)
	leadingZeroJiraNo = regexp.MustCompile(`-0\d`)
)

// CanonicalTicketID returns the id a ticket is recorded under, so the account
// binding compares like with like. Trackers accept aliases of one ticket: a
// Jira issue's numeric id for its key, a ServiceNow incident's sys_id for its
// number, a PagerDuty or ZenDuty incident's number for its id, and issue
// numbers with leading zeros (GitHub, GitLab, Freshdesk). An alias would
// otherwise find no record and pass as a ticket never recorded.
// Only an id shaped like an alias costs a lookup; any other id is returned
// trimmed (the record lookup ignores case). Not covered: a Jira issue moved
// after it was recorded answers to its new key, which matches no record —
// closing that needs the issue's immutable id recorded at creation.
func CanonicalTicketID(ctx *gin.Context, t models.Ticket) (string, error) {
	id := strings.TrimSpace(t.TicketID)
	if !decimalTicketID.MatchString(id) && !serviceNowSysID.MatchString(id) && !leadingZeroJiraNo.MatchString(id) {
		return id, nil
	}
	tool, err := ticketTool(t)
	if err != nil {
		return "", err
	}
	canonical, resolve := syntacticTicketID(tool, id)
	if !resolve {
		return canonical, nil
	}
	config, err := ticketConfiguration(t)
	if err != nil {
		return "", err
	}
	manager, ok := ticketmgr.GetTicketManager(config.Tool)
	if !ok {
		return "", fmt.Errorf("unsupported platform %s", config.Tool)
	}
	return resolveTicketID(ctx, manager, config, id)
}

// syntacticTicketID canonicalises id for tool, or reports that only the tracker
// can name the ticket the alias points at.
func syntacticTicketID(tool, id string) (canonical string, resolve bool) {
	switch strings.ToLower(tool) {
	case "github", "gitlab", "freshdesk":
		if n, err := strconv.ParseUint(strings.TrimPrefix(id, "+"), 10, 64); err == nil && decimalTicketID.MatchString(id) {
			return strconv.FormatUint(n, 10), false
		}
	case "jira":
		if decimalTicketID.MatchString(id) {
			return id, true
		}
		if m := jiraKeyPattern.FindStringSubmatch(id); m != nil {
			if n, err := strconv.ParseUint(m[2], 10, 64); err == nil {
				return strings.ToUpper(m[1]) + "-" + strconv.FormatUint(n, 10), false
			}
		}
	case "servicenow":
		if serviceNowSysID.MatchString(id) {
			return id, true
		}
	case "pagerduty", "zenduty":
		// Recorded under the incident's id; its number reaches the same incident
		// (resolveIncidentAPIID, ZenDuty's /incidents/<number>/).
		if decimalTicketID.MatchString(id) {
			return id, true
		}
	}
	return id, false
}

// resolveTicketID asks the tracker which ticket an alias names: its Get returns
// the id the ticket is recorded under (a Jira key, a ServiceNow number, a
// PagerDuty or ZenDuty incident id).
func resolveTicketID(ctx *gin.Context, manager ticketmgr.TicketManager, config models.TicketConfigurations, id string) (string, error) {
	got, err := manager.Get(ctx, config, id)
	if err != nil {
		return "", err
	}
	if got == nil || strings.TrimSpace(got.TicketID) == "" {
		return "", ticketmgr.ErrNotFound
	}
	canonical, _ := syntacticTicketID(config.Tool, strings.TrimSpace(got.TicketID))
	return canonical, nil
}

// ticketTool is the tracker a request reaches: its integration's type, or the
// source it names when it names no integration (the paths that then pick the
// tenant's integration of that type).
func ticketTool(t models.Ticket) (string, error) {
	if t.IntegrationID == "" {
		return t.Source, nil
	}
	dbManager, err := database.GetDatabaseManager()
	if err != nil {
		return "", fmt.Errorf("database unavailable: %w", err)
	}
	var tool string
	err = dbManager.Get(&tool, `SELECT type FROM integrations WHERE id::text = $1 AND tenant_id::text = $2`, t.IntegrationID, t.Tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ticketmgr.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("integration %s of tenant %s: %w", t.IntegrationID, t.Tenant, err)
	}
	return tool, nil
}

func ticketConfiguration(t models.Ticket) (models.TicketConfigurations, error) {
	if t.IntegrationID != "" {
		return fetchToolConfigurationForTenant(t.IntegrationID, t.Tenant)
	}
	return fetchToolConfigurationByTenantIdAndTool(t.Tenant, t.Source)
}
