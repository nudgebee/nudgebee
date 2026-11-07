package database

import "testing"

func TestWithFallbackAppName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"postgres://u:p@h:5432/db", "postgres://u:p@h:5432/db?fallback_application_name=ticket-server"},
		{"postgresql://u:p@h/db?sslmode=disable", "postgresql://u:p@h/db?sslmode=disable&fallback_application_name=ticket-server"},
		{"host=h dbname=db", "host=h dbname=db fallback_application_name=ticket-server"},
		// Left alone when the DSN already names a fallback; an application_name
		// in the DSN (or PGAPPNAME) wins over the fallback in the driver.
		{"postgres://h/db?fallback_application_name=x", "postgres://h/db?fallback_application_name=x"},
	} {
		if got := withFallbackAppName(tc.in, "ticket-server"); got != tc.want {
			t.Errorf("withFallbackAppName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
