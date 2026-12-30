import { fireEvent, render, screen } from '@testing-library/react';
import ReportSections from '@components/k8s/investigate/cards/ReportSections';

jest.mock('@shared/viewers/MarkDowns', () => ({
  __esModule: true,
  default: ({ data }) => <div data-testid='md'>{data}</div>,
}));

const REPORT = [
  '### 📝 Event Summary',
  '- **Title:** Collector High Latency',
  '### 🔍 Quick Investigation',
  '- **Hurting now:** Yes [Kubectl Execute - E13](#task-E13).',
  '### Causality Chain (Root Cause)',
  '- **Why?** Handlers wait for CLI calls.',
  '- **Root Cause:** Synchronous CLI calls block handlers [Shell Execute - E8](#task-E8).',
  '### 🧭 Next Steps',
  '1. Decouple CLI calls.',
  '### Historical Pattern',
  '- First seen Nov 10.',
].join('\n');

const button = (onClick = jest.fn()) => (
  <button type='button' onClick={onClick}>
    Nubi made these runnable → Remediation
  </button>
);

describe('ReportSections', () => {
  it('opens on the root cause, the short answer and the why, and folds the follow-up questions', () => {
    render(<ReportSections content={REPORT} />);
    expect(screen.getByTestId('investigation-root-cause')).toHaveTextContent(
      '**Root cause:** Synchronous CLI calls block handlers [E8](#task-E8 "Shell Execute - E8").'
    );
    expect(screen.getByText('The short answer')).toBeInTheDocument();
    expect(screen.getByText(/Hurting now/)).toBeInTheDocument();
    expect(screen.getByText('Why did it happen?')).toBeInTheDocument();
    expect(screen.getByText(/Handlers wait for CLI calls/)).toBeInTheDocument();
    expect(screen.getByText('What should we do?')).toBeInTheDocument();
    expect(screen.getByText('Has this happened before?')).toBeInTheDocument();
    expect(screen.queryByText(/Decouple CLI calls/)).not.toBeInTheDocument();
    expect(screen.queryByText(/First seen Nov 10/)).not.toBeInTheDocument();
  });

  it('leaves the event summary out', () => {
    render(<ReportSections content={REPORT} />);
    expect(screen.queryByText(/Event Summary/i)).not.toBeInTheDocument();
    expect(screen.queryByText(/Collector High Latency/)).not.toBeInTheDocument();
  });

  it('shows evidence links as short chips', () => {
    render(<ReportSections content={REPORT} />);
    expect(screen.getByText(/Hurting now/)).toHaveTextContent('[E13](#task-E13 "Kubectl Execute - E13")');
  });

  it('opens a folded question on click', () => {
    render(<ReportSections content={REPORT} />);
    fireEvent.click(screen.getByText('What should we do?'));
    expect(screen.getByText(/Decouple CLI calls/)).toBeInTheDocument();
  });

  it('keeps an opened section open when the text under the same headings changes', () => {
    const { rerender } = render(<ReportSections content={REPORT} />);
    fireEvent.click(screen.getByText('What should we do?'));
    rerender(<ReportSections content={REPORT.replace('Decouple CLI calls.', 'Move CLI calls to a queue.')} />);
    expect(screen.getByText(/Move CLI calls to a queue/)).toBeInTheDocument();
  });

  it('puts the remediation link on the folded next-steps question, and clicking it does not open the section', () => {
    const onClick = jest.fn();
    render(<ReportSections content={REPORT} remediationButton={button(onClick)} />);
    expect(screen.getAllByTestId('investigation-remediation-link')).toHaveLength(1);
    fireEvent.click(screen.getByText(/made these runnable/).closest('button'));
    expect(onClick).toHaveBeenCalledTimes(1);
    expect(screen.queryByText(/Decouple CLI calls/)).not.toBeInTheDocument();
  });

  it('puts the remediation link at the top when the report has no Next Steps', () => {
    const noNextSteps = REPORT.replace('### 🧭 Next Steps\n1. Decouple CLI calls.\n', '### Related Alerts Check\n- none\n');
    const { container } = render(<ReportSections content={noNextSteps} remediationButton={button()} />);
    const sections = container.querySelector('[data-testid="investigation-report-sections"]');
    expect(sections.firstChild).toHaveAttribute('data-testid', 'investigation-remediation-link');
  });

  it('renders a report it cannot fold as one block, with the link above its Next Steps', () => {
    const short = '### 🔍 Quick Investigation\n- yes\n### 🧭 Next Steps\n1. fix';
    render(<ReportSections content={short} remediationButton={button()} />);
    expect(screen.queryByTestId('investigation-report-sections')).not.toBeInTheDocument();
    const blocks = screen.getAllByTestId('md');
    expect(blocks).toHaveLength(2);
    expect(blocks[0]).toHaveTextContent('Quick Investigation');
    expect(blocks[1]).toHaveTextContent('Next Steps');
    expect(screen.getByTestId('investigation-remediation-link')).toBeInTheDocument();
  });
});
