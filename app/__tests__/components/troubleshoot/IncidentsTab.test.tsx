import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import IncidentsTab, { IncidentAlerts, IncidentMerged, formatDuration } from '@components/troubleshoot/IncidentsTab';
import apiTriage from '@api1/triage';

jest.mock('next/router', () => ({ useRouter: () => ({ query: { accountIds: 'a1,a2', start_time: '1000', end_time: '2000' } }) }));
jest.mock('@api1/triage', () => ({ __esModule: true, default: { listIncidents: jest.fn() } }));
jest.mock('@api1/home', () => ({
  __esModule: true,
  default: { getCloudAccounts: jest.fn().mockResolvedValue([{ id: 'a1', label: 'prod-cluster' }]) },
}));
jest.mock('@api1/user', () => ({ __esModule: true, default: { getUserPreferencesTablePageSize: () => 20 } }));
// The table itself is shared and tested on its own; this stand-in renders every cell, and
// a full-width line (section header, "Show N more") through the caller's row component.
jest.mock('@shared/tables/CustomTable', () => {
  const Cells = ({ row }: any) => (
    <tr>
      {row.map((c: any, j: number) => (
        <td key={j}>{c.component}</td>
      ))}
    </tr>
  );
  return {
    __esModule: true,
    ExpandableTableRow: Cells,
    default: ({ tableData, emptyStateText, rowComponent: Row = Cells }: any) => (
      <div>
        {tableData.length === 0 ? (
          emptyStateText
        ) : (
          <table>
            <tbody>
              {tableData.map((row: any[], i: number) => (
                <Row key={i} row={row} itemNo={i} />
              ))}
            </tbody>
          </table>
        )}
      </div>
    ),
  };
});
// The alert table looks up each alert's source severity and state.
jest.mock('@lib/HttpService', () => ({ queryGraphQL: jest.fn(() => new Promise(() => undefined)) }));

const listIncidents = apiTriage.listIncidents as jest.Mock;

const member = (over: Record<string, unknown> = {}) => ({
  incident_id: 'i1',
  member_key: 'kubepodnotready|nudgebee|notifications',
  alert_name: 'KubePodNotReady',
  title: 'Pod has been in a non-ready state',
  subject: 'notifications',
  is_chronic: false,
  firing_count: 3,
  first_seen_at: '2026-10-31T13:42:00Z',
  last_seen_at: '2026-10-31T14:00:00Z',
  merged_from_incident_id: '',
  event_id: 'e1',
  score: 72,
  priority: 'P1',
  workload: 'notifications',
  namespace: 'nudgebee',
  investigated: true,
  ...over,
});

const incident: any = {
  id: 'i1',
  cloud_account_id: 'a1',
  status: 'closed',
  title: 'Pod has been in a non-ready state: notifications',
  started_at: '2026-10-31T13:00:00Z',
  closed_at: '2026-10-31T14:10:00Z',
  analysis: null,
  score: 72,
  priority: 'P1',
  priority_member_key: 'kubepodnotready|nudgebee|notifications',
  priority_basis: 'members',
  workload: 'notifications',
  namespace: 'nudgebee',
  last_seen_at: '2026-10-31T14:00:00Z',
  merged_from: [],
  members: [
    member(),
    member({
      member_key: 'flap|nudgebee|cubeapm',
      alert_name: 'Flap',
      title: '',
      subject: 'cubeapm',
      is_chronic: true,
      firing_count: 2,
      event_id: 'e2',
      investigated: false,
      score: 90,
      priority: 'P0',
    }),
  ],
};

const listed = (incidents: any[], counts = { open_count: 0, closed_count: incidents.length }) => ({ incidents, total: incidents.length, ...counts });

