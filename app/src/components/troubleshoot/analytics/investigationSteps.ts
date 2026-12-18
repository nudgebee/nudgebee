// The "How investigations went" tiles, kept out of the component so they can be
// tested the way timeSaved.ts is. Every count comes from the same backend row as
// "Investigations finished", over the same finished investigations, so the
// percentages here share one denominator with that tile.

export interface InvestigationStepAggregates {
  completed_count?: unknown;
  sop_found_count?: unknown;
  sop_followed_count?: unknown;
  median_seconds_to_sop?: unknown;
  first_run_measured_count?: unknown;
  median_first_run_seconds?: unknown;
  helpful_votes?: unknown;
  not_helpful_votes?: unknown;
  fix_proposed_count?: unknown;
  pickup_measured_count?: unknown;
  median_pickup_seconds?: unknown;
}

export interface InvestigationSteps {
  completed: number;
  sopFound: number;
  sopFollowed: number;
  // null when there are too few samples to call a value typical (see MIN_SAMPLES).
  secondsToSop: number | null;
  runsMeasured: number;
  secondsPerRun: number | null;
  helpful: number;
  rated: number;
  fixProposed: number;
  pickupsMeasured: number;
  secondsToPickup: number | null;
}

// One or two samples is not a median: the "Time to explain a problem" tile uses
// the same floor and shows a dash below it.
export const MIN_SAMPLES = 5;

const num = (value: unknown): number => (typeof value === 'number' && Number.isFinite(value) && value > 0 ? value : 0);

export const resolveInvestigationSteps = (row: InvestigationStepAggregates | null | undefined): InvestigationSteps => {
  const sopFound = num(row?.sop_found_count);
  const runsMeasured = num(row?.first_run_measured_count);
  const helpful = num(row?.helpful_votes);
  const pickupsMeasured = num(row?.pickup_measured_count);
  return {
    completed: num(row?.completed_count),
    sopFound,
    sopFollowed: num(row?.sop_followed_count),
    secondsToSop: sopFound >= MIN_SAMPLES ? num(row?.median_seconds_to_sop) : null,
    runsMeasured,
    secondsPerRun: runsMeasured >= MIN_SAMPLES ? num(row?.median_first_run_seconds) : null,
    helpful,
    rated: helpful + num(row?.not_helpful_votes),
    fixProposed: num(row?.fix_proposed_count),
    pickupsMeasured,
    secondsToPickup: pickupsMeasured >= MIN_SAMPLES ? num(row?.median_pickup_seconds) : null,
  };
};

// A whole-number share, or null when there is nothing to divide by.
export const percentOf = (part: number, whole: number): number | null => (whole > 0 ? Math.round((part / whole) * 100) : null);

export const formatDuration = (seconds: number): string => {
  if (seconds < 60) return `${Math.round(seconds)} sec`;
  if (seconds < 3600) return `${(seconds / 60).toFixed(1)} min`;
  return `${(seconds / 3600).toFixed(1)} hrs`;
};

// The "Runs and fixes" tiles. Unlike the row above, each counts its own unit,
// and its caption names it: started investigations, investigation runs, fix
// steps and pull requests.
export interface RunsAndFixesAggregates {
  total_count?: unknown;
  failed_count?: unknown;
  interrupted_count?: unknown;
  lapsed_count?: unknown;
  failure_reasons?: unknown;
  runs_automatic?: unknown;
  runs_on_view?: unknown;
  runs_rerun?: unknown;
  runs_runbook?: unknown;
  runs_total?: unknown;
  fix_steps_run?: unknown;
  fix_steps_succeeded?: unknown;
  fix_verdict_fixed?: unknown;
  fix_verdict_not_fixed?: unknown;
  fix_verdict_unclear?: unknown;
  fix_verdict_cleared_before?: unknown;
  fix_prs_raised?: unknown;
  fix_prs_merged?: unknown;
}

export interface RunsAndFixes {
  started: number;
  failed: number;
  interrupted: number;
  lapsed: number;
  unfinished: number;
  failureReasons: { reason: string; count: number }[];
  runsTotal: number;
  runsAutomatic: number;
  runsOnView: number;
  runsRerun: number;
  runsRunbook: number;
  stepsRun: number;
  stepsSucceeded: number;
  fixed: number;
  notFixed: number;
  unclear: number;
  clearedBefore: number;
  // Steps whose change got a verdict: fixed, not fixed or unclear. An alert that
  // cleared before the change says nothing about the change, so it is left out.
  judged: number;
  prsRaised: number;
  prsMerged: number;
}

