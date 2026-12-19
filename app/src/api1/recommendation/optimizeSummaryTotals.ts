const SAVINGS_KEYS = ['workload_rightsize', 'replica_rightsize', 'pv_rightsize', 'spot_instance', 'unused_pvc', 'abandoned_resource'];

// Headline savings and count for a cluster's optimizations, from the
// optimizeSummaryInfographic response. Every screen that shows these totals reads
// them from here so they cannot disagree.
export function optimizeSummaryTotals(data: any): { monthlySavings: number; count: number } {
  const monthlySavings = SAVINGS_KEYS.reduce((acc, key) => acc + (Number(data?.[key]?.aggregate?.sum?.estimated_savings) || 0), 0);
  return { monthlySavings, count: Number(data?.count_optimize_recommendations) || 0 };
}
