import apiKubernetes from '@api1/kubernetes';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  ...jest.requireActual('@lib/HttpService'),
  queryGraphQL: jest.fn(),
}));

const mockQuery = queryGraphQL as jest.Mock;

// The query engine truncates a grouped datetime column to the day unless the request
// names a unit. Callers that need the time (the investigation panel's first/latest
// firing) pass a column transformation; everyone else must get the old query.
describe('apiKubernetes.getK8sEventGroupings column transformations', () => {
  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({ data: { data: { event_groupings: { rows: [] }, event_groupings_aggregate: { rows: [] } } } });
  });

  const listCall = () => {
    const query: string = mockQuery.mock.calls[0][0];
    return query.slice(query.indexOf('event_groupings: '), query.indexOf('event_groupings_aggregate:'));
  };

  it('adds the transformation to the list query only', async () => {
    await apiKubernetes.getK8sEventGroupings(
      1,
      0,
      { account_id: 'acc-1', fingerprint: 'fp-1' },
      ['id', 'status', 'starts_at'],
      ['id', 'status', 'starts_at'],
      { name: 'starts_at', order: 'desc' },
      [{ name: 'starts_at', expr: 'date_unit', args: ['second'] }]
    );

    expect(listCall()).toContain('column_transformations:[{name:"starts_at",expr:"date_unit",args:["second"]}]');
    expect(mockQuery.mock.calls[0][0]).not.toContain('__COLUMN_TRANSFORMATIONS__');
  });

  it('leaves the query unchanged when none is given', async () => {
    await apiKubernetes.getK8sEventGroupings(1, 0, { account_id: 'acc-1', fingerprint: 'fp-1' }, ['id'], ['id']);

    expect(listCall()).not.toContain('column_transformations');
    expect(mockQuery.mock.calls[0][0]).not.toContain('__COLUMN_TRANSFORMATIONS__');
  });
});

// A group's rank and source severity are those of its newest event — what its row
// shows. Triage re-scores an issue while it keeps firing, so a filter that matched
// any event of the group listed the issue under every rank it had passed through,
// and the per-rank lists added up to more rows than the unfiltered list.
describe('apiKubernetes.getK8sEventGroupings rank and severity filters', () => {
  const GROUP_BY = ['tenant_id', 'account_id', 'fingerprint'];

  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({ data: { data: { event_groupings: { rows: [] }, event_groupings_aggregate: { rows: [] } } } });
  });

  const fullQuery = (): string => mockQuery.mock.calls[0][0];
  const listCall = () => fullQuery().slice(fullQuery().indexOf('event_groupings: '), fullQuery().indexOf('event_groupings_aggregate:'));
  const countCall = () => fullQuery().slice(fullQuery().indexOf('event_groupings_aggregate:'));

  it('filters groups on their newest event instead of events on their own rank', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', nb_priority: 'P2' }, GROUP_BY, [...GROUP_BY, 'latest_computed_priority']);

    expect(listCall()).toContain('where:{account_id:{_eq:"acc-1"}}, having:{latest_computed_priority:{_eq:"P2"}},');
    expect(fullQuery()).not.toContain('__HAVING__');
  });

  it('matches either rank for the P0-P1 urgent band the Troubleshoot analytics drill-down opens', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', nb_priority: 'P0,P1' }, GROUP_BY, GROUP_BY);

    expect(listCall()).toContain('having:{latest_computed_priority:{_in:["P0","P1"]}},');
  });

  it('counts the groups that pass the filter, so the total matches the rows', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', nb_priority: 'P2', latest_priority: 'HIGH' }, GROUP_BY, GROUP_BY);

    const having = 'having:{latest_computed_priority:{_eq:"P2"},latest_priority:{_eq:"HIGH"}},';
    expect(listCall()).toContain(having);
    expect(countCall()).toContain(`${having} group_by:["latest_computed_priority","latest_priority"]`);
    expect(countCall()).toContain('args: ["tenant_id","account_id","fingerprint"]');
    expect(countCall()).toContain('columns:["latest_computed_priority","latest_priority","event_count"]');
  });

  it('reads a filtered total with no matching group as zero', async () => {
    const none = await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', nb_priority: 'P0' }, GROUP_BY, GROUP_BY);
    expect(none.data.event_groupings_aggregate.aggregate.count).toBe(0);

    mockQuery.mockResolvedValue({ data: { data: { event_groupings: { rows: [] }, event_groupings_aggregate: { rows: [{ event_count: 7 }] } } } });
    const some = await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', nb_priority: 'P2' }, GROUP_BY, GROUP_BY);
    expect(some.data.event_groupings_aggregate.aggregate.count).toBe(7);
  });

  it('leaves both queries as they were when neither filter is set', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', priority: 'HIGH' }, GROUP_BY, GROUP_BY);

    expect(fullQuery()).not.toContain('having');
    expect(listCall()).toContain('where:{account_id:{_eq:"acc-1"},priority:{_eq:"HIGH"}}, group_by:["tenant_id","account_id","fingerprint"]');
    expect(countCall()).toContain(
      'group_by:[], column_transformations:[{name: "event_count", expr: "distinct", args: ["tenant_id","account_id","fingerprint"]}], columns:["event_count"]'
    );
  });
});

