import { safeJSONParse } from 'src/utils/common';

export const asJsonArray = (value) => {
  if (Array.isArray(value)) {
    return value;
  }
  const parsed = safeJSONParse(value);
  return Array.isArray(parsed) ? parsed : [];
};

/**
 * What the Application cell of a fingerprint-grouped (Unique view) row names.
 *
 * A pod alert carries the pod in subject_name, so the distinct subject_name
 * count is pods (replicas, pods from a new rollout), not workloads. The row is
 * named by the workload (subject_owner, which falls back to subject_name), and
 * the pod/resource count is reported beside it.
 *
 * @returns {{ name?: string, namespace?: string, ownerCount: number, subjectCount: number }}
 */
export const uniqueEventSubject = (group) => {
  const owners = asJsonArray(group.distinct_subject_owner).filter(Boolean);
  const names = asJsonArray(group.distinct_subject_name).filter(Boolean);
  const namespaces = asJsonArray(group.distinct_subject_namespace).filter(Boolean);
  return {
    name: owners.length > 1 ? undefined : owners[0] ?? names[0],
    namespace: namespaces.length === 1 ? namespaces[0] : undefined,
    ownerCount: owners.length,
    subjectCount: Number(group.count_subject_name) || 0,
  };
};

/**
 * The cell's text for a Unique-view row: its title line, and an
 * "N pods affected" / "N resources affected" line when it spans several.
 */
export const uniqueEventSubjectLabels = ({ name, ownerCount = 0, subjectCount = 0 }, isK8s) => {
  const unit = isK8s ? 'pods' : 'resources';
  if (ownerCount > 1) {
    return {
      title: `${ownerCount} ${isK8s ? 'workloads' : 'resources'}`,
      affected: subjectCount > ownerCount ? `${subjectCount} ${unit} affected` : undefined,
    };
  }
  return { title: name, affected: subjectCount > 1 ? `${subjectCount} ${unit} affected` : undefined };
};
