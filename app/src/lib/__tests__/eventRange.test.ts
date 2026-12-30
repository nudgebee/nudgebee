import { activeInRangeClause } from '@lib/eventRange';

describe('activeInRangeClause', () => {
  it('keeps rows created in the range, or still firing and re-sent since it began', () => {
    expect(activeInRangeClause(new Date('2026-11-18T00:00:00.000Z'), '2026-11-19T00:00:00.000Z')).toEqual({
      _or: [
        { _and: [{ created_at: { _gte: '2026-11-18T00:00:00.000Z' } }, { created_at: { _lte: '2026-11-19T00:00:00.000Z' } }] },
        {
          status: { _eq: 'FIRING' },
          created_at: { _lt: '2026-11-18T00:00:00.000Z' },
          last_seen_at: { _gte: '2026-11-18T00:00:00.000Z' },
        },
      ],
    });
  });
});
