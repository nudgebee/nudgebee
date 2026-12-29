package scan_orchestrator

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"

	"nudgebee/services/security"
)

type fakeClaim struct {
	attempts int
	held     bool
	released int
}

func (f *fakeClaim) stillHeld() bool   { return f.held }
func (f *fakeClaim) release()          { f.released++ }
func (f *fakeClaim) attemptCount() int { return f.attempts }

// stubClaims replaces the claim and failure-stamp seams for one test. claim is
// called for every claim attempt; stamped collects the scanners stamped FAILED.
func stubClaims(t *testing.T, claim func(scanner string) (heldClaim, error)) (stamped *[]string) {
	t.Helper()
	prevClaim, prevStamp := claimScanFn, stampScanFailureFn
	var mu sync.Mutex
	out := []string{}
	claimScanFn = func(_ ScanAccount, scanner string) (heldClaim, error) { return claim(scanner) }
	stampScanFailureFn = func(_ *security.RequestContext, _ ScanAccount, scanner string, _ error) {
		mu.Lock()
		out = append(out, scanner)
		mu.Unlock()
	}
	t.Cleanup(func() { claimScanFn, stampScanFailureFn = prevClaim, prevStamp })
	return &out
}

var claimTestAccount = ScanAccount{AccountID: "acc", TenantID: "ten"}

func TestWithScanClaimSkipsWhenHeldElsewhere(t *testing.T) {
	stubClaims(t, func(string) (heldClaim, error) { return nil, nil })
	ran := false
	err := withScanClaim(persistTestCtx(), claimTestAccount, "popeye_scan", func(heldClaim) error { ran = true; return nil })
	if !errors.Is(err, ErrScanInProgress) {
		t.Fatalf("err = %v, want ErrScanInProgress", err)
	}
	if ran {
		t.Fatal("ran a scanner whose claim is held by another run")
	}
}

func TestWithScanClaimDoesNotRunWhenClaimFails(t *testing.T) {
	dbErr := errors.New("db down")
	stubClaims(t, func(string) (heldClaim, error) { return nil, dbErr })
	ran := false
	err := withScanClaim(persistTestCtx(), claimTestAccount, "popeye_scan", func(heldClaim) error { ran = true; return nil })
	if !errors.Is(err, dbErr) || !errors.Is(err, errScanNotStarted) {
		t.Fatalf("err = %v, want the claim error wrapped in errScanNotStarted", err)
	}
	if ran {
		t.Fatal("ran unclaimed after the claim query failed")
	}
}

func TestWithScanClaimReleasesAfterRun(t *testing.T) {
	c := &fakeClaim{attempts: 1, held: true}
	stubClaims(t, func(string) (heldClaim, error) { return c, nil })
	runErr := errors.New("scan failed")
	err := withScanClaim(persistTestCtx(), claimTestAccount, "popeye_scan", func(heldClaim) error { return runErr })
	if !errors.Is(err, runErr) {
		t.Fatalf("err = %v, want the run's error", err)
	}
	if c.released != 1 {
		t.Fatalf("released %d times, want 1", c.released)
	}
}

func TestWithScanClaimGivesUpAfterRepeatedUnfinishedRuns(t *testing.T) {
	c := &fakeClaim{attempts: maxClaimAttempts + 1, held: true}
	stamped := stubClaims(t, func(string) (heldClaim, error) { return c, nil })
	ran := false
	err := withScanClaim(persistTestCtx(), claimTestAccount, "popeye_scan", func(heldClaim) error { ran = true; return nil })
	if err == nil || ran {
		t.Fatalf("err = %v, ran = %v; want an error and no run", err, ran)
	}
	if len(*stamped) != 1 || (*stamped)[0] != "popeye_scan" {
		t.Fatalf("stamped FAILED for %v, want [popeye_scan] so it waits for its next cron tick", *stamped)
	}
	if c.released != 1 {
		t.Fatalf("released %d times, want 1 so the next run starts with a fresh count", c.released)
	}
}

// A scanner given up on after repeated unfinished runs says so on Agent Details.
func TestWithScanClaimAbandonedStampsItsReason(t *testing.T) {
	c := &fakeClaim{attempts: maxClaimAttempts + 1, held: true}
	stubClaims(t, func(string) (heldClaim, error) { return c, nil })
	var reasons []string
	stampScanFailureFn = func(_ *security.RequestContext, _ ScanAccount, _ string, cause error) {
		reasons = append(reasons, failureReason(cause))
	}
	_ = withScanClaim(persistTestCtx(), claimTestAccount, "popeye_scan", func(heldClaim) error { return nil })
	if len(reasons) != 1 || reasons[0] != reasonAbandoned {
		t.Fatalf("stamped reasons %v, want [%q]", reasons, reasonAbandoned)
	}
}

