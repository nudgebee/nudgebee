import { money } from '../ModelPricingTab';
import { costDigits } from '../cost-analyser/format';

// #42222: sub-cent AI prices and costs were rounded to two decimals.
describe('small AI cost precision', () => {
  it('shows per-1M rates with 2 to 4 decimals', () => {
    expect(money(0.038)).toBe('$0.038');
    expect(money(0.24)).toBe('$0.24');
    expect(money(0.0375)).toBe('$0.0375');
    expect(money(10)).toBe('$10.00');
    expect(money(1e30)).toBe('$1e+30');
    expect(money(null)).toBe('—');
  });

  it('keeps 4 decimals for costs under a dollar', () => {
    expect(costDigits(0.0004)).toBe(4);
    expect(costDigits(0)).toBe(2);
    expect(costDigits(12.5)).toBe(2);
    expect(costDigits(undefined)).toBe(2);
  });
});
