import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import '@testing-library/jest-dom';
import TriageScore from '@components/common/widgets/TriageScore';

jest.mock('@utils/colors');
jest.mock('@api1/triage', () => ({ __esModule: true, default: { classifyEvent: jest.fn() } }));
jest.mock('@shared/snackbarService', () => ({ snackbar: { error: jest.fn(), success: jest.fn() } }));

// A maintenance window only pauses notifications; the score itself comes from the normal path.
const paused = {
  scoring_path: 'llm_verdict',
  reasoning: 'Disk pressure on a production node',
  maintenance_rule_id: 'r1',
  maintenance_rule_name: 'Site X patching',
  maintenance_window: 'Sun 02:00–06:00 Asia/Dubai',
  notifications_paused: true,
  policy_status: 'ok',
  policy_applies: true,
  policy_level: 'P1',
};

const openBreakdown = (score: string) => fireEvent.mouseEnter(screen.getByText(score));

describe('TriageScore breakdown — maintenance window', () => {
  it('shows the notifications-paused line next to the normal breakdown and policy note', () => {
    render(<TriageScore score={85} priority='P1' scoreFactors={paused} />);
    expect(screen.queryByTestId('score-corrected-icon')).not.toBeInTheDocument();

    openBreakdown('85');

    expect(screen.getByTestId('triage-maintenance-note')).toHaveTextContent(
      'Notifications paused: maintenance window — Site X patching (Sun 02:00–06:00 Asia/Dubai)'
    );
    expect(screen.getByTestId('triage-policy-note')).toHaveTextContent('Set by your triage policy · P1 High');
    expect(screen.getByText('Disk pressure on a production node')).toBeInTheDocument();
    expect(screen.queryByText(/Priority band/)).not.toBeInTheDocument();
  });

  it('keeps the human-correction view and still says notifications are paused', () => {
    render(<TriageScore score={80} priority='P0' scoreFactors={{ ...paused, authority: 'human:class', scoring_path: 'human_override' }} />);
    expect(screen.getByTestId('score-corrected-icon')).toBeInTheDocument();

    openBreakdown('80');

    expect(screen.getByText(/Corrected by a human/)).toBeInTheDocument();
    expect(screen.getByTestId('triage-maintenance-note')).toBeInTheDocument();
  });

  it('shows no maintenance line when notifications are not paused', () => {
    render(<TriageScore score={85} priority='P1' scoreFactors={{ ...paused, notifications_paused: false }} />);
    openBreakdown('85');
    expect(screen.queryByTestId('triage-maintenance-note')).not.toBeInTheDocument();
  });
});
