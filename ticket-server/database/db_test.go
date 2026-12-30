package database

import (
	"errors"
	"testing"
)

func TestGetDatabaseManagerRetriesAfterFailure(t *testing.T) {
	prevConnect, prevManager := connect, dbManager
	t.Cleanup(func() { connect, dbManager = prevConnect, prevManager })
	dbManager = nil

	refused := errors.New("connection refused")
	want := &DatabaseManager{}
	calls := 0
	connect = func() (*DatabaseManager, error) {
		calls++
		if calls == 1 {
			return nil, refused
		}
		return want, nil
	}

	if _, err := GetDatabaseManager(); !errors.Is(err, refused) {
		t.Fatalf("first call: err = %v, want %v", err, refused)
	}
	for range 2 {
		got, err := GetDatabaseManager()
		if err != nil || got != want {
			t.Fatalf("after recovery: got %v, %v; want the new manager", got, err)
		}
	}
	if calls != 2 {
		t.Fatalf("connected %d times, want 2 (the success is reused)", calls)
	}
}

func TestWithConnectTimeout(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"postgres://u:p@h/db", "postgres://u:p@h/db?connect_timeout=10"},
		{"postgres://h/db?sslmode=disable", "postgres://h/db?sslmode=disable&connect_timeout=10"},
		{"host=h dbname=db", "host=h dbname=db connect_timeout=10"},
		{"postgres://h/db?connect_timeout=3", "postgres://h/db?connect_timeout=3"},
	} {
		if got := withConnectTimeout(tc.in); got != tc.want {
			t.Errorf("withConnectTimeout(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
