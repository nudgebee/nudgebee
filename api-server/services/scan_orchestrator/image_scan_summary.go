package scan_orchestrator

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// image_scan_summary is the per-image scan-bookkeeping row. Unlike the per-CVE
// image_scan rows, exactly ONE summary row is written per scanned image
// (account_object_id = <image_name>), on every terminal outcome: clean,
// vulnerable, or failed. It is the piece the original design was missing.
//
// It unlocks three things the CVE-rows-only model could not express:
//   - the discovery loop can skip freshly-scanned images (clean OR vulnerable),
//     so clean/failed images stop recycling through the per-cycle budget and
//     starving the backlog;
//   - failed scans get recorded and back off instead of hot-looping;
//   - a clean image (zero CVEs) has a durable footprint, so the UI can show it
//     as "scanned, clean" instead of it vanishing.
//
// A DISTINCT rule_name (ImageScanSummaryRuleName) keeps it out of every existing
// image_scan CVE query. The Persist archive step scopes to rule_name='image_scan'
// so it never touches these rows; upsert bookkeeping lives here instead.
const (
	imageScanStatusClean      = "clean"
	imageScanStatusVulnerable = "vulnerable"
	imageScanStatusFailed     = "failed"
	// imageScanStatusUnscannable marks a scan that couldn't run because the image
	// could not be pulled — the node-local copy the fs-scan relies on was gone by
	// scan time and the registry pull failed (e.g. a private registry the scanner
	// has no credentials for). Distinct from "failed" (which is a genuine scan
	// error worth retrying soon) so the discovery loop backs it off to the longer
	// window instead of retrying daily, and the UI can tell the user the image
	// couldn't be pulled rather than showing a generic failure.
	imageScanStatusUnscannable = "unscannable"

	// imageScanSummaryErrCap bounds the stored scan error so a pathological
	// trivy/relay error can't bloat the recommendation row.
	imageScanSummaryErrCap = 500
)

// imagePullFailureMarker is the substring the agent's wait_for_k8s_job embeds in
// a Job's failure_reason when the scan pod is wedged on an image pull it can't
// complete (ImagePullBackOff/ErrImagePull). It is a cross-repo contract with
// k8s-agent's scanners.imagePullFailure; keep the two in sync.
const imagePullFailureMarker = "image pull failed"

// isImagePullFailure reports whether a RunScan error is an image-pull failure —
// the scan pod could never start because its image wouldn't pull. Older agents
// (pre-terminal-fail) time out instead of reporting this, so such scans fall
// back to the plain "failed" classification, which is the safe default. The
// match is case-insensitive so a casing change in the agent's message can't
// silently reclassify these as generic failures.
func isImagePullFailure(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), imagePullFailureMarker)
}

// Pull-failure kinds stored on an unscannable summary row (pull_failure). They
// decide whether one image's failed pull says anything about the rest of its
// registry: a missing tag does not, refused credentials do.
const (
	pullFailureAuth     = "auth"      // the registry refused the pull (401/403/denied)
	pullFailureNotFound = "not_found" // the tag or repository does not exist
	pullFailureUnknown  = "unknown"   // no status in the message, e.g. kubelet's bare "Back-off pulling image"
)

var (
	pullAuthRe     = regexp.MustCompile(`\b(401|403)\b|unauthori[sz]ed|forbidden|denied|authorization failed|authentication required|no basic auth credentials`)
	pullNotFoundRe = regexp.MustCompile(`not found|manifest unknown|name unknown|\b404\b`)
)

// classifyPullFailure reads the FULL error, before the summary row truncates it
// to imageScanSummaryErrCap: the status sits at the end of a message that
// usually repeats the image reference twice, and most stored errors are cut
// before it.
func classifyPullFailure(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case pullAuthRe.MatchString(msg):
		return pullFailureAuth
	case pullNotFoundRe.MatchString(msg):
		return pullFailureNotFound
	default:
		return pullFailureUnknown
	}
}

