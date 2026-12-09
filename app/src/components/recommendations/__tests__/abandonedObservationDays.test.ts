import { abandonedObservationDays } from '@components/recommendations/abandonedObservationDays';

describe('abandonedObservationDays', () => {
  it('reads the window the producer writes', () => {
    expect(abandonedObservationDays({ window: '30 DAY', threshold: 1000 })).toBe(30);
  });

  it('prefers the window over a legacy duration', () => {
    expect(abandonedObservationDays({ window: '14 DAY', duration: 7 })).toBe(14);
  });

  it('falls back to a legacy duration', () => {
    expect(abandonedObservationDays({ duration: 21 })).toBe(21);
  });

  it('falls back to 7 days when neither is present or usable', () => {
    expect(abandonedObservationDays({ threshold: 5000 })).toBe(7);
    expect(abandonedObservationDays({ window: '0 DAY' })).toBe(7);
    expect(abandonedObservationDays(undefined)).toBe(7);
  });
});
