package recommendation

import (
	"fmt"
	"sync"
	"time"

	"nudgebee/services/internal/database"
)

// imageScanRegistryProbeInterval is how long a credential key stays paused after
// its last failed pull before the discovery loop lets one image through to test
// it again. A successful scan with the key — that probe, or a manual "Scan
// image", which never goes through this gate — resumes the key at once.
const imageScanRegistryProbeInterval = 24 * time.Hour

// registryGate decides, for one discovery pass, which images get a scan Job.
//
// An image scan runs the target image as the scan pod's container, so an image
// the cluster cannot pull leaves a pod in ImagePullBackOff and a failed Job:
// noise in the agent's events and in any kube-state-metrics alerting the
// customer runs. Images sharing a credential key (registry host + org + source
// namespace, see scan_orchestrator.ImageCredentialKey) pull with the same
// credentials, so once one of them fails the rest would fail the same way. The
// gate pauses the key instead of starting one failing pod per image.
//
// It only acts on outcomes the kubelet itself produced; it never predicts a
// pull. Node-level credentials (kubelet credential providers, a node's registry
// config, containerd mirrors) are therefore honoured, which a check made from
// the runner pod could not do.
type registryGate struct {
	mu      sync.Mutex
	blocked map[string]string // key → image whose pull failed (paused)
	probe   map[string]bool   // key → paused long enough to test one image
	probing map[string]bool   // key → the one test image is already dispatched
}

// keyHistory is a credential key's last failed pull and last successful scan.
type keyHistory struct {
	lastFail, lastOK time.Time
	failedImage      string
}

// newRegistryGate builds a pass's gate from each key's history: a key whose last
// failed pull is newer than its last successful scan is paused; once that
// failure is older than imageScanRegistryProbeInterval, one image may test it.
func newRegistryGate(history map[string]keyHistory, now time.Time) *registryGate {
	g := &registryGate{blocked: map[string]string{}, probe: map[string]bool{}, probing: map[string]bool{}}
	for key, h := range history {
		if h.lastFail.IsZero() || !h.lastFail.After(h.lastOK) {
			continue
		}
		if now.Sub(h.lastFail) < imageScanRegistryProbeInterval {
			g.blocked[key] = h.failedImage
		} else {
			g.probe[key] = true
		}
	}
	return g
}

// admit reports whether to start a Job for an image with this key. When it says
// no, blockedBy names the image whose failed pull paused the key.
func (g *registryGate) admit(key string) (ok bool, blockedBy string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if img, paused := g.blocked[key]; paused {
		return false, img
	}
	if g.probe[key] {
		if g.probing[key] {
			return false, "the retry of this registry already running in this pass"
		}
		g.probing[key] = true
	}
	return true, ""
}

// release ends a key's test once an admitted image finished without a pull
// failure: on success the key is open for the rest of the pass; on any other
// outcome (a missing tag, a scan error) the test proved nothing, so the next
// image of the key may try instead.
func (g *registryGate) release(key string, scanned bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if scanned {
		delete(g.probe, key)
	}
	delete(g.probing, key)
}

// trip pauses a key for the rest of the pass after image failed to pull.
func (g *registryGate) trip(key, image string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked[key] = image
}

// loadImageScanKeyHistory reads each credential key's last failed pull and last
// successful scan from the account's image_scan_summary rows. Rows written
// before keys were recorded have no credential_key and are ignored, so the first
// pass after a deploy pays one failing pull per key before the gate engages.
// Skipped rows do not count as failures: only a real pull does.
func loadImageScanKeyHistory(dbms *database.DatabaseManager, accountId, tenantId string) (map[string]keyHistory, error) {
	rows, err := dbms.Db.Queryx(`
		WITH s AS (
			SELECT recommendation->>'credential_key' AS ckey,
				account_object_id AS image,
				recommendation->>'status' AS st,
				recommendation->>'pull_failure' AS pull_failure,
				(recommendation->>'scanned_at')::timestamptz AS scanned_at
			FROM recommendation
			WHERE cloud_account_id = $1
				AND tenant_id = $2
				AND category = 'Security'
				AND rule_name = 'image_scan_summary'
				AND status != 'Archive'
				AND recommendation ? 'credential_key'
				AND recommendation->>'scanned_at' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T'
		)
		SELECT ckey,
			max(scanned_at) FILTER (WHERE st IN ('clean', 'vulnerable')) AS last_ok,
			max(scanned_at) FILTER (WHERE st = 'unscannable' AND pull_failure IN ('auth', 'unknown')) AS last_fail,
			(array_agg(image ORDER BY scanned_at DESC)
				FILTER (WHERE st = 'unscannable' AND pull_failure IN ('auth', 'unknown')))[1] AS failed_image
		FROM s
		GROUP BY ckey
	`, accountId, tenantId)
	if err != nil {
		return nil, fmt.Errorf("image_scanner: load credential key history: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]keyHistory{}
	for rows.Next() {
		var (
			key         string
			lastOK      *time.Time
			lastFail    *time.Time
			failedImage *string
		)
		if err := rows.Scan(&key, &lastOK, &lastFail, &failedImage); err != nil {
			return nil, fmt.Errorf("image_scanner: scan credential key history: %w", err)
		}
		var h keyHistory
		if lastOK != nil {
			h.lastOK = *lastOK
		}
		if lastFail != nil {
			h.lastFail = *lastFail
		}
		if failedImage != nil {
			h.failedImage = *failedImage
		}
		out[key] = h
	}
	// A partial history would pause some keys and not others; report none.
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("image_scanner: iterate credential key history: %w", err)
	}
	return out, nil
}
