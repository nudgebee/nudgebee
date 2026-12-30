import { isAuthoredEvidence } from './authoredEvidence';

// A switch shows at most this many choices (ds/Toggle); a bigger group renders as
// separate cards, as it did before groups existed.
export const MAX_GROUP_VARIANTS = 4;

// The key two cards share when they are views of the same thing: the automation
// that wrote them plus the group it named (api-server stamps the automation as
// additional_info.source_workflow). Two automations reusing a group name on one
// event therefore never merge. null for a card that is not in a group.
export const authoredGroupKey = (evidence) => {
  if (!isAuthoredEvidence(evidence)) return null;
  const group = evidence?.additional_info?.group;
  if (typeof group !== 'string' || group.trim() === '') return null;
  return `${evidence?.additional_info?.source_workflow?.workflow_id ?? ''}|${group}`;
};

// planAuthoredGroups decides, from the event's evidence list, which cards are shown
// together. firstOf maps the index of a group's first card to the indices of all of
// its cards, in the event's order; laterMember holds the other indices, which the
// page skips because the group's card already holds them.
export const planAuthoredGroups = (evidences) => {
  const byKey = new Map();
  (Array.isArray(evidences) ? evidences : []).forEach((evidence, index) => {
    const key = authoredGroupKey(evidence);
    if (key === null) return;
    if (!byKey.has(key)) byKey.set(key, []);
    byKey.get(key).push(index);
  });

  const firstOf = new Map();
  const laterMember = new Set();
  for (const indices of byKey.values()) {
    if (indices.length < 2 || indices.length > MAX_GROUP_VARIANTS) continue;
    firstOf.set(indices[0], indices);
    indices.slice(1).forEach((index) => laterMember.add(index));
  }
  return { firstOf, laterMember };
};
