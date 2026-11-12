package controllers

import (
	"errors"
	"net/http"
	"testing"

	"nudgebee/tickets-server/models"
	"nudgebee/tickets-server/services"
	ticketmgr "nudgebee/tickets-server/services/ticket"

	"github.com/gin-gonic/gin"

	"github.com/stretchr/testify/require"
)

func TestTicketBelongsTo(t *testing.T) {
	jiraOf := func(account string) services.TicketRecord {
		return services.TicketRecord{AccountID: account, Platform: "jira", ProjectKey: "OPS"}
	}
	githubOf := func(account, repo string) services.TicketRecord {
		return services.TicketRecord{AccountID: account, Platform: "github", ProjectKey: repo}
	}
	for _, tc := range []struct {
		name        string
		records     []services.TicketRecord // newest first
		projectKey  string
		wantOwned   bool
		wantProject string
	}{
		{"never recorded", nil, "", true, ""},
		{"recorded under the account", []services.TicketRecord{jiraOf(accountA)}, "", true, ""},
		{"recorded under another account", []services.TicketRecord{jiraOf(accountB)}, "", false, ""},
		{"recorded under both", []services.TicketRecord{jiraOf(accountA), jiraOf(accountB)}, "", false, ""},
		{"a project key does not change a jira ticket", []services.TicketRecord{jiraOf(accountB)}, "ZZZ", false, "ZZZ"},
		{"same issue number in another account's repo", []services.TicketRecord{githubOf(accountB, "org/b"), githubOf(accountA, "org/a")}, "org/a", true, "org/a"},
		{"naming another account's repo", []services.TicketRecord{githubOf(accountB, "org/b"), githubOf(accountA, "org/a")}, "org/b", false, "org/b"},
		{"naming another account's repo in other case", []services.TicketRecord{githubOf(accountB, "Org/B")}, "org/b/", false, "org/b/"},
		{"no repo named: the account's newest row names it", []services.TicketRecord{githubOf(accountB, "org/b"), githubOf(accountA, "org/a"), githubOf(accountA, "org/old")}, "", true, "org/a"},
		{"no repo named and none of the account's", []services.TicketRecord{githubOf(accountB, "org/b")}, "", false, ""},
		{"a gitlab project id may name any repo", []services.TicketRecord{{AccountID: accountB, Platform: "gitlab", ProjectKey: "group/b"}}, "4242", false, "4242"},
		{"another repo of an unrecorded issue", []services.TicketRecord{githubOf(accountB, "org/b")}, "org/c", true, "org/c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owned, project := ticketBelongsTo(tc.records, accountA, tc.projectKey)
			require.Equal(t, tc.wantOwned, owned)
			require.Equal(t, tc.wantProject, project)
		})
	}
}

// The hole was not custom-grant only: a built-in role on one account reached
// every other account's ticket by naming its own account.
func TestTicketRequestNeedsTheTicketsAccount(t *testing.T) {
	stubTicketRecords(t)
	for _, handler := range []struct {
		name string
		fn   func(*testing.T, string, caller) int
	}{
		{"get comments", func(t *testing.T, account string, c caller) int {
			stubAuthz(t, c)
			return call(t, GetTicketComments, ticketBody(account, ticketOfA), nil)
		}},
		{"get ticket", func(t *testing.T, account string, c caller) int {
			stubAuthz(t, c)
			return call(t, GetTicketByID, ticketBody(account, ticketOfA), nil)
		}},
	} {
		t.Run(handler.name, func(t *testing.T) {
			require.True(t, refused(handler.fn(t, accountB, caller{builtInRead: []string{accountB}})))
			require.False(t, refused(handler.fn(t, accountA, caller{builtInRead: []string{accountA}})))
		})
	}

	t.Run("a ticket never recorded is reached as before", func(t *testing.T) {
		stubAuthz(t, caller{builtInRead: []string{accountB}})
		require.False(t, refused(call(t, GetTicketComments, ticketBody(accountB, "EXTERNAL-7"), nil)))
	})

	t.Run("lookup failure refuses", func(t *testing.T) {
		stubAuthz(t, caller{builtInRead: []string{accountA}})
		records := ticketRecords
		ticketRecords = func(string, string, string, string) ([]services.TicketRecord, error) {
			return nil, errors.New("database unavailable")
		}
		t.Cleanup(func() { ticketRecords = records })
		require.Equal(t, http.StatusInternalServerError, call(t, GetTicketComments, ticketBody(accountA, ticketOfA), nil))
	})
}

// A tracker alias of a recorded ticket (a Jira issue's numeric id here) is
// bound like the ticket it names: the id is canonicalised before the lookup.
func TestTicketAliasIsBoundLikeItsTicket(t *testing.T) {
	stubTicketRecords(t)
	canonical := canonicalTicketID
	canonicalTicketID = func(_ *gin.Context, tk models.Ticket) (string, error) {
		switch tk.TicketID {
		case "10001":
			return ticketOfA, nil
		case "99999":
			return "", ticketmgr.ErrNotFound
		}
		return tk.TicketID, nil
	}
	t.Cleanup(func() { canonicalTicketID = canonical })

	stubAuthz(t, caller{builtInRead: []string{accountB}})
	require.True(t, refused(call(t, GetTicketComments, ticketBody(accountB, "10001"), nil)), "the alias of account A's ticket must be refused on B")

	stubAuthz(t, caller{builtInRead: []string{accountA}})
	require.False(t, refused(call(t, GetTicketComments, ticketBody(accountA, "10001"), nil)))

	require.Equal(t, http.StatusNotFound, call(t, GetTicketComments, ticketBody(accountA, "99999"), nil))

	canonicalTicketID = func(*gin.Context, models.Ticket) (string, error) { return "", errors.New("tracker unavailable") }
	require.Equal(t, http.StatusInternalServerError, call(t, GetTicketComments, ticketBody(accountA, "10001"), nil))
}
