import {
  formatDuration,
  formatRatio,
  percentOf,
  resolveInvestigationSteps,
  resolveNoise,
  resolveRunsAndFixes,
  resolveThoroughness,
} from '../investigationSteps';

describe('resolveInvestigationSteps', () => {
  it('passes the counts through and sums the ratings', () => {
    const result = resolveInvestigationSteps({
      completed_count: 40,
      sop_found_count: 12,
      sop_followed_count: 9,
      median_seconds_to_sop: 18,
      first_run_measured_count: 38,
      median_first_run_seconds: 210,
      helpful_votes: 7,
      not_helpful_votes: 3,
      fix_proposed_count: 21,
      pickup_measured_count: 30,
      median_pickup_seconds: 22,
    });

    expect(result).toEqual({
      completed: 40,
      sopFound: 12,
      sopFollowed: 9,
      secondsToSop: 18,
      runsMeasured: 38,
      secondsPerRun: 210,
      helpful: 7,
      rated: 10,
      fixProposed: 21,
      pickupsMeasured: 30,
      secondsToPickup: 22,
    });
  });

  it('gives no typical time below five samples', () => {
    const result = resolveInvestigationSteps({
      sop_found_count: 4,
      median_seconds_to_sop: 30,
      first_run_measured_count: 2,
      median_first_run_seconds: 90,
      pickup_measured_count: 3,
      median_pickup_seconds: 15,
    });

    expect(result.secondsToSop).toBeNull();
    expect(result.secondsPerRun).toBeNull();
    expect(result.secondsToPickup).toBeNull();
  });

  it('reads a missing or malformed row as nothing', () => {
    expect(resolveInvestigationSteps(null)).toEqual({
      completed: 0,
      sopFound: 0,
      sopFollowed: 0,
      secondsToSop: null,
      runsMeasured: 0,
      secondsPerRun: null,
      helpful: 0,
      rated: 0,
      fixProposed: 0,
      pickupsMeasured: 0,
      secondsToPickup: null,
    });
    expect(resolveInvestigationSteps({ sop_found_count: '12', helpful_votes: -1 }).sopFound).toBe(0);
  });
});

describe('percentOf', () => {
  it('rounds to a whole percent and refuses an empty denominator', () => {
    expect(percentOf(1, 3)).toBe(33);
    expect(percentOf(0, 0)).toBeNull();
  });
});

describe('formatDuration', () => {
  it('picks the unit by size', () => {
    expect(formatDuration(42.4)).toBe('42 sec');
    expect(formatDuration(200)).toBe('3.3 min');
    expect(formatDuration(5400)).toBe('1.5 hrs');
  });
});

describe('resolveRunsAndFixes', () => {
  it('adds up the unfinished and the judged fixes', () => {
    const result = resolveRunsAndFixes({
      total_count: 1343,
      failed_count: 16,
      interrupted_count: 25,
      lapsed_count: 5,
      failure_reasons: [{ reason: 'model unreachable', count: 9 }, { reason: '', count: 2 }, 'bad'],
      runs_automatic: 826,
      runs_on_view: 63,
      runs_rerun: 160,
      runs_runbook: 31,
      runs_total: 1080,
      fix_steps_run: 9,
      fix_steps_succeeded: 3,
      fix_verdict_fixed: 3,
      fix_verdict_not_fixed: 5,
      fix_verdict_unclear: 1,
      fix_verdict_cleared_before: 2,
      fix_prs_raised: 10,
      fix_prs_merged: 3,
    });

    expect(result.unfinished).toBe(46);
    expect(result.judged).toBe(9);
    expect(result.clearedBefore).toBe(2);
    expect(result.failureReasons).toEqual([{ reason: 'model unreachable', count: 9 }]);
    expect(result.runsAutomatic + result.runsOnView + result.runsRerun + result.runsRunbook).toBe(result.runsTotal);
  });

  it('reads a missing row as nothing', () => {
    const result = resolveRunsAndFixes(undefined);

    expect(result.started).toBe(0);
    expect(result.unfinished).toBe(0);
    expect(result.judged).toBe(0);
    expect(result.failureReasons).toEqual([]);
  });
});

describe('resolveThoroughness', () => {
  it('passes the counts and the zone through', () => {
    expect(
      resolveThoroughness({
        completed_count: 1294,
        checks_total: 12932,
        median_checks: 6,
        sources_two_plus: 727,
        sources_three_plus: 277,
        off_hours_count: 848,
        off_hours_time_zone: 'Asia/Kolkata',
      })
    ).toEqual({ completed: 1294, checksTotal: 12932, medianChecks: 6, twoPlus: 727, threePlus: 277, offHours: 848, timeZone: 'Asia/Kolkata' });
  });

  it('gives no median below five investigations and names UTC when no zone came back', () => {
    const result = resolveThoroughness({ completed_count: 3, median_checks: 4 });

    expect(result.medianChecks).toBeNull();
    expect(result.timeZone).toBe('UTC');
  });
});

describe('resolveNoise', () => {
  it('gives alerts per incident', () => {
    const result = resolveNoise({ alerts_received: 15140, alerts_duplicate: 7817, alerts_low_priority: 7268, incidents_opened: 501 });

    expect(result.ratio).toBeCloseTo(30.2, 1);
    expect(formatRatio(result.ratio as number)).toBe('30x');
  });

  it('has no ratio without incidents, and keeps a decimal below ten', () => {
    expect(resolveNoise({ alerts_received: 40, incidents_opened: 0 }).ratio).toBeNull();
    expect(resolveNoise({ alerts_received: 40, incidents_opened: 0 }).available).toBe(true);
    expect(formatRatio(2.46)).toBe('2.5x');
  });

  it('is unavailable when the server sent no incident count', () => {
    expect(resolveNoise({ alerts_received: 40 }).available).toBe(false);
    expect(resolveNoise(null).available).toBe(false);
  });
});
