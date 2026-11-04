import { getCronError, normalizeCron } from '@components/autopilot/form/cronValidation';

describe('normalizeCron', () => {
  it.each([
    ['0 20  * * *', '0 20 * * *'],
    ['0 20 * * * ', '0 20 * * *'],
    [' 0 20 * * *', '0 20 * * *'],
    ['0\t20 * *   *', '0 20 * * *'],
    ['   ', ''],
  ])('%j', (input, expected) => {
    expect(normalizeCron(input)).toBe(expected);
  });
});

describe('getCronError', () => {
  it.each(['0 20 * * *', '0 20  * * *', ' 0 20 * * * ', '0 9,23 * * *', '*/15 * * * *', '0 0 * * MON', '', '   '])('accepts %j', (cron) => {
    expect(getCronError(cron)).toBe('');
  });

  it.each(['* * * * * *', '* * * *', '@daily', '@every 1h', 'TZ=UTC 0 9 * * *'])('asks for five fields for %j', (cron) => {
    expect(getCronError(cron)).toMatch(/use five fields/);
  });

  it.each(['abc def ghi jkl mno', '99 99 99 99 99', '0 25 * * *', '0 0 * * 7', '0 0 31 2 *'])('refuses %j in plain words', (cron) => {
    const error = getCronError(cron);
    expect(error).toMatch(/^Invalid cron expression: /);
    expect(error).not.toMatch(/strconv|parse int/i);
  });
});
