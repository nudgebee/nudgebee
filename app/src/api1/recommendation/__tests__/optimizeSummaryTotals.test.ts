import { optimizeSummaryTotals } from '../optimizeSummaryTotals';

describe('optimizeSummaryTotals', () => {
  it('sums the six cost rules and takes the optimize count', () => {
    const totals = optimizeSummaryTotals({
      workload_rightsize: { aggregate: { count: 50, sum: { estimated_savings: 60 } } },
      replica_rightsize: { aggregate: { count: 1, sum: { estimated_savings: 5 } } },
      pv_rightsize: { aggregate: { count: 1, sum: { estimated_savings: 4 } } },
      spot_instance: { aggregate: { count: 2, sum: { estimated_savings: 20 } } },
      unused_pvc: { aggregate: { count: 3, sum: { estimated_savings: 3 } } },
      abandoned_resource: { aggregate: { count: 1, sum: { estimated_savings: 2.5 } } },
      count_recommendations: 635,
      count_optimize_recommendations: 82,
    });

    expect(totals).toEqual({ monthlySavings: 94.5, count: 82 });
  });

  it('reads string and missing sums as numbers instead of concatenating', () => {
    const totals = optimizeSummaryTotals({
      workload_rightsize: { aggregate: { count: 1, sum: { estimated_savings: '10.5' } } },
      spot_instance: { aggregate: { count: 0, sum: { estimated_savings: null } } },
    });

    expect(totals).toEqual({ monthlySavings: 10.5, count: 0 });
  });

  it('returns zeros when there is no data', () => {
    expect(optimizeSummaryTotals(undefined)).toEqual({ monthlySavings: 0, count: 0 });
  });
});