// PullFailureBlocksRegistry reports whether a RunScan error means other images
// sharing this one's credential key would fail to pull the same way, so the
// discovery loop should stop starting scan Jobs for them. Every image-pull
// failure counts except a missing tag or repository, which is about this image
// alone. An unclassifiable pull failure counts too: guessing wrong costs at most
// one probe interval of delay, while not counting it costs one failing pod per
// image.
func PullFailureBlocksRegistry(err error) bool {
	return isImagePullFailure(err) && classifyPullFailure(err) != pullFailureNotFound
}

// ImageCredentialKey groups images that the scan pod pulls with the same
// credentials: registry host, the repository's first path segment (the
// org/project on shared registries, where access differs per org and public
// images pull anonymously), and the namespace of the pod the image was found
// in (when the agent copies pull secrets, they come from that pod).
//
// The org is only taken from a path of two or more segments; on a single-level
// registry ("registry.example.com/app") the first segment is the repository
// itself, and keying on it would put every image in its own group.
func ImageCredentialKey(image, namespace string) string {
	ref := image
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	parts := strings.Split(ref, "/")
	// Strip the tag from the last segment only, so a host:port stays intact.
	if last := parts[len(parts)-1]; strings.Contains(last, ":") {
		parts[len(parts)-1] = last[:strings.LastIndex(last, ":")]
	}
	host, rest := "docker.io", parts
	if len(parts) > 1 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		host, rest = strings.ToLower(parts[0]), parts[1:]
	}
	if host == "index.docker.io" || host == "registry-1.docker.io" {
		host = "docker.io"
	}
	key := host
	switch {
	case len(rest) >= 2:
		key += "/" + rest[0]
	case host == "docker.io":
		key += "/library"
	}
	return key + "@" + namespace
}

// severityRank orders trivySeverity's output vocabulary highest→lowest so the
// summary row's own severity column reflects the worst CVE found.
var severityRank = []string{"Critical", "High", "Medium", "Low", "Info"}

// imageScanSummaryBody is the JSON stored in the summary row's recommendation
// column. `__scan_summary__` is a defensive marker; consumers key off the
// rule_name, not this flag.
type imageScanSummaryBody struct {
	ImageName string         `json:"image_name"`
	Status    string         `json:"status"` // clean | vulnerable | failed | unscannable
	ScannedAt string         `json:"scanned_at"`
	Namespace string         `json:"namespace,omitempty"`
	Workload  string         `json:"workload,omitempty"`
	Counts    map[string]int `json:"counts"`
	Total     int            `json:"total"`
	Error     string         `json:"error,omitempty"`
	// CredentialKey is ImageCredentialKey of the image, on every row: the
	// discovery loop compares a key's last failed pull with its last successful
	// scan to decide whether the key's images are worth a Job.
	CredentialKey string `json:"credential_key,omitempty"`
	// PullFailure is set on an unscannable row from a real scan (auth |
	// not_found | unknown).
	PullFailure string `json:"pull_failure,omitempty"`
	// SkippedBy is set instead when no Job ran: the image whose failed pull
	// paused scans for this credential key.
	SkippedBy   string `json:"skipped_by,omitempty"`
	ScanSummary bool   `json:"__scan_summary__"`
}

// summaryDetail carries what only some outcomes have.
type summaryDetail struct {
	pullFailure string
	skippedBy   string
}

// RecordSkippedImageScan writes an unscannable summary row for an image the
// discovery loop did not start a Job for, because blockedBy (an image with the
// same credential key) failed to pull. It records the decision where the UI and
// the scan tools read outcomes, and it gives the image a fresh scanned_at so it
// stops taking a slot in every discovery batch while the key is paused.
func RecordSkippedImageScan(ctx *security.RequestContext, account ScanAccount, blockedBy string) error {
	key := ImageCredentialKey(account.TargetImage, account.TargetNamespace)
	reason := fmt.Errorf("not scanned: the scan of %s could not pull it from the same registry (%s), so scans of images from it are paused until one succeeds; one image is retried per day", blockedBy, key)
	return upsertImageScanSummary(ctx, account, imageScanStatusUnscannable, nil, reason, summaryDetail{skippedBy: blockedBy})
}

