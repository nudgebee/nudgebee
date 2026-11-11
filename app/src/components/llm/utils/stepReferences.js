// A `step` source stands for the step that produced it (llm-server ReferenceTypeStep): a
// metrics query Nubi ran. It has no URL. The app knows which step row each source was read
// from, so it stamps that row here and the sources popover opens the step's Tool Details
// (the query, its chart and the raw response) — which works for every provider and account
// type, where a page link does not.
export const STEP_REFERENCE = 'step';

export const isStepReference = (ref) => ref?.type === STEP_REFERENCE;

// Stored references are parsed JSON; anything but a list is treated as no sources.
const asList = (refs) => (Array.isArray(refs) ? refs : []);

// The row a step source was read from, unless it already carries one.
export const withStepRowIds = (refs, rowId) =>
  asList(refs).map((ref) => (rowId && isStepReference(ref) && !ref.rowId ? { ...ref, rowId: String(rowId) } : ref));

// Links and files are one source per URL; steps are one per query, so a query Nubi ran
// again counts once.
export const referenceKey = (ref) => (isStepReference(ref) ? `step:${ref.query ?? ''}` : ref?.url);

// One entry per key, in first-seen order. A repeated step keeps its last run, which is the
// one the answer was written from.
export const uniqueReferences = (refs) => {
  const byKey = new Map();
  asList(refs).forEach((ref) => {
    const key = referenceKey(ref);
    if (!byKey.has(key) || isStepReference(ref)) {
      byKey.set(key, ref);
    }
  });
  return [...byKey.values()];
};

// A row's own sources popover leaves out the step source that points at that row: it
// would open the step already shown. An agent row keeps its sub-steps' sources.
export const withoutOwnStepReference = (refs, rowId) =>
  asList(refs).filter((ref) => !(isStepReference(ref) && rowId != null && String(ref.rowId) === String(rowId)));
