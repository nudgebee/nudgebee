import { getMaxChangeError, getMinChangeError, getPvcThresholdError } from '@components/autopilot/form/thresholdValidation';

describe('getMinChangeError', () => {
  it.each([
    [-5, 'CPU Minimum Change must be at least 1'],
    [0, 'CPU Minimum Change must be at least 1'],
    [NaN, 'CPU Minimum Change cannot be empty'],
    ['', 'CPU Minimum Change cannot be empty'],
    [1, ''],
    [10, ''],
  ])('%s', (min, expected) => {
    expect(getMinChangeError('CPU', min)).toBe(expected);
  });

  it('names the resource', () => {
    expect(getMinChangeError('Memory', -1)).toBe('Memory Minimum Change must be at least 1');
  });
});

describe('getMaxChangeError', () => {
  it.each([
    [NaN, 10, 'CPU Maximum Change cannot be empty'],
    [0, 10, 'CPU Maximum Change must be at least 1'],
    [-10, -20, 'CPU Maximum Change must be at least 1'],
    [5, 10, 'CPU Maximum Change cannot be less than Minimum Change'],
    [10, 10, ''],
    [100, 10, ''],
    [600, 10, ''],
  ])('max %s with min %s', (max, min, expected) => {
    expect(getMaxChangeError('CPU', max, min)).toBe(expected);
  });

  it('refuses Maximum 0 even when Minimum is also 0, which would save an uncapped rule', () => {
    expect(getMaxChangeError('CPU', 0, 0)).toBe('CPU Maximum Change must be at least 1');
  });

  it('leaves a blank Minimum to its own message', () => {
    expect(getMaxChangeError('CPU', 100, NaN)).toBe('');
  });
});

describe('getPvcThresholdError', () => {
  it.each([
    ['0', 'Threshold must be between 1 and 100'],
    [0, 'Threshold must be between 1 and 100'],
    ['-5', 'Threshold must be between 1 and 100'],
    ['101', 'Threshold must be between 1 and 100'],
    ['0.5', 'Threshold must be between 1 and 100'],
    ['abc', 'Threshold must be between 1 and 100'],
    ['80abc', 'Threshold must be between 1 and 100'],
    ['1', ''],
    ['80', ''],
    [80, ''],
    ['100', ''],
    ['', ''],
    [null, ''],
  ])('%s', (threshold, expected) => {
    expect(getPvcThresholdError(threshold)).toBe(expected);
  });
});
