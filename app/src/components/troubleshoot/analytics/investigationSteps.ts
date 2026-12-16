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
}

// One or two samples is not a median: the "Time to explain a problem" tile uses
// the same floor and shows a dash below it.
export const MIN_SAMPLES = 5;

const num = (value: unknown): number => (typeof value === 'number' && Number.isFinite(value) && value > 0 ? value : 0);

export const resolveInvestigationSteps = (row: InvestigationStepAggregates | null | undefined): InvestigationSteps => {
  const sopFound = num(row?.sop_found_count);
  const runsMeasured = num(row?.first_run_measured_count);
  const helpful = num(row?.helpful_votes);
  return {
    completed: num(row?.completed_count),
    sopFound,
    sopFollowed: num(row?.sop_followed_count),
    secondsToSop: sopFound >= MIN_SAMPLES ? num(row?.median_seconds_to_sop) : null,
    runsMeasured,
    secondsPerRun: runsMeasured >= MIN_SAMPLES ? num(row?.median_first_run_seconds) : null,
    helpful,
    rated: helpful + num(row?.not_helpful_votes),
  };
};

// A whole-number share, or null when there is nothing to divide by.
export const percentOf = (part: number, whole: number): number | null => (whole > 0 ? Math.round((part / whole) * 100) : null);

export const formatDuration = (seconds: number): string => {
  if (seconds < 60) return `${Math.round(seconds)} sec`;
  if (seconds < 3600) return `${(seconds / 60).toFixed(1)} min`;
  return `${(seconds / 3600).toFixed(1)} hrs`;
};
