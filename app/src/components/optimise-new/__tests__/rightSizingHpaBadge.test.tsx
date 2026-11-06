import '@testing-library/jest-dom';
import { render, screen } from '@testing-library/react';
import { K8sRightSizingSummary } from '../DetailsPanel';

jest.mock('@shared/viewers/MarkDowns', () => ({ __esModule: true, default: () => null }));

const entry = (resource: string, hpa?: object) => ({
  resource,
  allocated: { request: 1 },
  recommended: { request: 0.5 },
  add_info: hpa ? { hpa } : {},
});

const recWith = (hpa?: object) => ({ web: [entry('cpu', hpa), entry('memory', hpa)] });

describe('rightsizing drawer HPA badge', () => {
  it('shows the HPA the scan saw', () => {
    const hpa = {
      status: 'present',
      name: 'web',
      min: 2,
      max: 10,
      metrics: [{ type: 'Resource', resource: 'cpu', target_type: 'Utilization', target: 70 }],
    };
    render(<K8sRightSizingSummary recData={recWith(hpa)} />);

    expect(screen.getByText('Autoscaled by HPA: 2–10 replicas, CPU 70%')).toBeInTheDocument();
  });

  it('shows status unknown when the scan could not tell', () => {
    render(<K8sRightSizingSummary recData={recWith({ status: 'unknown' })} />);

    expect(screen.getByText('HPA status unknown')).toBeInTheDocument();
  });

  it('shows no badge for a workload the scan found no HPA on', () => {
    render(<K8sRightSizingSummary recData={recWith()} />);

    expect(screen.queryByText(/HPA/)).not.toBeInTheDocument();
    expect(screen.getByTestId('recommended-resource-changes')).toBeInTheDocument();
  });

  it('finds the HPA on any entry, including the older notifications shape', () => {
    const hpa = { status: 'unknown' };
    render(<K8sRightSizingSummary recData={{ notifications: [entry('cpu'), entry('memory', hpa)] }} />);

    expect(screen.getByText('HPA status unknown')).toBeInTheDocument();
  });
});
