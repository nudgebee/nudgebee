package common

import "testing"

func TestNormalizeMachineID(t *testing.T) {
	const want = "ec23d959e56b1c8869567d385197e907"
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"etc machine-id with newline", "ec23d959e56b1c8869567d385197e907\n", want},
		{"dashed uuid from the node-agent", "ec23d959-e56b-1c88-6956-7d385197e907", want},
		{"upper case", "EC23D959-E56B-1C88-6956-7D385197E907", want},
		{"surrounding space", "  ec23d959e56b1c8869567d385197e907  ", want},
		{"empty", "", ""},
		{"ipv4", "172.31.19.215", ""},
		{"ip with port", "172.31.19.215:9100", ""},
		{"hostname", "ip-172-31-19-215.ec2.internal", ""},
		{"truncated", "ec23d959e56b1c88", ""},
		{"too long", "ec23d959e56b1c8869567d385197e90700", ""},
		{"non hex of the right length", "zc23d959e56b1c8869567d385197e907", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeMachineID(tc.in); got != tc.want {
				t.Fatalf("NormalizeMachineID(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
