import { buildMenuItems, EC2_ACTIONS, CLOUD_ACTION_PERMISSION } from '@components/cloudaccount/resourceActions';

describe('buildMenuItems', () => {
  it('names the missing permission on every action when the user lacks write access', () => {
    const items = buildMenuItems(EC2_ACTIONS, 'running', false);
    expect(items.length).toBeGreaterThan(0);
    for (const item of items) {
      expect(item.disabled).toBe(true);
      expect(item.disabledTooltip).toContain(`"${CLOUD_ACTION_PERMISSION}"`);
    }
  });

  it('never shows the permission tooltip to a user with write access, even on state-disabled actions', () => {
    const items = buildMenuItems(EC2_ACTIONS, 'running', true);
    const start = items.find((i) => i.id === 'start');
    const stop = items.find((i) => i.id === 'stop');
    // Start is unavailable while the instance runs — disabled, but with no
    // permission tooltip: the user holds the grant already.
    expect(start?.disabled).toBe(true);
    expect(start?.disabledTooltip).toBeUndefined();
    expect(stop?.disabled).toBe(false);
    expect(stop?.disabledTooltip).toBeUndefined();
  });
});
