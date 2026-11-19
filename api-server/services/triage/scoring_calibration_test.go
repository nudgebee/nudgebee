package triage

import (
	"testing"

	"nudgebee/services/config"
)

func withCalibration(t *testing.T, on bool) {
	t.Helper()
	prev := config.Config.FeatureTriageScoringCalibrationEnabled
	config.Config.FeatureTriageScoringCalibrationEnabled = on
	t.Cleanup(func() { config.Config.FeatureTriageScoringCalibrationEnabled = prev })
}

func TestCalibratedRecurrence(t *testing.T) {
	cases := []struct {
		name        string
		recur       int
		env         string
		f           recurrenceFacts
		want        int
		wantChronic bool
	}{
		{"off leaves the term alone", 15, "non_prod", recurrenceFacts{priorWeekRepeats: 40}, 15, false},
		{"chronic before today: scored as noise", 15, "prod", recurrenceFacts{priorWeekRepeats: 10, calibrated: true}, -15, true},
		{"quiet prior week, storm today: escalates in prod", 15, "prod", recurrenceFacts{priorWeekRepeats: 2, calibrated: true}, 15, false},
		{"unknown history: escalates as today", 15, "prod", recurrenceFacts{priorWeekRepeats: -1, calibrated: true}, 15, false},
		{"non-prod capped", 15, "non_prod", recurrenceFacts{priorWeekRepeats: 0, calibrated: true}, 6, false},
		{"non-prod small term untouched", 2, "non_prod", recurrenceFacts{priorWeekRepeats: 0, calibrated: true}, 2, false},
		{"noise dampening untouched", -15, "prod", recurrenceFacts{priorWeekRepeats: 50, calibrated: true}, -15, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, chronic := calibratedRecurrence(c.recur, c.env, c.f)
			if got != c.want || chronic != c.wantChronic {
				t.Fatalf("got (%d, %v), want (%d, %v)", got, chronic, c.want, c.wantChronic)
			}
		})
	}
}

func escalatingVerdict() *SignalVerdict {
	return &SignalVerdict{
		Intrinsic: "high", Blast: "single_workload", RecurrenceSemantics: "escalating",
		EnvSensitivity: "full", BandFloor: "P3", BandCeiling: "P1", SourceModel: "llm_classify",
	}
}

// A weeks-old non-prod crash loop with 693 repeats.
func TestComputeVerdictScoreWith_ChronicNonProdCrashLoop(t *testing.T) {
	v := escalatingVerdict()
	before, beforeP, _ := computeVerdictScore(v, "non_prod", 693, workloadTier{})
	after, afterP, f := computeVerdictScoreWith(v, "non_prod",
		recurrenceFacts{count: 693, priorWeekRepeats: 10, calibrated: true}, workloadTier{})
	if before-after != 30 {
		t.Fatalf("calibration removed %d, want +15 escalation turned into -15 (before %d %s, after %d %s)", before-after, before, beforeP, after, afterP)
	}
	if f["recurrence_chronic"] != true || f["recurrence_adjust"] != -15 || f["recurrence_adjust_uncalibrated"] != 15 {
		t.Fatalf("breakdown does not explain it: %v", f)
	}
	if f["final_score"] != after {
		t.Fatalf("final_score %v != score %d", f["final_score"], after)
	}
}

func TestComputeVerdictScoreWith_UncalibratedMatchesToday(t *testing.T) {
	v := escalatingVerdict()
	for _, env := range []string{"prod", "non_prod", "unknown"} {
		for _, n := range []int{1, 3, 10, 50, 693} {
			a, ap, _ := computeVerdictScore(v, env, n, workloadTier{})
			b, bp, f := computeVerdictScoreWith(v, env, recurrenceFacts{count: n, priorWeekRepeats: 40}, workloadTier{})
			if a != b || ap != bp {
				t.Fatalf("env %s count %d: uncalibrated %d %s != today %d %s", env, n, b, bp, a, ap)
			}
			if _, ok := f["recurrence_chronic"]; ok {
				t.Fatalf("uncalibrated result marked chronic")
			}
		}
	}
}

func TestRuleAdjustmentFor(t *testing.T) {
	tierAndTenant := &ScoreAdjustment{Adjustment: 35, SystemAdjustment: 30, RuleIDs: []string{"sys", "tenant"}}
	cases := []struct {
		name string
		on   bool
		path string
		want int
	}{
		{"AI verdict, calibration on: system share skipped", true, "llm_verdict", 5},
		{"AI verdict, calibration off: full total", false, "llm_verdict", 35},
		{"legacy scorer keeps the tier rules", true, "", 35},
		{"human override path keeps the total", true, "human_override", 35},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withCalibration(t, c.on)
			r := &ScoreResult{Factors: map[string]interface{}{}}
			if c.path != "" {
				r.Factors["scoring_path"] = c.path
			}
			got := ruleAdjustmentFor(r, tierAndTenant)
			if got != c.want || r.Factors["rule_adjustment"] != c.want {
				t.Fatalf("applied %d (factor %v), want %d", got, r.Factors["rule_adjustment"], c.want)
			}
			_, skipped := r.Factors["system_rule_adjustment_skipped"]
			if skipped != (got != 35) {
				t.Fatalf("system_rule_adjustment_skipped present=%v for applied %d", skipped, got)
			}
			if ids, _ := r.Factors["rule_ids"].([]string); len(ids) != 2 {
				t.Fatalf("rule_ids = %v", r.Factors["rule_ids"])
			}
		})
	}
}

func TestRuleAdjustmentFor_TenantOnlyRuleUnaffected(t *testing.T) {
	withCalibration(t, true)
	r := &ScoreResult{Factors: map[string]interface{}{"scoring_path": "llm_verdict"}}
	if got := ruleAdjustmentFor(r, &ScoreAdjustment{Adjustment: 20, RuleIDs: []string{"tenant"}}); got != 20 {
		t.Fatalf("tenant rule applied %d, want 20", got)
	}
	if _, ok := r.Factors["system_rule_adjustment_skipped"]; ok {
		t.Fatal("nothing was skipped but the breakdown says so")
	}
}

func TestRuleAdjustmentFor_NegativeSystemRuleStillApplies(t *testing.T) {
	withCalibration(t, true)
	r := &ScoreResult{Factors: map[string]interface{}{"scoring_path": "llm_verdict"}}
	if got := ruleAdjustmentFor(r, &ScoreAdjustment{Adjustment: -10, SystemAdjustment: -10, RuleIDs: []string{"sys"}}); got != -10 {
		t.Fatalf("a lowering system rule applied %d, want -10", got)
	}
}
