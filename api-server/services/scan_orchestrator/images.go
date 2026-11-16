package scan_orchestrator

import "os"

// Scanner images. The chart (deploy/kubernetes/services-server/values.yaml +
// the umbrella nudgebee chart) is the source of truth — set <SCANNER>_IMAGE
// env vars there to bump. Defaults below match the base chart so local/dev
// runs without env pull the same digest production uses.
//
// trivy and kube-bench are patched mirrors of the upstream Aqua images (upstream
// + an apk upgrade layer, deploy/kubernetes/nudgebee-mirrors/, rebuilt weekly
// by .github/workflows/infra-mirrors-image.yaml) under ghcr.io/nudgebee so
// installs pull from one registry and OS packages stay patched; popeye is our
// fork. Nova is published by nova/.github/workflows/build-image.yaml (date_sha
// tag on every main build, v* on releases), and release.yaml auto-bumps the
// Nova and Popeye tags from GHCR at package time.
//
// Only Job-based scanners belong here. certificate_scanner and
// k8s_version_upgrade run in-process against the agent's get_resource
// primitive (runcert.go / runk8sversion.go) and pull no image — they had
// CERT_SCANNER_IMAGE / K8S_VERSION_UPGRADE_IMAGE pins that nothing ever read.
//
// Every tag below is resolved against its registry by
// .github/workflows/scanner-images-verify.yaml, so a pin that 404s fails CI
// instead of surfacing as an ImagePullBackOff at scan time.
const (
	defaultTrivyImage     = "ghcr.io/nudgebee/trivy:0.76.1-nb2"
	defaultPopeyeImage    = "ghcr.io/nudgebee/popeye:v0.11.1-nudgebee.3"
	defaultKubeBenchImage = "ghcr.io/nudgebee/kube-bench:v0.16.0-nb2"
	defaultNovaImage      = "ghcr.io/nudgebee/nova:2026-12-14T05-41-35_ea3dbd7f7dd96d6e583d7d4c755c9f13bdffaedf"
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func TrivyImage() string     { return envOr("TRIVY_IMAGE", defaultTrivyImage) }
func PopeyeImage() string    { return envOr("POPEYE_IMAGE", defaultPopeyeImage) }
func KubeBenchImage() string { return envOr("KUBE_BENCH_IMAGE", defaultKubeBenchImage) }
func NovaImage() string      { return envOr("NOVA_IMAGE", defaultNovaImage) }

// defaultTrivyDBRepository is our copy of ghcr.io/aquasecurity/trivy-db,
// refreshed every 6 hours and pullable without credentials. Scans use it
// instead of Trivy's public default (mirror.gcr.io, then ghcr.io) so they do
// not depend on upstream availability or rate limits. Matches the chart's
// TRIVY_DB_REPOSITORY, which the registry overlay moves for air-gapped installs.
const defaultTrivyDBRepository = "registry.nudgebee.com/trivy-db:latest"

// TrivyDBRepository is the OCI repository image scans download the Trivy
// vulnerability DB from.
func TrivyDBRepository() string { return envOr("TRIVY_DB_REPOSITORY", defaultTrivyDBRepository) }

// TrivyDBRepositoryInsecure skips TLS verification for that download. The scan
// runs inside the target image, so trivy trusts only that image's CA bundle,
// which never holds a corporate CA. Only "true" turns it on.
func TrivyDBRepositoryInsecure() bool { return os.Getenv("TRIVY_DB_REPOSITORY_INSECURE") == "true" }