const reasonsOf = (value: unknown): { reason: string; count: number }[] =>
  Array.isArray(value)
    ? value
        .filter((item) => item && typeof item.reason === 'string' && item.reason !== '')
        .map((item) => ({ reason: item.reason as string, count: num(item.count) }))
    : [];

export const resolveRunsAndFixes = (row: RunsAndFixesAggregates | null | undefined): RunsAndFixes => {
  const failed = num(row?.failed_count);
  const interrupted = num(row?.interrupted_count);
  const lapsed = num(row?.lapsed_count);
  const fixed = num(row?.fix_verdict_fixed);
  const notFixed = num(row?.fix_verdict_not_fixed);
  const unclear = num(row?.fix_verdict_unclear);
  return {
    started: num(row?.total_count),
    failed,
    interrupted,
    lapsed,
    unfinished: failed + interrupted + lapsed,
    failureReasons: reasonsOf(row?.failure_reasons),
    runsTotal: num(row?.runs_total),
    runsAutomatic: num(row?.runs_automatic),
    runsOnView: num(row?.runs_on_view),
    runsRerun: num(row?.runs_rerun),
    runsRunbook: num(row?.runs_runbook),
    stepsRun: num(row?.fix_steps_run),
    stepsSucceeded: num(row?.fix_steps_succeeded),
    fixed,
    notFixed,
    unclear,
    clearedBefore: num(row?.fix_verdict_cleared_before),
    judged: fixed + notFixed + unclear,
    prsRaised: num(row?.fix_prs_raised),
    prsMerged: num(row?.fix_prs_merged),
  };
};

// The "How thorough" tiles: what the finished investigations looked at, and when
// they ran. Same finished investigations as the row above.
export interface ThoroughnessAggregates {
  completed_count?: unknown;
  checks_total?: unknown;
  median_checks?: unknown;
  sources_two_plus?: unknown;
  sources_three_plus?: unknown;
  off_hours_count?: unknown;
  off_hours_time_zone?: unknown;
}

export interface Thoroughness {
  completed: number;
  checksTotal: number;
  // null below MIN_SAMPLES finished investigations.
  medianChecks: number | null;
  twoPlus: number;
  threePlus: number;
  offHours: number;
  timeZone: string;
}

export const resolveThoroughness = (row: ThoroughnessAggregates | null | undefined): Thoroughness => {
  const completed = num(row?.completed_count);
  return {
    completed,
    checksTotal: num(row?.checks_total),
    medianChecks: completed >= MIN_SAMPLES ? num(row?.median_checks) : null,
    twoPlus: num(row?.sources_two_plus),
    threePlus: num(row?.sources_three_plus),
    offHours: num(row?.off_hours_count),
    timeZone: typeof row?.off_hours_time_zone === 'string' && row.off_hours_time_zone ? row.off_hours_time_zone : 'UTC',
  };
};

// The "Alerts to incidents" tile: how many alerts each incident stood for, on
// the accounts that use incidents.
export interface NoiseAggregates {
  alerts_received?: unknown;
  alerts_duplicate?: unknown;
  alerts_low_priority?: unknown;
  incidents_opened?: unknown;
}

export interface Noise {
  // False when the server sent no incident count (an older server, or the read failed).
  available: boolean;
  alerts: number;
  duplicates: number;
  lowPriority: number;
  incidents: number;
  // Alerts per incident, or null when no incident was opened.
  ratio: number | null;
}

export const resolveNoise = (row: NoiseAggregates | null | undefined): Noise => {
  const alerts = num(row?.alerts_received);
  const incidents = num(row?.incidents_opened);
  return {
    available: typeof row?.incidents_opened === 'number',
    alerts,
    duplicates: num(row?.alerts_duplicate),
    lowPriority: num(row?.alerts_low_priority),
    incidents,
    ratio: incidents > 0 && alerts > 0 ? alerts / incidents : null,
  };
};

// "30x", or "2.5x" below ten, where the decimal still says something.
export const formatRatio = (ratio: number): string => (ratio >= 10 ? `${Math.round(ratio)}x` : `${ratio.toFixed(1)}x`);
