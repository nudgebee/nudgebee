package scan_orchestrator

import (
	"slices"
	"strings"
	"testing"
)

// The image_scanner must build a filesystem-scan spec, NOT a `trivy image`
// registry pull — that's what lets it scan private-registry images without
// credentials (it reuses the node-local image). Lock the shape.
func TestBuildImageScanSpec_FsScanShape(t *testing.T) {
	spec := buildImageScanSpec(ScanAccount{
		AccountID:       "acc",
		TenantID:        "ten",
		TargetImage:     "registry.private.example.com/nudgebee-app:v1",
		TargetNode:      "gke-node-abc",
		TargetNamespace: "app",
		TargetPodName:   "web-1",
	}, nil)

	// The agent is pointed at the workload pod so it can source the pull secret.
	if spec.ImagePullSecretsFrom == nil ||
		spec.ImagePullSecretsFrom.Namespace != "app" || spec.ImagePullSecretsFrom.Name != "web-1" {
		t.Errorf("ImagePullSecretsFrom = %+v; want {app, web-1}", spec.ImagePullSecretsFrom)
	}

	// Main container is the target image itself, reused from the node.
	if spec.Image != "registry.private.example.com/nudgebee-app:v1" {
		t.Errorf("Image = %q; want the target image as the main container", spec.Image)
	}
	// IfNotPresent, not Never — the node-local copy is often gone by scan time,
	// and the fallback pull is credentialed via ImagePullSecretsFrom above, so
	// Never would make those images permanently unscannable.
	if spec.ImagePullPolicy != "IfNotPresent" {
		t.Errorf("ImagePullPolicy = %q; want IfNotPresent", spec.ImagePullPolicy)
	}
	if spec.NodeName != "gke-node-abc" {
		t.Errorf("NodeName = %q; want the image's node (pin to reuse node-local image)", spec.NodeName)
	}
	if spec.RunAsUser == nil || *spec.RunAsUser != 0 {
		t.Errorf("RunAsUser = %v; want 0 (root, to read the whole rootfs)", spec.RunAsUser)
	}

	// trivy is run directly (no `sh -c`) so it works on distroless target images.
	if len(spec.Command) != 1 || !strings.HasSuffix(spec.Command[0], "/trivy") {
		t.Errorf("Command = %v; want the staged trivy binary run directly (no shell)", spec.Command)
	}
	// The trivy subcommand must be `rootfs` (analyses compiled binaries such as
	// Go; `fs` skips them), never `image` (which would pull from the registry).
	cmd := strings.Join(spec.Command, " ") + " " + strings.Join(spec.Args, " ")
	if len(spec.Args) == 0 || spec.Args[0] != "rootfs" {
		t.Errorf("Command/Args = %q; want a `trivy rootfs` scan", cmd)
	}
	if strings.Contains(cmd, "trivy image") || (len(spec.Args) > 0 && spec.Args[0] == "image") {
		t.Errorf("Command/Args = %q; must not pull from the registry via `trivy image`", cmd)
	}

	// The scan must be scoped to `--scanners vuln`. The default scanner set adds
	// secret + misconfig scanning; the secret scanner reads every file's content,
	// which OOMs / times out on large images (the image_scanner backoff-limit bug)
	// and leaks the runtime serviceaccount token into recommendation rows.
	if !argPairPresent(spec.Args, "--scanners", "vuln") {
		t.Errorf("Args = %v; want `--scanners vuln` to avoid the heavy secret/misconfig scanners", spec.Args)
	}
	// Keep trivy inside the image rootfs: the two scan emptyDirs and the kernel /
	// runtime pseudo-filesystems must be skipped.
	for _, dir := range []string{imageScanVolumePath, "/tmp", "/proc", "/sys", "/dev", "/run"} {
		if !argPairPresent(spec.Args, "--skip-dirs", dir) {
			t.Errorf("Args = %v; want `--skip-dirs %s`", spec.Args, dir)
		}
	}

	// JAR/WAR/EAR files are scanned against the staged empty Java DB (#44404),
	// so none may be skipped, and trivy must never download the upstream one.
	for i := 0; i+1 < len(spec.Args); i++ {
		if spec.Args[i] == "--skip-files" {
			t.Errorf("Args skip files %q; Java archives must be scanned", spec.Args[i+1])
		}
	}
	if !slices.Contains(spec.Args, "--skip-java-db-update") {
		t.Errorf("Args = %v; want --skip-java-db-update (the ~1 GB Java DB must not be downloaded)", spec.Args)
	}

	// Init container stages the trivy binary into the shared volume.
	if len(spec.InitContainers) != 1 {
		t.Fatalf("InitContainers = %d; want 1 (stage trivy binary)", len(spec.InitContainers))
	}
	if spec.InitContainers[0]["image"] != TrivyImage() {
		t.Errorf("init container image = %v; want the trivy scanner image", spec.InitContainers[0]["image"])
	}
	// It also stages the empty Java DB into trivy's cache dir on the shared /tmp,
	// best effort, while a failed binary copy still fails the init container.
	initCmd, _ := spec.InitContainers[0]["command"].([]string)
	if len(initCmd) != 3 || initCmd[0] != "sh" || initCmd[1] != "-c" {
		t.Fatalf("init command = %v; want sh -c <script>", initCmd)
	}
	if !strings.Contains(initCmd[2], "cp -r /opt/nudgebee/java-db/. /tmp/trivy-cache/java-db/") {
		t.Errorf("init script = %q; want it to stage the Java DB into /tmp/trivy-cache", initCmd[2])
	}
	if !argPairPresent(spec.Args, "--cache-dir", "/tmp/trivy-cache") {
		t.Errorf("Args = %v; want --cache-dir /tmp/trivy-cache, where the Java DB is staged", spec.Args)
	}
	initMounts, _ := spec.InitContainers[0]["volumeMounts"].([]map[string]any)
	if !slices.ContainsFunc(initMounts, func(m map[string]any) bool { return m["name"] == "tmp-volume" && m["mountPath"] == "/tmp" }) {
		t.Errorf("init volumeMounts = %v; want tmp-volume at /tmp", initMounts)
	}
	// Two emptyDirs: the shared binary volume and a writable /tmp for trivy's cache.
	if len(spec.Volumes) != 2 || len(spec.VolumeMounts) != 2 {
		t.Errorf("want shared binary + /tmp emptyDir volumes; got %d volumes, %d mounts",
			len(spec.Volumes), len(spec.VolumeMounts))
	}
}