// Both direct-API routes (heartbeat and the recommendation cron) stamp a failed
// scan FAILED with its reason, and leave alone a scan that never ran or that
// withScanClaim already stamped.
func TestRecordDirectAPIScanResult(t *testing.T) {
	fetchErr := withReason(reasonResourcesNotRead, fmt.Errorf("certificate_scanner: fetch: %w", errors.New("relay: agent not connected")))
	abandoned := withReason(reasonAbandoned, fmt.Errorf("%w: certificate_scanner abandoned after 3 unfinished runs", errScanNotStarted))
	cases := []struct {
		name string
		err  error
		want []string // reasons stamped
	}{
		{"succeeded", nil, nil},
		{"running elsewhere", ErrScanInProgress, nil},
		{"claim failed", fmt.Errorf("%w: db down", errScanNotStarted), nil},
		{"abandoned, already stamped", abandoned, nil},
		{"fetch failed", fetchErr, []string{reasonResourcesNotRead}},
		{"untagged failure", errors.New("certificate_scanner: upsert: connection refused"), []string{reasonUnclassified}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubClaims(t, func(string) (heldClaim, error) { return nil, nil })
			var reasons []string
			stampScanFailureFn = func(_ *security.RequestContext, _ ScanAccount, _ string, cause error) {
				reasons = append(reasons, failureReason(cause))
			}
			recordDirectAPIScanResult(persistTestCtx(), claimTestAccount, "certificate_scanner", tc.err, persistTestCtx().GetLogger())
			if fmt.Sprint(reasons) != fmt.Sprint(tc.want) {
				t.Fatalf("stamped %v, want %v", reasons, tc.want)
			}
		})
	}
}

// A heartbeat that finds a direct-API scanner already running must not stamp it
// FAILED: that would push a scan that is about to succeed back a whole cron tick.
func TestRunMissedOneDoesNotStampFailureWhenScanInProgress(t *testing.T) {
	stamped := stubClaims(t, func(string) (heldClaim, error) { return nil, nil })
	runMissedOne(persistTestCtx(), claimTestAccount, "certificate_scanner", persistTestCtx().GetLogger())
	if len(*stamped) != 0 {
		t.Fatalf("stamped FAILED for %v while the scanner was running elsewhere", *stamped)
	}
}

// The cron route must take the same claim as the others, for the Job-based and
// the direct-API scanners alike. Before the claim, its direct-API scanners were
// called inline and bypassed every guard.
func TestRunAllForAccountClaimsEveryScanner(t *testing.T) {
	var mu sync.Mutex
	claimed := []string{}
	stubClaims(t, func(scanner string) (heldClaim, error) {
		mu.Lock()
		claimed = append(claimed, scanner)
		mu.Unlock()
		return nil, nil // held elsewhere, so nothing reaches the relay
	})
	RunAllForAccount(persistTestCtx(), claimTestAccount)

	want := append([]string{}, CronScanners...)
	for name := range DirectAPIScanners {
		want = append(want, name)
	}
	sort.Strings(want)
	sort.Strings(claimed)
	if len(claimed) != len(want) {
		t.Fatalf("claimed %v, want %v", claimed, want)
	}
	for i := range want {
		if claimed[i] != want[i] {
			t.Fatalf("claimed %v, want %v", claimed, want)
		}
	}
}

// A claim that couldn't be taken means the scan never ran. Stamping it FAILED
// would push a monthly scanner such as k8s_version_upgrade back a whole month.
func TestRunMissedOneDoesNotStampFailureWhenClaimFails(t *testing.T) {
	stamped := stubClaims(t, func(string) (heldClaim, error) { return nil, errors.New("db down") })
	runMissedOne(persistTestCtx(), claimTestAccount, "k8s_version_upgrade", persistTestCtx().GetLogger())
	if len(*stamped) != 0 {
		t.Fatalf("stamped FAILED for %v though the scan never started", *stamped)
	}
}