// The Triage Inbox search (#41158) filters the events a group is built from, in
// both the list and the count, so the total matches the rows shown.
describe('apiKubernetes.getK8sEventGroupings search', () => {
  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({ data: { data: { event_groupings: { rows: [] }, event_groupings_aggregate: { rows: [] } } } });
  });

  const fullQuery = (): string => mockQuery.mock.calls[0][0];
  const listCall = () => fullQuery().slice(fullQuery().indexOf('event_groupings: '), fullQuery().indexOf('event_groupings_aggregate:'));
  const countCall = () => fullQuery().slice(fullQuery().indexOf('event_groupings_aggregate:'));

  it('matches title, resource and alert name in the list and the count', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', search: 'web-01' }, ['fingerprint'], ['fingerprint']);

    const clause = '_and:[{_or:[{title:{_ilike:"%web-01%"}},{subject_name:{_ilike:"%web-01%"}},{aggregation_key:{_ilike:"%web-01%"}}]}]';
    expect(listCall()).toContain(clause);
    expect(countCall()).toContain(clause);
  });

  it('adds nothing for blank search text', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', search: '  ' }, ['fingerprint'], ['fingerprint']);

    expect(fullQuery()).not.toContain('_ilike');
  });
});

// Triage Inbox incident fold: an incident row lists its alerts by incident id, and the
// grouped view drops rows filed under another alert's group (a having on the group).
describe('apiKubernetes.getK8sEventGroupings incident fold params', () => {
  const GROUP_BY = ['tenant_id', 'account_id', 'fold_key'];

  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({ data: { data: { event_groupings: { rows: [] }, event_groupings_aggregate: { rows: [{ event_count: 3 }] } } } });
  });

  const fullQuery = (): string => mockQuery.mock.calls[0][0];

  it('filters to one incident by id', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', incident_id: 'inc-1' }, GROUP_BY, GROUP_BY);
    expect(fullQuery()).toContain('incident_id:{_eq:"inc-1"}');
  });

  it('hides group children with a having the total counts the same way', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', hide_grouped_children: 'fold' }, GROUP_BY, GROUP_BY);
    const q = fullQuery();
    expect(q).toContain('having:{fold_hidden_child:{_eq:false}},');
    expect(q.slice(q.indexOf('event_groupings_aggregate:'))).toContain('group_by:["fold_hidden_child"]');
  });

  it('hides group children without the incident lookup when incidents are not folded', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', hide_grouped_children: 'group' }, GROUP_BY, GROUP_BY);
    expect(fullQuery()).toContain('having:{group_hidden_child:{_eq:false}},');
    expect(fullQuery()).not.toContain('fold_hidden_child');
  });

  it('filters the priority a folded row shows, not its newest event', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', nb_priority: 'P0,P1', priority_by_row: true }, GROUP_BY, GROUP_BY);
    expect(fullQuery()).toContain('having:{row_priority:{_in:["P0","P1"]}},');
    expect(fullQuery()).not.toContain('latest_computed_priority');
  });

  it('leaves the query unchanged when neither is asked for', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1' }, GROUP_BY, GROUP_BY);
    expect(fullQuery()).not.toContain('fold_hidden_child');
    expect(fullQuery()).not.toContain('incident_id');
  });
});

