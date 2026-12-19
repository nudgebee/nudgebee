package opencostengine

import "testing"

func TestGetNudgebeeDbMaxConnections(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want int
	}{
		{"", defaultDbMaxConnections},
		{"25", 25},
		{" 7 ", 7},
		{"0", defaultDbMaxConnections},
		{"-3", defaultDbMaxConnections},
		{"many", defaultDbMaxConnections},
	} {
		t.Setenv("NUDGEBEE_DB_MAX_CONNECTIONS", tc.env)
		if got := GetNudgebeeDbMaxConnections(); got != tc.want {
			t.Errorf("NUDGEBEE_DB_MAX_CONNECTIONS=%q: got %d, want %d", tc.env, got, tc.want)
		}
	}
}

// The pool used to have no cap at all.
func TestNewDBCapsThePool(t *testing.T) {
	t.Setenv("NUDGEBEE_DB_MAX_CONNECTIONS", "4")
	db, err := NewDB("postgres://u:p@127.0.0.1:1/x?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck
	if got := db.Connection().Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("MaxOpenConnections = %d, want 4", got)
	}
}
