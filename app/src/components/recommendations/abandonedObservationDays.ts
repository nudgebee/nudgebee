const DEFAULT_OBSERVATION_DAYS = 7;

// The producer writes the scan window as `window: "<N> DAY"`; older rows carried `duration`.
export const abandonedObservationDays = (recommendation: any): number => {
  const fromWindow = parseInt(String(recommendation?.window ?? ''), 10);
  if (fromWindow > 0) return fromWindow;
  const duration = recommendation?.duration;
  if (typeof duration === 'number' && duration > 0) return Math.trunc(duration);
  return DEFAULT_OBSERVATION_DAYS;
};
