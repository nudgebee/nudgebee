import { validateCron } from '@utils/cron';

export const normalizeCron = (expression: string): string => expression.trim().split(/\s+/).join(' ');

// Five fields only: the optimizer's parser has no CRON_TZ= prefix, and a blank cron saves as the hourly default.
export const getCronError = (expression: string): string => {
  const cron = normalizeCron(expression);
  if (!cron) return '';
  if (cron.split(' ').length !== 5) return 'Invalid cron expression: use five fields (minute hour day-of-month month day-of-week)';
  const { valid, error } = validateCron(cron);
  return valid ? '' : `Invalid cron expression: ${error}`;
};