// #44760: an alert keeps one row per firing with created_at = its start, so a list
// filtered on created_at alone dropped an alert that started before the range and is
// still firing. Lists that show what was going on in the range ask for active_in_range;
// charts and counts of firings per period keep the created_at range.
describe('apiKubernetes.getK8sEventGroupings active_in_range', () => {
  const start = new Date('2026-11-18T00:00:00.000Z');
  const end = new Date('2026-11-19T00:00:00.000Z');
  const ACTIVE =
    '{_or:[{_and:[{created_at:{_gte:"2026-11-18T00:00:00.000Z"}},{created_at:{_lte:"2026-11-19T00:00:00.000Z"}}]},' +
    '{status:{_eq:"FIRING"},created_at:{_lt:"2026-11-18T00:00:00.000Z"},last_seen_at:{_gte:"2026-11-18T00:00:00.000Z"}}]}';

  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({ data: { data: { event_groupings: { rows: [] }, event_groupings_aggregate: { rows: [] } } } });
  });

  const fullQuery = (): string => mockQuery.mock.calls[0][0];
  const listCall = () => fullQuery().slice(fullQuery().indexOf('event_groupings: '), fullQuery().indexOf('event_groupings_aggregate:'));
  const countCall = () => fullQuery().slice(fullQuery().indexOf('event_groupings_aggregate:'));

  it('keeps an alert still firing from before the range, in the list and the count', async () => {
    await apiKubernetes.getK8sEventGroupings(
      20,
      0,
      { account_id: 'acc-1', start_date: start, end_date: end, active_in_range: true },
      ['fingerprint'],
      ['fingerprint']
    );

    expect(listCall()).toContain(`_and:[${ACTIVE}]`);
    expect(countCall()).toContain(`_and:[${ACTIVE}]`);
    expect(fullQuery()).not.toContain('_between');
  });

  it('composes with the search box', async () => {
    await apiKubernetes.getK8sEventGroupings(
      20,
      0,
      { account_id: 'acc-1', start_date: start, end_date: end, active_in_range: true, search: 'disk' },
      ['fingerprint'],
      ['fingerprint']
    );

    expect(listCall()).toContain(`{aggregation_key:{_ilike:"%disk%"}}]},${ACTIVE}]`);
  });

  it('keeps the created_at range for callers that count firings', async () => {
    await apiKubernetes.getK8sEventGroupings(20, 0, { account_id: 'acc-1', start_date: start, end_date: end }, ['created_at'], ['created_at']);

    expect(listCall()).toContain('created_at:{_between:{_gte:"2026-11-18T00:00:00.000Z",_lte:"2026-11-19T00:00:00.000Z"}}');
    expect(fullQuery()).not.toContain('last_seen_at');
  });
});

describe('apiKubernetes.getK8sEventsCount active_in_range', () => {
  const query = { account_id: 'acc-1', startDate: new Date('2026-11-18T00:00:00.000Z'), endDate: new Date('2026-11-19T00:00:00.000Z') };

  beforeEach(() => {
    mockQuery.mockReset();
    mockQuery.mockResolvedValue({ data: { data: { events_aggregate: { rows: [{ count: 1 }] } } } });
  });

  it('counts an alert still firing from before the range when the list asks for it', async () => {
    await apiKubernetes.getK8sEventsCount({ ...query, active_in_range: true });

    const sent: string = mockQuery.mock.calls[0][0];
    expect(sent).toContain('last_seen_at:{_gte:"2026-11-18T00:00:00.000Z"}');
    expect(sent).toContain('{_or:[{_and:[{created_at:{_gte:"2026-11-18T00:00:00.000Z"}}');
  });

  it('keeps the created_at range otherwise', async () => {
    await apiKubernetes.getK8sEventsCount(query);

    const sent: string = mockQuery.mock.calls[0][0];
    expect(sent).toContain('_and:[{created_at:{_gte:"2026-11-18T00:00:00.000Z"}},{created_at:{_lte:"2026-11-19T00:00:00.000Z"}}]');
    expect(sent).not.toContain('last_seen_at');
  });
});