// A second evaluation for the same account must skip without running a scanner.
func TestRunMissedEvaluationSkipsWhenAnotherIsRunning(t *testing.T) {
	var mu sync.Mutex
	claimed := []string{}
	stubClaims(t, func(scanner string) (heldClaim, error) {
		mu.Lock()
		claimed = append(claimed, scanner)
		mu.Unlock()
		return nil, nil
	})
	runMissedEvaluation(persistTestCtx(), claimTestAccount, []string{"popeye_scan", "unused_pv"}, persistTestCtx().GetLogger())
	if len(claimed) != 1 || claimed[0] != heartbeatEvaluationClaim {
		t.Fatalf("claimed %v, want only the evaluation claim", claimed)
	}
}

// With the evaluation claim held, each scanner still takes its own claim.
func TestRunMissedEvaluationClaimsEachScanner(t *testing.T) {
	var mu sync.Mutex
	claimed := []string{}
	eval := &fakeClaim{attempts: 1, held: true}
	stubClaims(t, func(scanner string) (heldClaim, error) {
		mu.Lock()
		claimed = append(claimed, scanner)
		mu.Unlock()
		if scanner == heartbeatEvaluationClaim {
			return eval, nil
		}
		return nil, nil // held elsewhere, so nothing reaches the relay
	})
	runMissedEvaluation(persistTestCtx(), claimTestAccount, []string{"popeye_scan", "unused_pv"}, persistTestCtx().GetLogger())
	sort.Strings(claimed)
	want := []string{heartbeatEvaluationClaim, "popeye_scan", "unused_pv"}
	sort.Strings(want)
	if len(claimed) != len(want) {
		t.Fatalf("claimed %v, want %v", claimed, want)
	}
	for i := range want {
		if claimed[i] != want[i] {
			t.Fatalf("claimed %v, want %v", claimed, want)
		}
	}
	if eval.released != 1 {
		t.Fatalf("evaluation claim released %d times, want 1", eval.released)
	}
}

// An image's claim is keyed by the image, so a second request for the same
// image skips while other images still run.
func TestRunOneImageScannerClaimsPerImage(t *testing.T) {
	var mu sync.Mutex
	claimed := []string{}
	stubClaims(t, func(scanner string) (heldClaim, error) {
		mu.Lock()
		claimed = append(claimed, scanner)
		mu.Unlock()
		return nil, nil // held elsewhere, so nothing reaches the relay
	})
	account := ScanAccount{AccountID: "acc", TenantID: "ten", TargetImage: "nginx:1.27"}
	err := RunOne(persistTestCtx(), account, "image_scanner", nil)
	if !errors.Is(err, ErrScanInProgress) {
		t.Fatalf("err = %v, want ErrScanInProgress", err)
	}
	if len(claimed) != 1 || claimed[0] != "image_scanner:nginx:1.27" {
		t.Fatalf("claimed %v, want [image_scanner:nginx:1.27]", claimed)
	}
}

func TestRunOneImageScannerWithoutImageTakesNoClaim(t *testing.T) {
	stubClaims(t, func(scanner string) (heldClaim, error) {
		t.Errorf("claimed %q for an image scan with no image", scanner)
		return nil, nil
	})
	if err := RunOne(persistTestCtx(), claimTestAccount, "image_scanner", nil); err == nil {
		t.Fatal("want an error for an image scan with no TargetImage")
	}
}

// A given-up image backs off through its image-scan summary. The schedule-job
// stamp is a no-op for images, so using it would let the scheduled pass pick
// the image straight back up.
func TestWithScanClaimGivesUpOnImageThroughItsSummary(t *testing.T) {
	c := &fakeClaim{attempts: maxClaimAttempts + 1, held: true}
	scheduleStamped := stubClaims(t, func(string) (heldClaim, error) { return c, nil })
	prev := stampImageFailureFn
	var imageStamped []string
	stampImageFailureFn = func(_ *security.RequestContext, account ScanAccount, _ error) {
		imageStamped = append(imageStamped, account.TargetImage)
	}
	t.Cleanup(func() { stampImageFailureFn = prev })

	account := ScanAccount{AccountID: "acc", TenantID: "ten", TargetImage: "nginx:1.27"}
	err := withScanClaim(persistTestCtx(), account, imageClaimKey("nginx:1.27"), func(heldClaim) error {
		t.Fatal("ran an image that was given up on")
		return nil
	})
	if !errors.Is(err, errScanNotStarted) {
		t.Fatalf("err = %v, want errScanNotStarted", err)
	}
	if len(imageStamped) != 1 || imageStamped[0] != "nginx:1.27" {
		t.Fatalf("image summary stamped for %v, want [nginx:1.27]", imageStamped)
	}
	if len(*scheduleStamped) != 0 {
		t.Fatalf("schedule-job state stamped for %v; an image has none", *scheduleStamped)
	}
}
