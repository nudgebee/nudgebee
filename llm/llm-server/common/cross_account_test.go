package common

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMayCross(t *testing.T) {
	restoreTenant := StubAccountTenant(func(string) (string, error) { return "", errors.New("tenant must not be resolved") })
	defer restoreTenant()

	reads := 0
	restore := StubCrossAccountReader(func(string) (bool, error) { reads++; return false, nil })
	ok, err := MayCross("tenant-same", "acct-1", "acct-1")
	require.NoError(t, err)
	assert.True(t, ok, "same account")
	assert.Zero(t, reads, "same account: the flag is not read")
	restore()

	restore = StubCrossAccountReader(func(string) (bool, error) { return true, nil })
	ok, err = MayCross("tenant-on", "acct-1", "acct-2")
	require.NoError(t, err)
	assert.True(t, ok, "flag on: another account is allowed")
	assert.NoError(t, CheckCrossAccount("tenant-on", "acct-1", "acct-2"))
	restore()

	restore = StubCrossAccountReader(func(string) (bool, error) { return false, nil })
	ok, err = MayCross("tenant-off", "acct-1", "acct-2")
	require.NoError(t, err)
	assert.False(t, ok, "flag off: another account is refused")
	assert.ErrorIs(t, CheckCrossAccount("tenant-off", "acct-1", "acct-2"), ErrCrossAccountDisabled)
	restore()

	restore = StubCrossAccountReader(func(string) (bool, error) { return false, errors.New("db down") })
	defer restore()
	ok, err = MayCross("tenant-unreadable", "acct-1", "acct-2")
	assert.Error(t, err)
	assert.False(t, ok, "unreadable with nothing cached: refused")
}