// argPairPresent reports whether args contains flag immediately followed by
// value (e.g. "--scanners" "vuln"), the shape trivy's repeatable flags take.
func argPairPresent(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

// Missing image must surface a visible placeholder rather than scanning "/".
func TestBuildImageScanSpec_MissingImagePlaceholder(t *testing.T) {
	spec := buildImageScanSpec(ScanAccount{AccountID: "acc", TenantID: "ten"}, nil)
	if spec.Image != "{{IMAGE}}" {
		t.Errorf("Image = %q; want the {{IMAGE}} placeholder when TargetImage is empty", spec.Image)
	}
}

// The init container (the trivy image, with a current CA bundle) downloads the
// Trivy DB from our mirror by default, or from an air-gapped install's copy of
// it. The scan itself runs inside the target image and must never fetch the DB:
// that would use the target image's CA bundle, which old and minimal images lack.
func TestBuildImageScanSpec_TrivyDBDownload(t *testing.T) {
	account := ScanAccount{AccountID: "acc", TenantID: "ten", TargetImage: "app:v1"}
	initEnv := func(spec JobSpec) map[string]string {
		out := map[string]string{}
		env, _ := spec.InitContainers[0]["env"].([]map[string]any)
		for _, e := range env {
			out[e["name"].(string)], _ = e["value"].(string)
		}
		return out
	}
	scanNeverFetchesDB := func(t *testing.T, spec JobSpec) {
		t.Helper()
		if !slices.Contains(spec.Args, "--skip-db-update") {
			t.Errorf("Args = %v; want --skip-db-update (the DB comes from the init container)", spec.Args)
		}
		for _, a := range spec.Args {
			if a == "--db-repository" || a == "--insecure" {
				t.Errorf("Args = %v; the scan must not fetch the DB (%s)", spec.Args, a)
			}
		}
		if spec.Args[len(spec.Args)-1] != "/" {
			t.Errorf("Args = %v; the scan target / must stay last", spec.Args)
		}
		initCmd, _ := spec.InitContainers[0]["command"].([]string)
		script := initCmd[len(initCmd)-1]
		// The download must succeed before the Java DB step, and its failure must
		// fail the init container (joined with &&, not ;).
		if !strings.Contains(script, "&& "+imageScanDBDownload+" && ") {
			t.Errorf("init script = %q; want the DB download chained with &&", script)
		}
		// Neither container may make any other outbound request.
		for _, f := range []string{"--skip-version-check", "--disable-telemetry", "--offline-scan"} {
			if !slices.Contains(spec.Args, f) {
				t.Errorf("Args = %v; want %s (no request to check.trivy.dev or remote lookups)", spec.Args, f)
			}
		}
		env := initEnv(spec)
		if env["TRIVY_SKIP_VERSION_CHECK"] != "true" || env["TRIVY_DISABLE_TELEMETRY"] != "true" {
			t.Errorf("init env = %v; want version check and telemetry disabled for the DB download", env)
		}
		if !strings.Contains(imageScanDBDownload, "--cache-dir /tmp/trivy-cache") || !argPairPresent(spec.Args, "--cache-dir", "/tmp/trivy-cache") {
			t.Errorf("init download and scan must share the cache dir /tmp/trivy-cache")
		}
	}

	t.Run("unset uses our mirror", func(t *testing.T) {
		t.Setenv("TRIVY_DB_REPOSITORY", "")
		t.Setenv("TRIVY_DB_REPOSITORY_INSECURE", "")
		spec := buildImageScanSpec(account, nil)
		scanNeverFetchesDB(t, spec)
		env := initEnv(spec)
		if env["TRIVY_DB_REPOSITORY"] != defaultTrivyDBRepository {
			t.Errorf("init env = %v; want TRIVY_DB_REPOSITORY=%s", env, defaultTrivyDBRepository)
		}
		if _, ok := env["TRIVY_INSECURE"]; ok {
			t.Errorf("init env = %v; TRIVY_INSECURE must be opt-in", env)
		}
	})

	t.Run("set passes the mirror", func(t *testing.T) {
		t.Setenv("TRIVY_DB_REPOSITORY", "registry.corp.example/aquasecurity/trivy-db:2")
		t.Setenv("TRIVY_DB_REPOSITORY_INSECURE", "")
		spec := buildImageScanSpec(account, nil)
		scanNeverFetchesDB(t, spec)
		if env := initEnv(spec); env["TRIVY_DB_REPOSITORY"] != "registry.corp.example/aquasecurity/trivy-db:2" {
			t.Errorf("init env = %v; want the mirror", env)
		}
	})

	t.Run("insecure opt-in", func(t *testing.T) {
		t.Setenv("TRIVY_DB_REPOSITORY", "registry.corp.example/aquasecurity/trivy-db:2")
		t.Setenv("TRIVY_DB_REPOSITORY_INSECURE", "true")
		spec := buildImageScanSpec(account, nil)
		scanNeverFetchesDB(t, spec)
		if env := initEnv(spec); env["TRIVY_INSECURE"] != "true" {
			t.Errorf("init env = %v; want TRIVY_INSECURE=true", env)
		}
	})
}
