package diagnostics

import "testing"

func TestVersionStatus(t *testing.T) {
	cases := []struct {
		version, minimum, want string
	}{
		{"0.1.27", "0.1.27", VersionOK},
		{"0.1.28", "0.1.27", VersionOK},
		{"0.1.26", "0.1.27", VersionBelowMinimum},
		{"0.1.27-rc-1", "0.1.27", VersionBelowMinimum},
		{"0.1.28-rc-1", "0.1.27", VersionOK},
		{"v0.1.4", "0.1.4", VersionOK},
		{"v0.1.3", "0.1.4", VersionBelowMinimum},
		{"v0.1.4-18-g86cf821", "0.1.4", VersionOK},
		{"v0.1.3-18-g86cf821", "0.1.4", VersionBelowMinimum},
		{"v0.1.4-18-g86cf821-dirty", "0.1.4", VersionOK},
		{"0.2.0", "0.1.99", VersionOK},
		{"0.1.10", "0.1.9", VersionOK},
		{"dev", "0.1.4", VersionUnknown},
		{"", "0.1.4", VersionNotReported},
		{"0.1.0", "", VersionNoMinimum},
		{"0.1.0", "latest", VersionNoMinimum},
	}
	for _, c := range cases {
		if got := VersionStatus(c.version, c.minimum); got != c.want {
			t.Errorf("VersionStatus(%q, %q) = %q, want %q", c.version, c.minimum, got, c.want)
		}
	}
}

func TestParseMinimumVersions(t *testing.T) {
	got := ParseMinimumVersions(" k8s=0.1.27 , proxy = v0.1.4,broken,=1.0.0,node=")
	if len(got) != 2 || got["k8s"] != "0.1.27" || got["proxy"] != "v0.1.4" {
		t.Fatalf("unexpected map: %v", got)
	}
}
