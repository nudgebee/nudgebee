package scan_orchestrator

import (
	"errors"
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
	stampScanFailureFn = func(_ *security.RequestContext, _ ScanAccount, scanner string) {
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
