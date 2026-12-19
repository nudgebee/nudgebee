type NumericInput = number | string | null | undefined;

const isBlank = (value: NumericInput): boolean => value === '' || value == null || Number.isNaN(Number(value));

// The optimizer treats a percentage of 0 or below as "no limit", so a stray value
// would silently switch the limit off rather than fail.
export const getMinChangeError = (resource: string, min: NumericInput): string => {
  if (isBlank(min)) return `${resource} Minimum Change cannot be empty`;
  return Number(min) < 1 ? `${resource} Minimum Change must be at least 1` : '';
};

export const getMaxChangeError = (resource: string, max: NumericInput, min: NumericInput): string => {
  if (isBlank(max)) return `${resource} Maximum Change cannot be empty`;
  if (Number(max) < 1) return `${resource} Maximum Change must be at least 1`;
  return !isBlank(min) && Number(max) < Number(min) ? `${resource} Maximum Change cannot be less than Minimum Change` : '';
};

// A blank Threshold saves as the 80% default. At 0 or below every volume qualifies on every run.
export const getPvcThresholdError = (threshold: NumericInput): string => {
  if (threshold === '' || threshold == null) return '';
  const value = Number(threshold);
  return Number.isNaN(value) || value < 1 || value > 100 ? 'Threshold must be between 1 and 100' : '';
};
