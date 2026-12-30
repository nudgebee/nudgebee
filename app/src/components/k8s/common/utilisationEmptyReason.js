// The utilisation API sets `note` on a key's result when it knows why that result is
// empty (api-server/services/observability/utilisation_complete.go). Providers write
// their own notes for people ("ScienceLogic SL1 has no per-pod or per-container
// metrics ..."); the fallback ones name the internal key, so those are replaced with a
// plain sentence.
const INTERNAL_NOTE = /does not answer utilisation key|unknown utilisation key/i;

export const SOURCE_DOES_NOT_PROVIDE = "This cluster's metrics source doesn't provide this data.";

/**
 * Why a chart built from `keys` is empty, or '' when it is not empty or the cause is
 * unknown (an empty result with no note: nothing happened in the window).
 * @param {Array<{query_key?: string, payload?: any[], note?: string}>} results
 * @param {string[]} keys
 * @returns {string}
 */
export function utilisationEmptyReason(results, keys) {
  if (!Array.isArray(results) || !Array.isArray(keys) || keys.length === 0) return '';
  const forKeys = keys.map((key) => results.find((r) => r?.query_key === key));
  if (forKeys.some((r) => Array.isArray(r?.payload) && r.payload.length > 0)) return '';
  const notes = forKeys.map((r) => (typeof r?.note === 'string' ? r.note.trim() : '')).filter(Boolean);
  if (notes.length === 0) return '';
  return notes.find((note) => !INTERNAL_NOTE.test(note)) || SOURCE_DOES_NOT_PROVIDE;
}