describe('IncidentsTab', () => {
  beforeEach(() => listIncidents.mockReset());

  it('asks for the page window, most urgent first, and shows each incident', async () => {
    listIncidents.mockResolvedValue(listed([incident]));
    render(<IncidentsTab />);
    expect(await screen.findByText(incident.title)).toBeTruthy();
    expect(listIncidents).toHaveBeenCalledWith({
      cloud_account_ids: ['a1', 'a2'],
      start_time: 1000,
      end_time: 2000,
      status: '',
      priorities: [],
      search: '',
      sort: 'priority',
      limit: 20,
      offset: 0,
    });
    expect(screen.getByText('P1')).toBeTruthy();
    expect(screen.getByText('Closed')).toBeTruthy();
    expect(screen.getByText('lasted 1h 10m')).toBeTruthy();
    expect(screen.getByText('2 alerts')).toBeTruthy();
    expect(screen.getByText('5 firings')).toBeTruthy();
    expect(screen.getByText('Priority from Pod has been in a non-ready state on notifications')).toBeTruthy();
    await waitFor(() => expect(screen.getByText('notifications · acc: prod-cluster · ns: nudgebee')).toBeTruthy());
    expect(screen.getByText('View Analysis').closest('a')?.getAttribute('href')).toBe('/investigate?id=e1&accountId=a1');
    expect(screen.getByText('All 1')).toBeTruthy();
  });

  it('says when the priority comes from an alert the analysis proved part of the problem', async () => {
    listIncidents.mockResolvedValue(listed([{ ...incident, priority_basis: 'proven' }]));
    render(<IncidentsTab />);
    expect(await screen.findByText('Priority from Pod has been in a non-ready state on notifications (proven part of this problem)')).toBeTruthy();
  });

  it('filters by status from the toggle', async () => {
    listIncidents.mockResolvedValue(listed([incident], { open_count: 2, closed_count: 1 }));
    render(<IncidentsTab />);
    fireEvent.click(await screen.findByText('Open 2'));
    await waitFor(() => expect(listIncidents).toHaveBeenLastCalledWith(expect.objectContaining({ status: 'open', offset: 0 })));
  });

  it('says so when there are no incidents', async () => {
    listIncidents.mockResolvedValue(listed([]));
    render(<IncidentsTab />);
    expect(await screen.findByText('No incidents in this time range')).toBeTruthy();
  });

  it('says so when loading fails', async () => {
    listIncidents.mockRejectedValue(new Error('boom'));
    render(<IncidentsTab />);
    expect(await screen.findByText('Incidents could not be loaded.')).toBeTruthy();
  });
});

describe('IncidentAlerts', () => {
  it('lists every alert with its priority and a link when there is no analysis', () => {
    render(<IncidentAlerts incident={incident} />);
    expect(screen.getByText('Cause not analysed yet.')).toBeTruthy();
    expect(screen.getByText('Pod has been in a non-ready state on notifications')).toBeTruthy();
    expect(screen.getByText('Flap on cubeapm')).toBeTruthy();
    expect(screen.getByText('FIRES OFTEN')).toBeTruthy();
    expect(screen.getByText('P0')).toBeTruthy();
    expect(screen.getByText('Investigate').closest('a')?.getAttribute('href')).toBe('/investigate?id=e2&accountId=a1');
  });

  it('groups the alerts by the analysis verdict', () => {
    const m = (key: string, alert: string, subject: string) => member({ member_key: key, alert_name: alert, title: '', subject, event_id: key });
    render(
      <IncidentAlerts
        incident={{
          ...incident,
          members: [m('a', 'PullFailed', 'api'), m('b', 'Restart', 'db'), m('c', 'Memory', 'cache'), m('d', 'Late', 'x')],
          analysis: {
            cause: 'Key denied by policy',
            began_at: '',
            confidence: 'likely',
            members: [
              { member_key: 'a', alert_name: 'PullFailed', subject: 'api', verdict: 'proven', reason: 'same deny', old_report: false },
              { member_key: 'b', alert_name: 'Restart', subject: 'db', verdict: 'possibly_related', reason: '', old_report: true },
              { member_key: 'c', alert_name: 'Memory', subject: 'cache', verdict: 'not_part', reason: 'own limit', old_report: false },
            ],
            other_problems: ['Cache memory limit too low'],
            conflicts: ['Two reports blame the proxy'],
          },
        }}
      />
    );
    expect(screen.getByText('Likely cause:')).toBeTruthy();
    expect(screen.getByText(/Key denied by policy/)).toBeTruthy();
    ['Proven part of this problem', 'Possibly related', 'Not part of this incident', 'Not judged yet', 'Reports disagree:'].forEach((t) =>
      expect(screen.getByText(t)).toBeTruthy()
    );
    // An analysis stored before problems carried their alerts still names them.
    expect(screen.getByTestId('incident-unlinked-problems').textContent).toContain('Cache memory limit too low');
    expect(screen.getByText('same deny')).toBeTruthy();
    expect(screen.getByText('(judged from a report older than this incident)')).toBeTruthy();
  });

  it('lists the alerts of another problem under it, not under the verdicts', () => {
    const m = (key: string, alert: string) => member({ member_key: key, alert_name: alert, title: '', subject: key, event_id: key });
    const v = (key: string, verdict: string) => ({ member_key: key, alert_name: '', subject: key, verdict, reason: '', old_report: false });
    render(
      <IncidentAlerts
        incident={{
          ...incident,
          members: [m('a', 'PullFailed'), m('b', 'Restart'), m('c', 'Memory')],
          analysis: {
            cause: 'Key denied',
            began_at: '',
            confidence: 'likely',
            members: [v('a', 'proven'), v('b', 'possibly_related'), v('c', 'not_part')],
            other_problems: ['Cache limit too low'],
            other_problem_alerts: [{ title: 'Cache limit too low', member_keys: ['c', 'a'] }],
            conflicts: [],
          },
        }}
      />
    );
    const sections = screen.getAllByTestId('alerts-table-section').map((el) => el.textContent);
    // 'a' is proven, so it stays there; 'c' moves under the problem; no empty sections.
    expect(sections).toEqual(['Proven part of this problem · 1', 'Possibly related · 1', 'Another problem: Cache limit too low · 1']);
    expect(screen.queryByTestId('incident-unlinked-problems')).toBeNull();
  });

  it('shows five alerts of a section, then the rest on request', () => {
    const members = Array.from({ length: 7 }, (_, i) => member({ member_key: `k${i}`, title: `Alert ${i}`, subject: 's', event_id: `e${i}` }));
    render(<IncidentAlerts incident={{ ...incident, members }} />);
    expect(screen.queryByText('Alert 5 on s')).toBeNull();
    fireEvent.click(screen.getByText('Show 2 more'));
    expect(screen.getByText('Alert 6 on s')).toBeTruthy();
  });
});

