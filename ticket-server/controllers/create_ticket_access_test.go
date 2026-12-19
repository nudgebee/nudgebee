package controllers

import (
	"testing"

	"nudgebee/tickets-server/common"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Creating a ticket and commenting write to the tracker. Built-in read-only
// roles keep both (actions.yaml lists them); a custom grant needs tickets:Write
// on the account, not Read. Both checks go to api-server in one request.
func TestCreatingAndCommentingNeedWriteFromAGrant(t *testing.T) {
	stubTicketRecords(t)
	both := []common.AccessDetail{access("create", "TICKETS"), access("read", "ACCOUNTS")}
	for _, action := range []struct {
		name    string
		handler gin.HandlerFunc
	}{
		{"tickets_create", CreateTicketAction},
		{"ticket_add_comment", AddTicketComment},
	} {
		t.Run(action.name, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				caller   caller
				admitted bool
			}{
				{"read grant", caller{grants: []grant{{accountA, "tickets", "Read"}}}, false},
				{"built-in reader", caller{builtInRead: []string{accountA}}, true},
				{"write grant", caller{grants: []grant{{accountA, "tickets", "Write"}}}, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					asked, requests := stubAuthzCounting(t, tc.caller)
					require.Equal(t, !tc.admitted, refused(call(t, action.handler, ticketBody(accountA, ticketOfA), nil)))
					require.Equal(t, both, *asked)
					require.Equal(t, 1, *requests, "one validate_access round trip")
				})
			}
		})
	}
}

func access(permission, category string) common.AccessDetail {
	a := common.AccessDetail{TenantID: tenantID, Permission: permission, Category: category}
	a.Args.AccountID = accountA
	return a
}
