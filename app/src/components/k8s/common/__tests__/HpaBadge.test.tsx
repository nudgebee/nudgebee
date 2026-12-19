import '@testing-library/jest-dom';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { HpaBadge, WorkloadHpaBadge } from '../HpaBadge';
import { queryGraphQL } from '@lib/HttpService';

jest.mock('@lib/HttpService', () => ({
  ...jest.requireActual('@lib/HttpService'),
  queryGraphQL: jest.fn(),
}));

const queryMock = queryGraphQL as jest.Mock;

const present = (metrics: object[], range = { min: 2, max: 10 }) => ({ status: 'present', name: 'web', ...range, metrics });
const utilization = (resource: string, target: number) => ({ type: 'Resource', resource, target_type: 'Utilization', target });

const renderedText = (hpa: object | null | undefined) => render(<HpaBadge hpa={hpa} />).container.textContent;

describe('HpaBadge', () => {
  it('shows the range and CPU target of a present HPA', () => {
    expect(renderedText(present([utilization('cpu', 70)]))).toBe('Autoscaled by HPA: 2–10 replicas, CPU 70%');
  });

  it('shows no badge when the workload has no HPA', () => {
    expect(renderedText({ status: 'absent' })).toBe('');
    expect(renderedText(null)).toBe('');
    expect(renderedText(undefined)).toBe('');
  });

  it('says unknown rather than nothing when the status is unknown', () => {
    expect(renderedText({ status: 'unknown' })).toBe('HPA status unknown');
  });

  it('does not show a stale spec as current when the status is unknown', () => {
    expect(renderedText({ ...present([utilization('cpu', 70)]), status: 'unknown' })).toBe('HPA status unknown');
  });

  it('says unknown for a present HPA with no range, or a status it does not recognise', () => {
    expect(renderedText({ status: 'present', metrics: [] })).toBe('HPA status unknown');
    expect(renderedText({ status: 'stale', min: 2, max: 10 })).toBe('HPA status unknown');
  });

  it('keeps a minimum of 0', () => {
    expect(renderedText(present([], { min: 0, max: 5 }))).toBe('Autoscaled by HPA: 0–5 replicas');
  });

  it.each([
    ['memory utilization', utilization('memory', 80), 'memory 80%'],
    ['an absolute CPU target', { type: 'Resource', resource: 'cpu', target_type: 'AverageValue', target: '500m' }, 'CPU 500m'],
    ['one container', { type: 'ContainerResource', resource: 'cpu', container: 'app', target_type: 'Utilization', target: 60 }, 'CPU 60% (app)'],
    ['a Pods metric', { type: 'Pods', resource: 'http_requests', target_type: 'AverageValue', target: '100' }, 'custom metric http_requests at 100'],
    [
      'an Object metric',
      { type: 'Object', resource: 'requests-per-second', target_type: 'Value', target: '2k' },
      'custom metric requests-per-second at 2k',
    ],
    [
      'an External metric',
      { type: 'External', resource: 'queue_depth', target_type: 'AverageValue', target: '30' },
      'external metric queue_depth at 30',
    ],
    ['a metric with no target', { type: 'External', resource: 'queue_depth' }, 'external metric queue_depth'],
    ['a metric type it cannot read', { type: 'Future' }, 'custom metric'],
  ])('labels %s', (_name, metric, expected) => {
    expect(renderedText(present([metric]))).toBe(`Autoscaled by HPA: 2–10 replicas, ${expected}`);
  });

  it('lists every metric the HPA scales on', () => {
    expect(renderedText(present([utilization('cpu', 70), utilization('memory', 80)]))).toBe('Autoscaled by HPA: 2–10 replicas, CPU 70%, memory 80%');
  });

  it('cuts a very long label down and keeps the full text in its tooltip', async () => {
    const resource = 's0-rabbitmq-orders-processing-queue-length-with-a-very-long-generated-name';
    const full = `Autoscaled by HPA: 2–10 replicas, external metric ${resource} at 30`;
    render(<HpaBadge hpa={present([{ type: 'External', resource, target_type: 'AverageValue', target: '30' }])} />);

    const label = screen.getByText(/\.\.\.$/);
    expect(label.textContent).not.toBe(full);
    fireEvent.mouseOver(label);
    expect(await screen.findByText(full)).toBeInTheDocument();
  });
});

describe('WorkloadHpaBadge', () => {
  const rows = (row?: object) => ({ data: { data: { k8s_workloads_v2: { rows: row ? [row] : [] } } } });

  beforeEach(() => queryMock.mockReset());

  it('reads the workload by account and resource id and shows its HPA', async () => {
    queryMock.mockResolvedValue(rows({ hpa_status: 'present', hpa: present([utilization('cpu', 70)]) }));
    render(<WorkloadHpaBadge accountId='acc' resourceId='res' />);

    expect(await screen.findByText('Autoscaled by HPA: 2–10 replicas, CPU 70%')).toBeInTheDocument();
    expect(queryMock.mock.calls[0][0]).toContain('account_id:{_eq:"acc"}');
    expect(queryMock.mock.calls[0][0]).toContain('resource_id:{_eq:"res"}');
  });

  it('shows the row status over a spec it still carries', async () => {
    queryMock.mockResolvedValue(rows({ hpa_status: 'unknown', hpa: present([utilization('cpu', 70)]) }));
    render(<WorkloadHpaBadge accountId='acc' resourceId='res' />);

    expect(await screen.findByText('HPA status unknown')).toBeInTheDocument();
  });

  it('shows nothing for an absent HPA', async () => {
    queryMock.mockResolvedValue(rows({ hpa_status: 'absent', hpa: null }));
    const { container } = render(<WorkloadHpaBadge accountId='acc' resourceId='res' />);

    await waitFor(() => expect(queryMock).toHaveBeenCalled());
    await new Promise((resolve) => setTimeout(resolve));
    expect(container).toBeEmptyDOMElement();
  });

  it.each([
    [
      'the server answers with errors',
      () => queryMock.mockResolvedValue({ data: { data: null, errors: [{ message: 'column hpa_status not found' }] } }),
    ],
    ['the request throws', () => queryMock.mockRejectedValue(new Error('network'))],
    ['the row is missing', () => queryMock.mockResolvedValue(rows())],
  ])('reads unknown when %s', async (_name, arrange) => {
    arrange();
    render(<WorkloadHpaBadge accountId='acc' resourceId='res' />);

    expect(await screen.findByText('HPA status unknown')).toBeInTheDocument();
  });

  it('reads unknown without querying when the workload has no resource id', async () => {
    render(<WorkloadHpaBadge accountId='acc' resourceId='' />);

    expect(await screen.findByText('HPA status unknown')).toBeInTheDocument();
    expect(queryMock).not.toHaveBeenCalled();
  });

  it('shows nothing and does not query for the demo account', async () => {
    const { container } = render(<WorkloadHpaBadge accountId='demo' resourceId='res' />);

    await new Promise((resolve) => setTimeout(resolve));
    expect(container).toBeEmptyDOMElement();
    expect(queryMock).not.toHaveBeenCalled();
  });
});
