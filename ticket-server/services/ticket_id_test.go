package services

import (
	"net/http/httptest"
	"testing"

	"nudgebee/tickets-server/models"
	ticketmgr "nudgebee/tickets-server/services/ticket"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSyntacticTicketID(t *testing.T) {
	for _, tc := range []struct {
		tool, id, want string
		resolve        bool
	}{
		{"github", "12", "12", false},
		{"github", "012", "12", false},
		{"GitHub", "+12", "12", false},
		{"gitlab", "0007", "7", false},
		{"freshdesk", "00042", "42", false},
		{"jira", "OPS-12", "OPS-12", false},
		{"jira", "ops-012", "OPS-12", false},
		{"jira", "10012", "10012", true},
		{"servicenow", "INC0010001", "INC0010001", false},
		{"servicenow", "9d385017c611228701d22104cc95c371", "9d385017c611228701d22104cc95c371", true},
		{"pagerduty", "Q1ABC23", "Q1ABC23", false},
		{"pagerduty", "1234", "1234", true},
		{"PagerDuty", "01234", "01234", true},
		{"zenduty", "42", "42", true},
		{"zenduty", "8a0c2f1e-6b3d-4e8f-9a1b-2c3d4e5f6a7b", "8a0c2f1e-6b3d-4e8f-9a1b-2c3d4e5f6a7b", false},
	} {
		got, resolve := syntacticTicketID(tc.tool, tc.id)
		require.Equal(t, tc.want, got, "%s %q", tc.tool, tc.id)
		require.Equal(t, tc.resolve, resolve, "%s %q", tc.tool, tc.id)
	}
}

// An id that is not shaped like any alias is returned without a database or
// tracker lookup.
func TestCanonicalTicketIDLeavesOtherIDsAlone(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	got, err := CanonicalTicketID(ctx, models.Ticket{TicketID: " OPS-12 ", IntegrationID: "no-database-needed"})
	require.NoError(t, err)
	require.Equal(t, "OPS-12", got)
}

type getOnlyManager struct {
	ticketmgr.TicketManager
	asked  string
	ticket *models.Ticket
}

func (m *getOnlyManager) Get(_ *gin.Context, _ models.TicketConfigurations, id string) (*models.Ticket, error) {
	m.asked = id
	return m.ticket, nil
}

func TestResolveTicketIDAsksTheTracker(t *testing.T) {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	jira := &getOnlyManager{ticket: &models.Ticket{TicketID: "OPS-12"}}
	got, err := resolveTicketID(ctx, jira, models.TicketConfigurations{Tool: "jira"}, "10012")
	require.NoError(t, err)
	require.Equal(t, "OPS-12", got)
	require.Equal(t, "10012", jira.asked)

	snow := &getOnlyManager{ticket: &models.Ticket{TicketID: "INC0010001"}}
	got, err = resolveTicketID(ctx, snow, models.TicketConfigurations{Tool: "servicenow"}, "9d385017c611228701d22104cc95c371")
	require.NoError(t, err)
	require.Equal(t, "INC0010001", got)

	// A PagerDuty incident number names the incident recorded under its API id.
	pd := &getOnlyManager{ticket: &models.Ticket{TicketID: "Q1ABCDE"}}
	got, err = resolveTicketID(ctx, pd, models.TicketConfigurations{Tool: "pagerduty"}, "1234")
	require.NoError(t, err)
	require.Equal(t, "Q1ABCDE", got)
	require.Equal(t, "1234", pd.asked)

	_, err = resolveTicketID(ctx, &getOnlyManager{}, models.TicketConfigurations{Tool: "jira"}, "10012")
	require.ErrorIs(t, err, ticketmgr.ErrNotFound)
}
