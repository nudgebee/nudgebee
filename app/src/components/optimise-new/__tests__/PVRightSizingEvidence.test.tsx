import '@testing-library/jest-dom';
import { render, screen } from '@testing-library/react';
import PVRightSizingEvidence from '@components/optimise-new/evidence/PVRightSizingEvidence';

// Shape written by the ml-k8s volume rightsizer for storage-loki-0.
const lokiRec = {
  kind: 'PersistentVolume',
  spec: { capacity: { storage: '97Gi' }, claimRef: { name: 'storage-loki-0', namespace: 'loki' } },
  usage: {
    current: { value: [1793020000, '3529740288'] },
    '7_days': { value: [1793020000, '3400000000'] },
  },
  metadata: { name: 'pvc-loki' },
  recommendation: {
    usage: { current: 3529740288, before_30_days: 3400000000 },
    capacity: 105089261568,
    recommend_size: 7,
  },
};

const rowValue = (label: string) => screen.getByText(label).nextElementSibling?.textContent;

describe('PVRightSizingEvidence', () => {
  it('reads usage, capacity and recommended size from the nested recommendation', () => {
    render(<PVRightSizingEvidence recommendation={JSON.stringify(lokiRec)} />);

    expect(rowValue('Current Usage')).toBe('3.29 GB');
    expect(rowValue('Usable Size (filesystem)')).toBe('97.87 GB');
    expect(rowValue('Recommended Size')).toBe('7.0 GB');
    expect(screen.getByText('Current size')).toBeInTheDocument();
    expect(screen.getByText('Storage Utilization')).toBeInTheDocument();
    expect(screen.getByText('3.4%')).toBeInTheDocument();
  });

  it('falls back to the spec capacity when the nested sizing is absent', () => {
    const { recommendation: _omit, ...legacy } = lokiRec;
    render(<PVRightSizingEvidence recommendation={legacy} />);

    expect(rowValue('Usable Size (filesystem)')).toBe('97Gi');
    expect(screen.queryByText('Current Usage')).not.toBeInTheDocument();
    expect(screen.queryByText('Storage Utilization')).not.toBeInTheDocument();
  });
});
