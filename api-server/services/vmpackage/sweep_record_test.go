package vmpackage

import (
	"database/sql"
	"log/slog"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testDS = DiscoveryDatasource{IntegrationID: "int-1", TenantID: "tenant-1", AccountID: "account-1"}

func expectSibling(mock sqlmock.Sqlmock, labels string) {
	mock.ExpectQuery("SELECT COALESCE\\(i.labels::text, ''\\)\\s+FROM integrations i").
		WithArgs("account-1", "local:lan:ssh").
		WillReturnRows(sqlmock.NewRows([]string{"labels"}).AddRow(labels))
}

func expectRecord(mock sqlmock.Sqlmock, ip, id string) {
	mock.ExpectQuery("SELECT id::text FROM cloud_resourses").
		WithArgs("vm-"+ip, "account-1", "tenant-1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO public.cloud_resourses").
		WithArgs(sqlmock.AnyArg(), "vm-"+ip, ip, "VM", "Active", "account-1", sqlmock.AnyArg(), "global", "", "tenant-1", "{}",
			`{"PrivateIpAddress":"`+ip+`","nb_source":"sweep"}`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT id::text FROM cloud_resourses").
		WithArgs("vm-"+ip, "account-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(id))
	mock.ExpectQuery("UPDATE cloud_resourses\\s+SET last_seen").
		WithArgs(id, "account-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"?column?"}).AddRow(true))
}

// Only hosts with the sibling's SSH port open, and not already matched to an
// existing resource, are filed — and they are marked as sweep-sourced.
func TestRecordSweptSSHHosts_FilesOnlyUnmatchedSSHHosts(t *testing.T) {
	mock := withMockDB(t)
	expectSibling(mock, `{"mode":"dynamic","port":22,"allowed_hosts":["10.0.1.0/24"]}`)
	expectRecord(mock, "10.0.1.5", "res-5")

	hosts := []SweepHost{
		{IP: "10.0.1.5", OpenPorts: []int{22}},
		{IP: "10.0.1.6", OpenPorts: []int{3389}},     // no SSH: printer/Windows box stays out
		{IP: "10.0.1.7", OpenPorts: []int{22, 5985}}, // matched below: already a resource
	}
	resolved := map[string]resolvedTarget{"10.0.1.7": {CloudResourceID: "existing", AccountID: "aws-1"}}

	n := recordSweptSSHHosts(slog.Default(), mockDBManager, testDS, "local:lan", hosts, resolved)
	assert.Equal(t, 1, n)
	require.NoError(t, mock.ExpectationsWereMet())
}

// Without an ssh-access sibling nothing can act on a swept host, so no rows
// are filed — existing sweep-only datasources keep today's behaviour.
func TestRecordSweptSSHHosts_NoSiblingFilesNothing(t *testing.T) {
	mock := withMockDB(t)
	mock.ExpectQuery("SELECT COALESCE\\(i.labels::text, ''\\)\\s+FROM integrations i").
		WithArgs("account-1", "local:lan:ssh").
		WillReturnError(sql.ErrNoRows)

	n := recordSweptSSHHosts(slog.Default(), mockDBManager, testDS, "local:lan", []SweepHost{{IP: "10.0.1.5", OpenPorts: []int{22}}}, nil)
	assert.Zero(t, n)
	require.NoError(t, mock.ExpectationsWereMet())
}

// The sibling's own port decides which hosts count as reachable.
func TestRecordSweptSSHHosts_UsesSiblingPort(t *testing.T) {
	mock := withMockDB(t)
	expectSibling(mock, `{"mode":"dynamic","port":2222}`)
	expectRecord(mock, "10.0.1.9", "res-9")

	hosts := []SweepHost{{IP: "10.0.1.8", OpenPorts: []int{22}}, {IP: "10.0.1.9", OpenPorts: []int{2222}}}
	n := recordSweptSSHHosts(slog.Default(), mockDBManager, testDS, "local:lan", hosts, nil)
	assert.Equal(t, 1, n)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A host the operator decommissioned is stamped but not counted as recorded.
func TestRecordSweptSSHHosts_SkipsDecommissioned(t *testing.T) {
	mock := withMockDB(t)
	expectSibling(mock, `{"port":22}`)
	mock.ExpectQuery("SELECT id::text FROM cloud_resourses").
		WithArgs("vm-10.0.1.5", "account-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("res-retired"))
	mock.ExpectQuery("UPDATE cloud_resourses\\s+SET last_seen").
		WithArgs("res-retired", "account-1", "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"?column?"}).AddRow(false))

	n := recordSweptSSHHosts(slog.Default(), mockDBManager, testDS, "local:lan", []SweepHost{{IP: "10.0.1.5", OpenPorts: []int{22}}}, nil)
	assert.Zero(t, n)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRecentlySwept(t *testing.T) {
	for _, recent := range []bool{true, false} {
		mock := withMockDB(t)
		mock.ExpectQuery("SELECT EXISTS \\(\\s+SELECT 1 FROM cloud_resourses").
			WithArgs("account-1", recentSweepWindow).
			WillReturnRows(sqlmock.NewRows([]string{"?column?"}).AddRow(recent))
		got, err := RecentlySwept(mockDBManager, "account-1")
		require.NoError(t, err)
		assert.Equal(t, recent, got)
		require.NoError(t, mock.ExpectationsWereMet())
	}
}
