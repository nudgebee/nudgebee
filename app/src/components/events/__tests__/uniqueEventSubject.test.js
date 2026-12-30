import { uniqueEventSubject, uniqueEventSubjectLabels } from '../uniqueEventSubject';

/*
 * The Unique view folds one issue's firings into a row. A pod alert names the
 * pod, so several pods of one workload must read as that workload with a pod
 * count — not as "N workloads" (#44470).
 */

describe('uniqueEventSubject', () => {
  it('names one workload spanning several pods by the workload, with its namespace', () => {
    const subject = uniqueEventSubject({
      distinct_subject_owner: '["orders-api"]',
      distinct_subject_name: '["orders-api-5ccff67fbb-zqxg6","orders-api-75b7488897-ggx56","orders-api-75b7488897-qv9wj"]',
      distinct_subject_namespace: '["shop"]',
      count_subject_name: 3,
    });
    expect(subject).toEqual({ name: 'orders-api', namespace: 'shop', ownerCount: 1, subjectCount: 3 });
    expect(uniqueEventSubjectLabels(subject, true)).toEqual({ title: 'orders-api', affected: '3 pods affected' });
  });

  it('shows no count line for an issue on a single pod', () => {
    const subject = uniqueEventSubject({
      distinct_subject_owner: '["checkout-worker"]',
      distinct_subject_name: '["checkout-worker-5854696586-xzjws"]',
      distinct_subject_namespace: '["shop"]',
      count_subject_name: 1,
    });
    expect(uniqueEventSubjectLabels(subject, true)).toEqual({ title: 'checkout-worker', affected: undefined });
  });

  it('names a cloud resource and counts resources, not pods', () => {
    const one = uniqueEventSubject({
      distinct_subject_owner: '["orders-db-cluster"]',
      distinct_subject_name: '["orders-db-cluster"]',
      distinct_subject_namespace: '["AmazonRDS"]',
      count_subject_name: 1,
    });
    expect(one.namespace).toBe('AmazonRDS');
    expect(uniqueEventSubjectLabels(one, false)).toEqual({ title: 'orders-db-cluster', affected: undefined });

    const many = uniqueEventSubject({ distinct_subject_owner: '["web-asg"]', distinct_subject_name: '["i-1","i-2"]', count_subject_name: 2 });
    expect(uniqueEventSubjectLabels(many, false)).toEqual({ title: 'web-asg', affected: '2 resources affected' });
  });

  it('counts workloads only when the issue really spans several, and drops a namespace that differs', () => {
    const subject = uniqueEventSubject({
      distinct_subject_owner: '["api","worker"]',
      distinct_subject_name: '["api-1","api-2","worker-1"]',
      distinct_subject_namespace: '["a","b"]',
      count_subject_name: 3,
    });
    expect(subject.name).toBeUndefined();
    expect(subject.namespace).toBeUndefined();
    expect(uniqueEventSubjectLabels(subject, true)).toEqual({ title: '2 workloads', affected: '3 pods affected' });
    expect(uniqueEventSubjectLabels({ ownerCount: 2, subjectCount: 2 }, false)).toEqual({ title: '2 resources', affected: undefined });
  });

  it('falls back to the subject name when no owner column came back', () => {
    const subject = uniqueEventSubject({ distinct_subject_name: '["node-1"]', count_subject_name: 1 });
    expect(subject.name).toBe('node-1');
  });
});
