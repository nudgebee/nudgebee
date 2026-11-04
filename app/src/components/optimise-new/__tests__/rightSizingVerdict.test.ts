import { heldByHpaLabel, summarizeRightSizing } from '../rightSizingData';
import { buildInterpretation } from '../interpretation/buildInterpretation';

// The verdict names the action and which requests move. The current →
// recommended figures belong to the "Recommended Resource Changes" table
// directly below it, which also carries the percentages, so repeating them here
// made the reader parse the same four numbers twice.
const entry = (resource: string, allocated: number | null, recommended: number) => ({
  resource,
  allocated: allocated == null ? undefined : { request: allocated, limit: allocated },
  recommended: { request: recommended, limit: recommended },
});

const verdictFor = (recData: any, savings = 5) =>
  buildInterpretation({ category: 'RightSizing', ruleName: 'pod_right_sizing', savings, recData } as any).verdict;

describe('pod right-sizing verdict', () => {
  it('names the action and the resources, not the values', () => {
    const recData = { app: [entry('cpu', 1, 0.5), entry('memory', 4 * 1024 ** 3, 2 * 1024 ** 3)] };
    expect(verdictFor(recData)).toBe('Over-provisioned — reduce CPU and memory requests');
  });

  it('names only the resource that actually moves', () => {
    expect(verdictFor({ app: [entry('cpu', 1, 0.5)] })).toBe('Over-provisioned — reduce CPU requests');
    expect(verdictFor({ app: [entry('memory', 4 * 1024 ** 3, 8 * 1024 ** 3)] })).toBe('Under-provisioned — increase memory requests');
  });

  it('reads as setting requests when none were set', () => {
    expect(verdictFor({ app: [entry('cpu', null, 0.5)] })).toBe('No requests set — set CPU requests');
  });

  it('names the container only when there is more than one — a single row already names itself', () => {
    const multi = {
      app: [entry('cpu', 1, 0.5)],
      sidecar: [entry('cpu', 1, 2)],
    };
    expect(verdictFor(multi)).toContain(' on app (+1 more)');
    expect(verdictFor({ app: [entry('cpu', 1, 0.5)] })).not.toContain(' on ');
  });

  it('carries no current-or-recommended figure, whichever way the change goes', () => {
    for (const recData of [
      { app: [entry('cpu', 1, 0.5), entry('memory', 4 * 1024 ** 3, 2 * 1024 ** 3)] },
      { app: [entry('cpu', 0.5, 1)] },
      { app: [entry('cpu', 1, 0.5), entry('memory', 2 * 1024 ** 3, 4 * 1024 ** 3)] },
    ]) {
      expect(verdictFor(recData)).not.toMatch(/→|\d/);
    }
  });

  it('still exposes the figures to the table through changeText', () => {
    const summary = summarizeRightSizing({ app: [entry('cpu', 1, 0.5)] });
    expect(summary?.changeText).toContain('→');
    expect(summary?.changedResources).toEqual(['cpu']);
  });
});

describe('pod right-sizing impact line', () => {
  const impactFor = (recData: any, savings: number) =>
    buildInterpretation({ category: 'RightSizing', ruleName: 'pod_right_sizing', savings, recData } as any).impact;

  // Mixed row: CPU comes down, memory goes up, so splitSavings reports both
  // sides. The per-entry figure is what the producers stamp on add_info.
  const priced = (resource: string, allocated: number, recommended: number, saving: number) => ({
    resource,
    allocated: { request: allocated, limit: allocated },
    recommended: { request: recommended, limit: recommended },
    add_info: { estimated_savings: saving },
  });

  it('names which container saves and which costs more, without repeating the amounts', () => {
    const recData = {
      api: [priced('cpu', 1, 0.5, 20)],
      sidecar: [priced('memory', 1024 ** 3, 4 * 1024 ** 3, -30)],
    };
    const impact = impactFor(recData, -10);
    expect(impact).toBe('Saves on api · costs more on sidecar.');
    expect(impact).not.toMatch(/\$\d/);
  });

  it('drops the slot for a single container — the header states the split and the table shows it', () => {
    const recData = { api: [priced('cpu', 1, 0.5, 20), priced('memory', 1024 ** 3, 4 * 1024 ** 3, -30)] };
    expect(impactFor(recData, -10)).toBeUndefined();
  });

  it('always states a straight cost increase, which the panel must never hide', () => {
    const recData = { api: [priced('cpu', 0.5, 1, -6)] };
    expect(impactFor(recData, -6)).toContain('Costs ~$6/mo more');
  });
});

describe('cost impact of an upsize', () => {
  const impactFor = (savings: number) =>
    buildInterpretation({ category: 'RightSizing', ruleName: 'aws_rds_free_storage_space', savings, recData: {} } as any).impact;

  it('states a cost under a dollar instead of claiming no cost change', () => {
    expect(impactFor(-0.23)).toBe('Costs under $1/mo more to apply.');
  });

  it('rounds a larger cost to whole dollars', () => {
    expect(impactFor(-2.3)).toBe('Costs ~$2/mo more to apply.');
  });

  it('keeps no-cost wording for a recommendation without a cost', () => {
    expect(impactFor(0)).toContain('No direct cost change');
  });
});

describe('a resource an HPA holds', () => {
  const held = (resource: string, allocated: number) => ({
    resource,
    allocated: { request: allocated, limit: null },
    recommended: { request: null, limit: null },
    add_info: { held_by_hpa: true, hpa: { status: 'present', name: 'web' } },
  });

  it('names the HPA', () => {
    expect(heldByHpaLabel(held('cpu', 1))).toBe('Held by HPA web');
  });

  it('still reads without the name', () => {
    expect(heldByHpaLabel({ add_info: { held_by_hpa: true } })).toBe('Held by HPA');
  });

  it('is not claimed for anything else', () => {
    expect(heldByHpaLabel(entry('cpu', 1, 0.5))).toBeNull();
    expect(heldByHpaLabel(undefined)).toBeNull();
  });

  it('leaves the verdict to the resource that moves', () => {
    const recData = { app: [held('cpu', 1), entry('memory', 4 * 1024 ** 3, 2 * 1024 ** 3)] };
    expect(verdictFor(recData)).toBe('Over-provisioned — reduce memory requests');
  });
});
