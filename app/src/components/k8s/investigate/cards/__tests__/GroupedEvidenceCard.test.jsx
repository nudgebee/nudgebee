import { fireEvent, render, screen } from '@testing-library/react';
import '@testing-library/jest-dom';
import GroupedEvidenceCard from '../GroupedEvidenceCard';

// A stand-in member card: the grouped card only relies on the card contract.
const memberCard = (text, body, highlights = []) => ({
  text,
  icon: null,
  sourceWorkflow: { workflow_id: 'wf-1', workflow_name: 'email-ingest' },
  getHighLightsData: () => highlights,
  getContentComponents: () => [() => <div>{body}</div>],
});
const evidence = (variant, severity) => ({ additional_info: { variant, severity, group: 'alert-email-1' } });

const build = () =>
  new GroupedEvidenceCard(
    [
      { card: memberCard('Alert email', 'summary body', [{ message: 'memory over 90%', severity: 'Info' }]), evidence: evidence('Summary', 'Info') },
      { card: memberCard('Original alert email', 'original body'), evidence: evidence('Original', 'High') },
    ],
    { id: 'ev-1' },
    'wf-1|alert-email-1'
  );

describe('GroupedEvidenceCard', () => {
  it('is one card named after its first view, with a stable id', () => {
    const card = build();
    expect(card.text).toBe('Alert email');
    expect(card.id).toBe('GroupedEvidenceCard_ev-1_wf-1|alert-email-1');
    expect(build().id).toBe(card.id);
    expect(card.sourceWorkflow.workflow_name).toBe('email-ingest');
  });

  it('switches between the views, starting with the first', () => {
    const [Content] = build().getContentComponents();
    render(<Content />);
    expect(screen.getByText('summary body')).toBeInTheDocument();
    expect(screen.queryByText('original body')).not.toBeInTheDocument();

    fireEvent.click(screen.getByText('Original'));
    expect(screen.getByText('original body')).toBeInTheDocument();
    expect(screen.queryByText('summary body')).not.toBeInTheDocument();
  });

  it('keeps the chosen view when the page re-renders or remounts the card', () => {
    const card = build();
    // As CollapsableCard does: ask for the content components on every render.
    const Page = ({ tick }) => (
      <div data-tick={tick}>
        {card.getContentComponents().map((Component, index) => (
          <Component key={index} />
        ))}
      </div>
    );
    expect(card.getContentComponents()[0]).toBe(card.getContentComponents()[0]);

    const { rerender, unmount } = render(<Page tick={1} />);
    fireEvent.click(screen.getByText('Original'));
    rerender(<Page tick={2} />);
    expect(screen.getByText('original body')).toBeInTheDocument();

    unmount();
    render(<Page tick={3} />);
    expect(screen.getByText('original body')).toBeInTheDocument();
  });

  it('keeps every view’s highlights and takes the most severe severity', () => {
    const card = build();
    expect(card.getHighLightsData()).toEqual([{ message: 'memory over 90%', severity: 'Info' }]);
    expect(card.severity()).toBe('High');
  });

  it('labels a view by its title when the author named no variant', () => {
    const card = new GroupedEvidenceCard(
      [
        { card: memberCard('A', 'a'), evidence: { additional_info: {} } },
        { card: memberCard('B', 'b'), evidence: { additional_info: {} } },
      ],
      { id: 'ev-1' },
      'k'
    );
    const [Content] = card.getContentComponents();
    render(<Content />);
    // The switch's labels are the titles A and B; the shown body is "a".
    expect(screen.getByText('A')).toBeInTheDocument();
    expect(screen.getByText('B')).toBeInTheDocument();
  });
});
