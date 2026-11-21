package controllers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"nudgebee/tickets-server/common"
	"nudgebee/tickets-server/services"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	tenantID  = "tenant-1"
	userID    = "user-1"
	accountA  = "account-A"
	accountB  = "account-B"
	ticketOfA = "OPS-1" // recorded under account A
)

// grant is a custom-role grant bound to one account.
type grant struct{ account, module, class string }

// caller is what api-server's validate_access knows about the user: custom
// grants, and the accounts a built-in role lets them read.
type caller struct {
	grants      []grant
	builtInRead []string
}

// allows answers one validate_access item the way api-server tenant/authz.go
// hasRoleAccess does for a user in the tenant: a built-in role reads its
// accounts under any category; a custom grant answers for TICKETS only, Read
// on a Read or Write grant, create/update/delete on Write only.
func (c caller) allows(a common.AccessDetail) bool {
	if a.Permission == "read" && slices.Contains(c.builtInRead, a.Args.AccountID) {
		return true
	}
	if a.Category != "TICKETS" {
		return false
	}
	for _, g := range c.grants {
		if g.account != a.Args.AccountID || g.module != "tickets" {
			continue
		}
		switch a.Permission {
		case "read":
			if g.class == "Read" || g.class == "Write" {
				return true
			}
		case "create", "update", "delete":
			if g.class == "Write" {
				return true
			}
		}
	}
	return false
}

// stubAuthz points ticket-server at a validate_access answering for c, and
// returns every access item it was asked about. It counts the requests too:
// each check is one round trip to api-server.
func stubAuthz(t *testing.T, c caller) *[]common.AccessDetail {
	asked, _ := stubAuthzCounting(t, c)
	return asked
}

func stubAuthzCounting(t *testing.T, c caller) (*[]common.AccessDetail, *int) {
	t.Helper()
	asked := &[]common.AccessDetail{}
	requests := new(int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/authz/validate_access", r.URL.Path)
		var payload common.Payload
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		require.Equal(t, userID, payload.UserID)
		require.NotEmpty(t, payload.Access)
		*requests++
		answers := []map[string]bool{}
		for _, item := range payload.Access {
			require.Equal(t, tenantID, item.TenantID)
			*asked = append(*asked, item)
			answers = append(answers, map[string]bool{"allowed": c.allows(item)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access": answers})
	}))
	t.Cleanup(server.Close)
	endpoint := common.Config.ServiceEndpoint
	common.Config.ServiceEndpoint = server.URL
	t.Cleanup(func() { common.Config.ServiceEndpoint = endpoint })
	return asked, requests
}

// stubTicketRecords records ticketOfA under account A; every other ticket id
// was never recorded.
func stubTicketRecords(t *testing.T) {
	t.Helper()
	records := ticketRecords
	ticketRecords = func(tenant, integrationID, source, ticketID string) ([]services.TicketRecord, error) {
		if tenant == tenantID && ticketID == ticketOfA {
			return []services.TicketRecord{{AccountID: accountA, Platform: "jira"}}, nil
		}
		return nil, nil
	}
	t.Cleanup(func() { ticketRecords = records })
}

// call posts body to handler and returns the response status.
func call(t *testing.T, handler gin.HandlerFunc, body any, header map[string]string) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/", handler)
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code
}

func ticketBody(account, ticketID string) map[string]any {
	return map[string]any{
		"input": map[string]any{"object": map[string]any{
			"account_id": account, "integration_id": "integration-1", "source": "jira",
			"ticket_id": ticketID, "attachment_id": "att-1", "comment": "hi", "title": "t",
		}},
		"session_variables": map[string]any{"role": "user", "user_id": userID, "tenant_id": tenantID},
	}
}

// grantCase is one action a grant bound to an account reaches: handler serves
// it, class is its gateway key class (app/src/lib/actions.yaml), and
// permission is what ticket-server first asks validate_access for.
type grantCase struct {
	action      string
	handler     gin.HandlerFunc
	class       string
	permission  string
	ticketKeyed bool
}

// ticketGrantCases are the account_enforced ticket actions: each checks, with
// validate_access, every account it reads or writes.
var ticketGrantCases = []grantCase{
	{action: "tickets_create", handler: CreateTicketAction, class: "Write", permission: "create"},
}

