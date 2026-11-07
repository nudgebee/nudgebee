package user

import (
	"context"
	"os"
	"testing"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/internal/testenv"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsRevoked(t *testing.T) {
	const user, jti, iat = "u1", "j1", int64(1000)
	cases := []struct {
		name  string
		found map[string]int64
		jti   string
		want  bool
	}{
		{"no rows", map[string]int64{}, jti, false},
		{"logout after the token was issued", map[string]int64{"user:u1": iat + 1}, "", true},
		{"login after the logout", map[string]int64{"user:u1": iat - 1}, "", false},
		{"logout in the same second as issue", map[string]int64{"user:u1": iat}, "", false},
		{"this jti revoked", map[string]int64{"jti:j1": 1}, jti, true},
		{"another user's logout", map[string]int64{"user:u2": iat + 1}, jti, false},
		{"jti row ignored for a pre-jti token", map[string]int64{"jti:j1": 1}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isRevoked(tc.found, AuthCheckSessionRequest{UserId: user, Jti: tc.jti, Iat: iat})
			assert.Equal(t, tc.want, got)
		})
	}
}

// Against the real table: a logout revokes older tokens, survives no cache at
// all, keeps the later revoked_at on repeat, and stops counting once expired.
func TestSessionRevocationRoundTrip(t *testing.T) {
	// The migrations-validate job sets REQUIRE_DB_TESTS against a migrated
	// Postgres; there a missing database or table is a failure, not a skip.
	required := os.Getenv("REQUIRE_DB_TESTS") == "true"
	var dbms *database.DatabaseManager
	if required {
		var err error
		dbms, err = database.GetDatabaseManager(database.Metastore)
		require.NoError(t, err, "REQUIRE_DB_TESTS is set but the metastore is unavailable")
	} else {
		dbms = testenv.RequireMetastore(t)
	}
	var exists bool
	require.NoError(t, dbms.Db.QueryRowContext(context.Background(),
		`SELECT to_regclass('public.session_revocations') IS NOT NULL`).Scan(&exists))
	if !exists {
		if required {
			t.Fatal("REQUIRE_DB_TESTS is set but public.session_revocations is not migrated")
		}
		t.Skip("skipping: public.session_revocations not migrated in this database")
	}

	userID := uuid.NewString()
	t.Cleanup(func() {
		_, _ = dbms.Db.Exec(`DELETE FROM public.session_revocations WHERE key = $1`, "user:"+userID)
	})
	now := time.Now().Unix()
	check := func(iat int64) bool {
		resp, err := CheckSession(nil, AuthCheckSessionRequest{UserId: userID, Iat: iat})
		require.NoError(t, err)
		return resp.Revoked
	}

	assert.False(t, check(now-10), "no logout yet")

	_, err := DeleteSession(nil, AuthDeleteSessionRequest{UserId: userID, ExpiresAt: now + 3600})
	require.NoError(t, err)
	assert.True(t, check(now-10), "token issued before the logout is revoked")
	assert.False(t, check(now+10), "a login after the logout is valid")

	// A later revoked_at is never replaced by an earlier one.
	_, err = dbms.Db.Exec(`UPDATE public.session_revocations SET revoked_at = $2 WHERE key = $1`, "user:"+userID, now+100)
	require.NoError(t, err)
	_, err = DeleteSession(nil, AuthDeleteSessionRequest{UserId: userID, ExpiresAt: now + 3600})
	require.NoError(t, err)
	assert.True(t, check(now+50), "the later revoked_at was kept")

	// Once expired, the row no longer revokes anything.
	_, err = dbms.Db.Exec(`UPDATE public.session_revocations SET expires_at = now() - interval '1 minute' WHERE key = $1`, "user:"+userID)
	require.NoError(t, err)
	assert.False(t, check(now-10), "an expired row is ignored")
}
