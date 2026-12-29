// The date range of an event list that shows what was going on in the range (#44760).
//
// An alert keeps one row per firing, and that row's created_at is when the firing
// started: its source's repeats update the row and leave created_at alone. A range
// on created_at alone therefore drops an alert that started before the range and is
// still firing: an alert firing since 23 Oct is missing from a Nov 18–19 list.
//
// This clause also keeps such a row when its source delivered it again during the
// range (last_seen_at, written only by deliveries). A FIRING row nothing has re-sent
// since the range began is stale, and stays out.
//
// Only for lists of what was going on, and the counts shown with them. A chart or
// count of firings per period keeps the created_at range: a long firing is one
// firing, at its start.
//
// Push it into an `_and` list in place of the created_at range.
export function activeInRangeClause(start: Date | string, end: Date | string): Record<string, any> {
  const from = typeof start === 'string' ? start : start.toISOString();
  const to = typeof end === 'string' ? end : end.toISOString();
  return {
    _or: [
      { _and: [{ created_at: { _gte: from } }, { created_at: { _lte: to } }] },
      { status: { _eq: 'FIRING' }, created_at: { _lt: from }, last_seen_at: { _gte: from } },
    ],
  };
}
