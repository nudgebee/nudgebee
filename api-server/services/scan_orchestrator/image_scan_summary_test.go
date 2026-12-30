package scan_orchestrator

import (
	"errors"
	"fmt"
	"testing"
)

// isImagePullFailure classifies a RunScan error as an image-pull failure so the
// scan is recorded unscannable (long back-off) instead of failed (daily retry).
// The marker string is a cross-repo contract with the agent's failure_reason.
func TestIsImagePullFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil error", nil, false},
		{
			"agent image-pull reason",
			// Mirrors the wrapped shape from service.go RunScan:
			// "job <name> ended in Failed: <failure_reason>".
			fmt.Errorf("scan_orchestrator: job trivy-image-scan-abcd1234 ended in Failed: %s",
				`image pull failed for container "scanner": Back-off pulling image "registry.dev.example.com/app:tag"`),
			true,
		},
		{
			"casing variation still classified",
			errors.New(`scan_orchestrator: job x ended in Failed: IMAGE PULL FAILED for container "scanner"`),
			true,
		},
		{"generic scan failure", errors.New("scan_orchestrator: job x ended in Failed: container exited 1"), false},
		{"deadline (older agent)", errors.New("wait: scan_orchestrator: deadline 15m0s exceeded for job x"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isImagePullFailure(tc.err); got != tc.want {
				t.Errorf("isImagePullFailure(%v) = %v; want %v", tc.err, got, tc.want)
			}
		})
	}
}

// pullErr wraps an agent failure_reason the way RunScan reports it.
func pullErr(reason string) error {
	return fmt.Errorf("scan_orchestrator: job trivy-image-scan-abcd1234 ended in Failed: image pull failed for container \"scanner\": %s", reason)
}

// The messages are the kubelet/containerd shapes seen on real scan pods, with the
// registry renamed. The status sits at the very end, past the summary row's
// 500-character cap once the long image reference is repeated, so the
// classification must run on the full error.
func TestClassifyPullFailure(t *testing.T) {
	img := "registry.example.com/team-app:2026-11-16T09-31-25_0956fb3524989ba396f6002b7ef2cb43b6d62b13"
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"forbidden HEAD", pullErr(`failed to pull and unpack image "` + img + `": failed to resolve reference "` + img + `": unexpected status from HEAD request to https://registry.example.com/v2/team-app/manifests/2026-11-16T09-31-25_0956fb3524989ba396f6002b7ef2cb43b6d62b13: 403 Forbidden`), pullFailureAuth},
		{"unauthorized", pullErr(`failed to pull and unpack image "` + img + `": failed to resolve reference "` + img + `": pulling from host registry.example.com failed with status code [manifests 1.0]: 401 Unauthorized`), pullFailureAuth},
		{"docker hub private", pullErr(`failed to pull and unpack image "docker.io/acme/private:1": failed to resolve reference "docker.io/acme/private:1": pull access denied, repository does not exist or may require authorization`), pullFailureAuth},
		{"missing tag", pullErr(`failed to pull and unpack image "` + img + `": failed to resolve reference "` + img + `": ` + img + `: not found`), pullFailureNotFound},
		{"manifest unknown", pullErr(`rpc error: code = NotFound desc = failed to pull and unpack image "ghcr.io/acme/app:2": manifest unknown`), pullFailureNotFound},
		{"bare back-off", pullErr(`Back-off pulling image "` + img + `"`), pullFailureUnknown},
		{"nil", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyPullFailure(tc.err); got != tc.want {
				t.Errorf("classifyPullFailure() = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestPullFailureBlocksRegistry(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"auth", pullErr("unexpected status from HEAD request to https://registry.example.com/v2/a/manifests/1: 403 Forbidden"), true},
		{"unknown counts", pullErr(`Back-off pulling image "registry.example.com/a:1"`), true},
		{"missing tag is per image", pullErr(`registry.example.com/a:1: not found`), false},
		{"not a pull failure", errors.New("scan_orchestrator: job x ended in Failed: Job has reached the specified backoff limit"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PullFailureBlocksRegistry(tc.err); got != tc.want {
				t.Errorf("PullFailureBlocksRegistry() = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestImageCredentialKey(t *testing.T) {
	cases := []struct{ image, ns, want string }{
		// Single-level private registry: the host alone, not the repository.
		{"registry.example.com/team-app:2026-11-16T09-31-25_abc", "apps", "registry.example.com@apps"},
		{"registry.example.com/other-app@sha256:0123", "apps", "registry.example.com@apps"},
		// Shared registries: access differs per org.
		{"ghcr.io/acme/app:1.2", "apps", "ghcr.io/acme@apps"},
		{"ghcr.io/other/app:1.2", "apps", "ghcr.io/other@apps"},
		{"123456789012.dkr.ecr.us-east-1.amazonaws.com/team/svc:1", "ns", "123456789012.dkr.ecr.us-east-1.amazonaws.com/team@ns"},
		// Docker Hub short names normalise to docker.io; official images to library.
		{"nginx:1.27", "web", "docker.io/library@web"},
		{"postgres", "db", "docker.io/library@db"},
		{"acme/tool:3", "ci", "docker.io/acme@ci"},
		{"index.docker.io/acme/tool:3", "ci", "docker.io/acme@ci"},
		// host:port keeps its port; the tag is only stripped from the last segment.
		{"localhost:5000/app:dev", "x", "localhost:5000@x"},
		{"Registry.Example.com:8443/team/app:1", "x", "registry.example.com:8443/team@x"},
		// Same image from another namespace is another key (copied pull secrets
		// come from the source pod's namespace).
		{"registry.example.com/team-app:1", "other", "registry.example.com@other"},
	}
	for _, tc := range cases {
		if got := ImageCredentialKey(tc.image, tc.ns); got != tc.want {
			t.Errorf("ImageCredentialKey(%q, %q) = %q; want %q", tc.image, tc.ns, got, tc.want)
		}
	}
}
