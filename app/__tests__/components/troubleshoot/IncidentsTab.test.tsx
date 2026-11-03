import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import IncidentsTab from '@components/troubleshoot/IncidentsTab';
import apiTriage from '@api1/triage';

jest.mock('next/router', () => ({ useRouter: () => ({ query: { accountIds: 'a1,a2' } }) }));
jest.mock('@api1/triage', () => ({ __esModule: true, default: { listIncidents: jest.fn() } }));

const listIncidents = apiTriage.listIncidents as jest.Mock;

const incident = {
  id: 'i1',
  cloud_account_id: 'a1',
  status: 'quiet',
  title: 'Pod has been in a non-ready state: notifications',
  started_at: '2026-10-31T13:42:00Z',
  closed_at: null,
  analysis: null,
  merged_from: [],
  members: [
    {
      incident_id: 'i1',
      member_key: 'kubepodnotready|nudgebee|notifications',
      alert_name: 'KubePodNotReady',
      title: 'Pod has been in a non-ready state',
      subject: 'notifications',
      is_chronic: false,
      firing_count: 3,
      first_seen_at: '',
      last_seen_at: '',
    },
    {
      incident_id: 'i1',
      member_key: 'flap|nudgebee|cubeapm',
      alert_name: 'Flap',
      title: '',
      subject: 'cubeapm',
      is_chronic: true,
      firing_count: 2,
      first_seen_at: '',
      last_seen_at: '',
    },
  ],
};

describe('IncidentsTab', () => {
  beforeEach(() => listIncidents.mockReset());

  it('shows each incident with its state and members', async () => {
    listIncidents.mockResolvedValue([incident]);
    render(<IncidentsTab />);
    expect(await screen.findByText(incident.title)).toBeTruthy();
    expect(listIncidents).toHaveBeenCalledWith({ cloud_account_ids: ['a1', 'a2'] });
    expect(screen.getByText('Quiet, recovery not confirmed')).toBeTruthy();
    expect(screen.getByText('2 alerts, 5 firings')).toBeTruthy();
    fireEvent.click(screen.getByRole('button'));
    expect(screen.getByText(/Pod has been in a non-ready state on notifications, 3 firings/)).toBeTruthy();
    expect(screen.getByText(/Flap on cubeapm, 2 firings, fires often/)).toBeTruthy();
  });

  it('shows the analysis sections when one exists', async () => {
    const member = (key: string, alert: string, subject: string) => ({
      incident_id: 'i1',
      member_key: key,
      alert_name: alert,
      title: '',
      subject,
      is_chronic: false,
      firing_count: 1,
      first_seen_at: '',
      last_seen_at: '',
    });
    listIncidents.mockResolvedValue([
      {
        ...incident,
        members: [member('a', 'PullFailed', 'api'), member('b', 'Restart', 'db'), member('c', 'Memory', 'cache'), member('d', 'Late', 'x')],
        analysis: {
          cause: 'Key denied by policy',
          began_at: '',
          confidence: 'likely',
          members: [
            { member_key: 'a', alert_name: 'PullFailed', subject: 'api', verdict: 'proven', reason: 'same deny', old_report: false },
            { member_key: 'b', alert_name: 'Restart', subject: 'db', verdict: 'possibly_related', reason: '', old_report: true },
            { member_key: 'c', alert_name: 'Memory', subject: 'cache', verdict: 'not_part', reason: 'own limit', old_report: false },
            { member_key: 'd', alert_name: 'Late', subject: 'x', verdict: 'not_judged', reason: '', old_report: false },
          ],
          other_problems: ['Cache memory limit too low'],
          conflicts: ['Two reports blame the proxy'],
        },
      },
    ]);
    render(<IncidentsTab />);
    fireEvent.click(await screen.findByRole('button'));
    expect(screen.getByText(/Key denied by policy/)).toBeTruthy();
    expect(screen.getByText('Likely cause:')).toBeTruthy();
    ['Proven', 'Possibly related', 'Not part of this incident', 'Not judged', 'Other problems found', 'Reports disagree'].forEach((t) =>
      expect(screen.getByText(t)).toBeTruthy()
    );
    expect(screen.getByText(/Restart on db \(cause last time\)/)).toBeTruthy();
  });

  it('lists a member the analysis has not seen as not judged, and what was merged in', async () => {
    listIncidents.mockResolvedValue([
      {
        ...incident,
        merged_from: [{ title: 'Pods not ready on web', reason: 'same denied key' }],
        analysis: {
          cause: 'Key denied by policy',
          began_at: '',
          confidence: 'likely',
          members: [
            {
              member_key: 'kubepodnotready|nudgebee|notifications',
              alert_name: 'KubePodNotReady',
              subject: 'notifications',
              verdict: 'proven',
              reason: '',
              old_report: false,
            },
          ],
          other_problems: [],
          conflicts: [],
        },
      },
    ]);
    render(<IncidentsTab />);
    fireEvent.click(await screen.findByRole('button'));
    expect(screen.getByText('Not judged')).toBeTruthy();
    expect(screen.getByText(/Flap on cubeapm/)).toBeTruthy();
    expect(screen.getByText('Merged into this incident')).toBeTruthy();
    expect(screen.getByText('Pods not ready on web: same denied key')).toBeTruthy();
  });

  it('says so when there are no incidents', async () => {
    listIncidents.mockResolvedValue([]);
    render(<IncidentsTab />);
    expect(await screen.findByText('No incidents yet.')).toBeTruthy();
  });

  it('says so when loading fails', async () => {
    listIncidents.mockRejectedValue(new Error('boom'));
    render(<IncidentsTab />);
    expect(await screen.findByText('Incidents could not be loaded.')).toBeTruthy();
  });
});