// ticketBindingCases are the ticket-keyed actions. They refuse a ticket Nudgebee
// recorded under another account, but are not account_enforced: a ticket it
// never recorded, or one named by an alias the tracker resolves (a Jira numeric
// issue id), or an attachment id (fetched without its ticket), reaches any
// ticket of the tenant's tracker.
var ticketBindingCases = []grantCase{
	{action: "ticket_add_comment", handler: AddTicketComment, class: "Write", permission: "create", ticketKeyed: true},
	{action: "ticket_get_comments", handler: GetTicketComments, class: "Read", permission: "read", ticketKeyed: true},
	{action: "ticket_get_attachment", handler: GetTicketAttachment, class: "Read", permission: "read", ticketKeyed: true},
}

// refused is how ticket-server refuses an account: 401 before any work.
func refused(status int) bool { return status == http.StatusUnauthorized }

// accessCase is one caller asking for one account's ticket.
type accessCase struct {
	name     string
	caller   caller
	account  string
	admitted bool
}

func (tc grantCase) cases() []accessCase {
	cases := []accessCase{
		{"grant bound to the account", caller{grants: []grant{{accountA, "tickets", tc.class}}}, accountA, true},
		{"same grant bound to another account", caller{grants: []grant{{accountB, "tickets", tc.class}}}, accountA, false},
		{"no grant", caller{}, accountA, false},
		{"another module's grant on the account", caller{grants: []grant{{accountA, "events", "Write"}}}, accountA, false},
	}
	if tc.ticketKeyed {
		// The grant passes for the account it names; the ticket is not that account's.
		cases = append(cases, accessCase{"grant on another account naming it for this account's ticket", caller{grants: []grant{{accountB, "tickets", tc.class}}}, accountB, false})
	}
	if tc.class == "Write" {
		cases = append(cases, accessCase{"read grant on the account", caller{grants: []grant{{accountA, "tickets", "Read"}}}, accountA, false})
	}
	return cases
}

func TestTicketGrantCases(t *testing.T) { runGrantCases(t, ticketGrantCases) }

func TestTicketBindingCases(t *testing.T) { runGrantCases(t, ticketBindingCases) }

func runGrantCases(t *testing.T, table []grantCase) {
	stubTicketRecords(t)
	for _, tc := range table {
		t.Run(tc.action, func(t *testing.T) {
			for _, c := range tc.cases() {
				t.Run(c.name, func(t *testing.T) {
					asked := stubAuthz(t, c.caller)
					status := call(t, tc.handler, ticketBody(c.account, ticketOfA), nil)
					require.Equal(t, !c.admitted, refused(status), "status %d", status)
					require.NotEmpty(t, *asked)
					first := (*asked)[0]
					require.Equal(t, c.account, first.Args.AccountID)
					require.Equal(t, "TICKETS", first.Category)
					require.Equal(t, tc.permission, first.Permission)
				})
			}
		})
	}
}

// ticketAgnosticCases are the account_agnostic ticket actions: they return the
// tenant's tracker integration metadata (names, projects, create-form fields,
// transition statuses, field values; no secrets) and check no account.
var ticketAgnosticCases = []struct {
	action  string
	handler gin.HandlerFunc
	body    any
	header  map[string]string
}{
	{"tickets_get_create_meta", GetIssueCreationTemplate, map[string]any{
		"input":             map[string]any{"integration_id": "integration-1", "project_key": "OPS"},
		"session_variables": map[string]any{"user_id": userID, "tenant_id": tenantID},
	}, nil},
	{"tickets_get_transition_meta", GetTransitionMetadata, map[string]any{
		"input":             map[string]any{"integration_id": "integration-1", "project_key": "OPS"},
		"session_variables": map[string]any{"user_id": userID, "tenant_id": tenantID},
	}, nil},
	{"tickets_get_field_values", QueryIssueFieldDetails, map[string]any{
		"input":             map[string]any{"integration_id": "integration-1", "key": "assignee"},
		"session_variables": map[string]any{"user_id": userID, "tenant_id": tenantID},
	}, nil},
	{"tickets_list_configs", ListTicketConfigs, map[string]any{}, map[string]string{"x-tenant-id": tenantID, "x-user-id": userID}},
}

// A grant bound to some other account reaches each: nothing asks for an account.
func TestTicketAgnosticCases(t *testing.T) {
	for _, tc := range ticketAgnosticCases {
		t.Run(tc.action, func(t *testing.T) {
			asked := stubAuthz(t, caller{grants: []grant{{accountB, "tickets", "Read"}}})
			status := call(t, tc.handler, tc.body, tc.header)
			require.False(t, refused(status) || status == http.StatusForbidden, "status %d", status)
			require.Empty(t, *asked)
		})
	}
}
