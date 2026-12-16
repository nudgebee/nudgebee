import { formatDuration, percentOf, resolveInvestigationSteps } from '../investigationSteps';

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
    });
  });

  it('gives no typical time below five samples', () => {
    const result = resolveInvestigationSteps({
      sop_found_count: 4,
      median_seconds_to_sop: 30,
      first_run_measured_count: 2,
      median_first_run_seconds: 90,
    });

    expect(result.secondsToSop).toBeNull();
    expect(result.secondsPerRun).toBeNull();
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