const mergedIn: any = {
  ...incident,
  merged_from: [{ id: 'm1', title: 'Pods not ready on web', reason: 'same denied key', merged_at: '2026-10-31T13:30:00Z' }],
  members: [incident.members[0], { ...incident.members[1], merged_from_incident_id: 'm1' }],
};

describe('IncidentMerged', () => {
  it('names what was merged in, why, and how many alerts it brought, and says so when nothing was', () => {
    const { rerender } = render(<IncidentMerged incident={incident} />);
    expect(screen.getByText('No incident was merged into this one.')).toBeTruthy();
    rerender(<IncidentMerged incident={mergedIn} />);
    expect(screen.getByText('Pods not ready on web')).toBeTruthy();
    expect(screen.getByText('same denied key ·')).toBeTruthy();
    expect(screen.getByText('brought 1 alert ·')).toBeTruthy();
    expect(screen.getByText('merged')).toBeTruthy();
  });
});

describe('merges on the alert list and the row', () => {
  it('marks only the alert that came in with the merged incident', () => {
    render(<IncidentAlerts incident={mergedIn} />);
    expect(screen.getAllByText('Came in with merged incident: Pods not ready on web')).toHaveLength(1);
  });

  it('counts merged incidents on the row', async () => {
    listIncidents.mockResolvedValue(listed([mergedIn]));
    render(<IncidentsTab />);
    expect(await screen.findByText('1 incident merged in')).toBeTruthy();
  });

  it('drops a closing full stop before naming the resource', () => {
    render(<IncidentAlerts incident={{ ...incident, members: [member({ title: 'Job failed to complete.', subject: 'k6-p429' })] }} />);
    expect(screen.getByText('Job failed to complete on k6-p429')).toBeTruthy();
  });
});

describe('formatDuration', () => {
  it.each([
    [25 * 60000, '25m'],
    [70 * 60000, '1h 10m'],
    [120 * 60000, '2h'],
    [51 * 3600000, '2d 3h'],
  ])('%d ms is %s', (ms, text) => expect(formatDuration(ms)).toBe(text));
});
