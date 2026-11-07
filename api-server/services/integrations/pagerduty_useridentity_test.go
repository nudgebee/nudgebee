package integrations

import (
	"fmt"
	"testing"

	"github.com/PagerDuty/go-pagerduty"
	"nudgebee/services/integrations/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pagerDutyPages serves total users in pages the way PagerDuty does, answering
// with an error once offset+limit passes the 10,000-record limit, and records the
// offsets asked for.
func pagerDutyPages(total uint, offsets *[]uint) func(uint) (*pagerduty.ListUsersResponse, error) {
	return func(offset uint) (*pagerduty.ListUsersResponse, error) {
		*offsets = append(*offsets, offset)
		if offset+pagerDutyUserPageSize > pagerDutyMaxRecords {
			return nil, fmt.Errorf("HTTP response failed with status code 400: offset+limit exceeds %d", pagerDutyMaxRecords)
		}
		resp := &pagerduty.ListUsersResponse{}
		for i := offset; i < total && i < offset+pagerDutyUserPageSize; i++ {
			id := fmt.Sprintf("P%05d", i)
			resp.Users = append(resp.Users, pagerduty.User{APIObject: pagerduty.APIObject{ID: id}, Email: id + "@example.com", Name: id})
		}
		resp.More = offset+pagerDutyUserPageSize < total
		return resp, nil
	}
}

func TestListPagerDutyUsers_ReadsEveryPage(t *testing.T) {
	var offsets []uint
	users, err := listPagerDutyUsers(pagerDutyPages(250, &offsets))
	require.NoError(t, err)
	assert.Len(t, users, 250)
	assert.Equal(t, []uint{0, 100, 200}, offsets)
}

// With more than 10,000 users the request at offset 10,000 is refused by
// PagerDuty. It must not be sent: that error would fail the whole sync, where
// stopping first keeps the 10,000 users read and flags the list incomplete.
func TestListPagerDutyUsers_StopsAtPaginationLimit(t *testing.T) {
	var offsets []uint
	users, err := listPagerDutyUsers(pagerDutyPages(pagerDutyMaxRecords+500, &offsets))
	require.ErrorIs(t, err, core.ErrIncompleteUserList)
	assert.Len(t, users, pagerDutyMaxRecords)
	assert.Equal(t, uint(pagerDutyMaxRecords-pagerDutyUserPageSize), offsets[len(offsets)-1], "last request stays within the limit")
}

// Exactly 10,000 users fit in the limit: PagerDuty reports no more, so the list
// is complete.
func TestListPagerDutyUsers_ExactlyAtLimitIsComplete(t *testing.T) {
	var offsets []uint
	users, err := listPagerDutyUsers(pagerDutyPages(pagerDutyMaxRecords, &offsets))
	require.NoError(t, err)
	assert.Len(t, users, pagerDutyMaxRecords)
}
