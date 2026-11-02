import { createContext, useContext } from 'react';
import { monthLabel, monthNames } from '@api1/spend-windows';

/**
 * The month the Spend tab reads: the current one (`key` null), or a closed one
 * picked from the month filter. Every label that names "this month" reads it
 * from here, so the current month keeps its wording and a closed month names
 * itself.
 */
export interface SpendMonth {
  /** "2026-09"; null for the current month. */
  key: string | null;
  closed: boolean;
  /** The month's and the month before's full names: "September", "August". */
  name: string;
  previousName: string;
  /** "2026-09-30" for a closed month; null for the current one. */
  lastDay: string | null;
  label: {
    spendTitle: string;
    column: string;
    previousColumn: string;
    phrase: string;
    possessive: string;
    vsShort: string;
    vsLong: string;
    samePeriod: string;
    noData: string;
  };
}

export function spendMonth(key: string | null, now: Date = new Date()): SpendMonth {
  if (!key) {
    const names = monthNames(now);
    return {
      key: null,
      closed: false,
      name: names.current,
      previousName: names.last,
      lastDay: null,
      label: {
        spendTitle: 'Spend this month',
        column: 'This month',
        previousColumn: 'Last month',
        phrase: 'this month',
        possessive: "this month's",
        vsShort: 'vs same days',
        vsLong: 'vs same days last month',
        samePeriod: 'Same days last month',
        noData: `No ${names.current} data yet`,
      },
    };
  }
  const [y, m] = key.split('-').map(Number);
  const names = monthNames(new Date(Date.UTC(y, m - 1, 1)));
  const short = monthLabel(key);
  const previous = monthLabel(new Date(Date.UTC(y, m - 2, 1)).toISOString().slice(0, 7));
  return {
    key,
    closed: true,
    name: names.current,
    previousName: names.last,
    lastDay: new Date(Date.UTC(y, m, 0)).toISOString().slice(0, 10),
    label: {
      spendTitle: `Spend in ${short}`,
      column: short,
      previousColumn: previous,
      phrase: `in ${short}`,
      possessive: `${short}'s`,
      vsShort: `vs ${previous}`,
      vsLong: `vs ${previous}`,
      samePeriod: previous,
      noData: `No spend recorded for ${short}`,
    },
  };
}

export const SpendMonthContext = createContext<SpendMonth>(spendMonth(null));

export const useSpendMonth = () => useContext(SpendMonthContext);
