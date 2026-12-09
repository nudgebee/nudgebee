import '@testing-library/jest-dom';
import { render, screen } from '@testing-library/react';
import { summarizePVRightSizing } from '../rightSizingData';
import { buildInterpretation } from '../interpretation/buildInterpretation';
import { transformApiToInsight } from '../summary/transformRecommendation';
import { PVRightSizingSummaryCard } from '../DetailsPanel';

jest.mock('@shared/viewers/MarkDowns', () => ({ __esModule: true, default: () => null }));

const GiB = 1024 ** 3;

// Stored values for storage-loki-0: 97.87 GB usable, 3.29 GB used, 7 GiB recommended.
const shrink = { recommendation: { capacity: 105089261568, usage: { current: 3529740288 }, recommend_size: 7 } };
// A 10 GiB claim at 93% full, grown by the producers to 1.2x.
const grow = { recommendation: { capacity: 10 * GiB, usage: { current: 9.3 * GiB }, recommend_size: 12 } };

const interpret = (recData: any) => buildInterpretation({ category: 'RightSizing', ruleName: 'pv_rightsize', title: '', savings: 0, recData } as any);

describe('summarizePVRightSizing', () => {
  it('reads the nested sizing and classifies a smaller size as shrink', () => {
    expect(summarizePVRightSizing(shrink)).toEqual({
      capacityBytes: 105089261568,
      usageBytes: 3529740288,
      recommendedBytes: 7 * GiB,
      direction: 'shrink',
    });
  });

  it('classifies a strictly larger size as grow and an equal one as shrink, like the api-server', () => {
    expect(summarizePVRightSizing(grow)?.direction).toBe('grow');
    expect(summarizePVRightSizing({ recommendation: { capacity: 10 * GiB, recommend_size: 10 } })?.direction).toBe('shrink');
  });

  it('accepts numbers sent as strings and returns null without a size', () => {
    expect(summarizePVRightSizing({ recommendation: { capacity: String(10 * GiB), recommend_size: '12' } })?.direction).toBe('grow');
    expect(summarizePVRightSizing({ recommendation: { capacity: 10 * GiB } })).toBeNull();
    expect(summarizePVRightSizing({ spec: { capacity: { storage: '10Gi' } } })).toBeNull();
  });
});

describe('pv_rightsize interpretation', () => {
  it('keeps the shrink verdict and risk', () => {
    const r = interpret(shrink);
    expect(r.verdict).toBe('Shrink the over-provisioned volume');
    expect(r.risk).toMatch(/can't be shrunk in place/);
  });

  it('says expand, with the expansion risk, when the volume should grow', () => {
    const r = interpret(grow);
    expect(r.verdict).toBe('Expand the nearly full volume');
    expect(r.risk).toMatch(/volume expansion enabled/);
  });
});

describe('pv_rightsize Top findings line', () => {
  const summaryFor = (recData: any) =>
    transformApiToInsight({ rule_name: 'pv_rightsize', category: 'RightSizing', recommendation: JSON.stringify(recData) }, {}).summary;

  it('calls a shrink over-provisioned and a grow nearly full', () => {
    expect(summaryFor(shrink)).toContain('significantly over-provisioned');
    expect(summaryFor(grow)).toBe('This volume is nearly full for its actual usage.');
  });
});

describe('PVRightSizingSummaryCard', () => {
  const rowValue = (label: string) => screen.getByText(label).nextElementSibling?.textContent;

  it('shows the shrink with the reclaimed space', () => {
    render(<PVRightSizingSummaryCard recData={shrink} />);
    expect(screen.getByText('Current size').nextElementSibling).toHaveTextContent('97.87 GB');
    expect(screen.getByText('Recommended').nextElementSibling).toHaveTextContent('7.0 GB');
    expect(rowValue('Current Usage')).toBe('3.29 GB (3.4%)');
    expect(rowValue('Reclaimed')).toBe('90.87 GB');
  });

  it('shows the grow with the added space', () => {
    render(<PVRightSizingSummaryCard recData={grow} />);
    expect(screen.getByText('Recommended').nextElementSibling).toHaveTextContent('12.0 GB');
    expect(rowValue('Added')).toBe('2 GB');
    expect(screen.queryByText('Reclaimed')).not.toBeInTheDocument();
  });

  it('keeps the unit on an empty volume', () => {
    render(<PVRightSizingSummaryCard recData={{ recommendation: { ...shrink.recommendation, usage: { current: 0 } } }} />);
    expect(rowValue('Current Usage')).toBe('0 GB (0.0%)');
  });

  it('renders nothing without a recommended size', () => {
    const { container } = render(<PVRightSizingSummaryCard recData={{ spec: { capacity: { storage: '10Gi' } } }} />);
    expect(container).toBeEmptyDOMElement();
  });
});
