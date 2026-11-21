import { formatValue } from '../DashboardPanel';

describe('formatValue (a stat panel number)', () => {
  it('a whole number is shown whole: a count reads 30, not 30.00', () => {
    expect(formatValue(30)).toBe('30');
    expect(formatValue(0)).toBe('0');
    expect(formatValue(-4)).toBe('-4');
    expect(formatValue(18, 'findings')).toBe('18 findings');
  });

  it('a fraction keeps the precision it had', () => {
    expect(formatValue(30.5)).toBe('30.50');
    expect(formatValue(1.234)).toBe('1.23');
    expect(formatValue(0.01234)).toBe('0.0123');
    expect(formatValue(1234.6)).toBe('1235');
  });

  it('no number is a dash', () => {
    expect(formatValue(null)).toBe('—');
    expect(formatValue(undefined)).toBe('—');
    expect(formatValue(Number.NaN)).toBe('—');
  });
});