// upsertImageScanSummary writes the one bookkeeping row for account.TargetImage.
// recs are the per-CVE rows the scan produced (nil/empty when clean or failed);
// scanErr is non-nil only on the failed path.
func upsertImageScanSummary(ctx *security.RequestContext, account ScanAccount, status string, recs []Recommendation, scanErr error, detail summaryDetail) error {
	if account.TenantID == "" || account.AccountID == "" || account.TargetImage == "" {
		return fmt.Errorf("scan_orchestrator.upsertImageScanSummary: tenant_id, account_id and image are required")
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("scan_orchestrator.upsertImageScanSummary: db: %w", err)
	}

	counts := map[string]int{}
	for _, r := range recs {
		counts[r.Severity]++
	}
	// Summary row severity = worst CVE present (informational only — summary rows
	// never surface in the CVE list). Clean/failed images have no CVE, so Info.
	severity := "Info"
	for _, s := range severityRank {
		if counts[s] > 0 {
			severity = s
			break
		}
	}

	errMsg := ""
	if scanErr != nil {
		errMsg = truncateUTF8Safe(scanErr.Error(), imageScanSummaryErrCap)
	}
	payload, err := json.Marshal(imageScanSummaryBody{
		ImageName:     account.TargetImage,
		Status:        status,
		ScannedAt:     time.Now().UTC().Format(time.RFC3339),
		Namespace:     account.TargetNamespace,
		Workload:      account.TargetPodName,
		Counts:        counts,
		Total:         len(recs),
		Error:         errMsg,
		CredentialKey: ImageCredentialKey(account.TargetImage, account.TargetNamespace),
		PullFailure:   detail.pullFailure,
		SkippedBy:     detail.skippedBy,
		ScanSummary:   true,
	})
	if err != nil {
		return fmt.Errorf("scan_orchestrator.upsertImageScanSummary: marshal: %w", err)
	}

	// resource_id stays NULL — the unique index is NULLS NOT DISTINCT, so the
	// stable (rule_name, account, NULL, category, image) tuple upserts in place.
	// created_at is left to its column default on first insert and untouched on
	// conflict, so it records the FIRST scan. updated_at does NOT record the
	// last scan: an UPDATE trigger bumps it on every write to the row, and the
	// daily FinOps score recompute rewrites every Open recommendation. The
	// payload's scanned_at is the only record of when this image was really
	// scanned, so anything reasoning about scan freshness must read that.
	now := time.Now()
	_, err = dbms.Db.Exec(
		`INSERT INTO recommendation
		   (status, tenant_id, cloud_account_id, recommendation, severity, category, rule_name,
		    estimated_savings, recommendation_action, resource_id, account_object_id, updated_at,
		    finops_score, finops_band, finops_score_breakdown)
		 VALUES
		   ('Open', $1, $2, $3, $4, 'Security', $5,
		    0, 'Modify', NULL, $6, $7,
		    0, '', '{}')
		 ON CONFLICT (cloud_account_id, rule_name, resource_id, category, account_object_id)
		 DO UPDATE SET recommendation = EXCLUDED.recommendation,
		               status         = EXCLUDED.status,
		               severity       = EXCLUDED.severity,
		               updated_at     = EXCLUDED.updated_at`,
		account.TenantID, account.AccountID, string(payload), severity,
		ImageScanSummaryRuleName, account.TargetImage, now,
	)
	if err != nil {
		return fmt.Errorf("scan_orchestrator.upsertImageScanSummary: upsert %q: %w", account.TargetImage, err)
	}
	ctx.GetLogger().Info("scan_orchestrator: image scan summary persisted",
		"account_id", account.AccountID, "image", account.TargetImage, "status", status, "vulns", len(recs))
	return nil
}
