package vmpackage

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordMachineID_WritesNormalizedIDIntoMeta(t *testing.T) {
	mock := withMockDB(t)
	mock.ExpectExec("UPDATE cloud_resourses").
		WithArgs("machine_id", "ec2403e319a2f3f0ae53a05e3daf084b", "resource-1", "account-1", "tenant-1").
		WillReturnResult(sqlmock.NewResult(0, 1))

	found, err := recordMachineID("tenant-1", "account-1", "resource-1",
		map[string]string{"machine-id": "EC2403E3-19A2-F3F0-AE53-A05E3DAF084B\n"})

	require.NoError(t, err)
	assert.True(t, found)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRecordMachineID_MergesOneKeyAndSkipsUnchanged(t *testing.T) {
	mock := withMockDB(t)
	// The statement must merge into meta (never replace it) and be a no-op when
	// the stored value already matches; both are properties of the SQL itself.
	mock.ExpectExec(`meta = COALESCE\(meta, '\{\}'::jsonb\) \|\| jsonb_build_object.*IS DISTINCT FROM`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	found, err := recordMachineID("tenant-1", "account-1", "resource-1",
		map[string]string{"machine-id": "ec2403e319a2f3f0ae53a05e3daf084b"})

	require.NoError(t, err)
	assert.True(t, found)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRecordMachineID_NoUsableIDTouchesNothing(t *testing.T) {
	for name, collectors := range map[string]map[string]string{
		"collector absent (older content pack)": {"os-release": "ID=ubuntu"},
		"empty value":                           {"machine-id": "\n"},
		"not a machine id":                      {"machine-id": "172.31.0.11"},
		"nil collectors":                        nil,
	} {
		t.Run(name, func(t *testing.T) {
			mock := withMockDB(t) // no expectations: any statement fails the test
			found, err := recordMachineID("tenant-1", "account-1", "resource-1", collectors)
			require.NoError(t, err)
			assert.False(t, found)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestRecordMachineID_DBErrorIsReturned(t *testing.T) {
	mock := withMockDB(t)
	mock.ExpectExec("UPDATE cloud_resourses").WillReturnError(errors.New("connection reset by peer"))

	found, err := recordMachineID("tenant-1", "account-1", "resource-1",
		map[string]string{"machine-id": "ec2403e319a2f3f0ae53a05e3daf084b"})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "connection reset by peer")
	assert.True(t, found)
}
