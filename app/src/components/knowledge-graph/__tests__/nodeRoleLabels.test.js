import {
  NODE_ROLE_BOOKKEEPING_KEYS,
  NODE_ROLE_LABELS,
  canCarryRole,
  detectedRoleText,
  isBuiltInRole,
  nodeRoleLabel,
  nodeRoleState,
} from '../nodeRoleLabels';

describe('nodeRoleLabel', () => {
  it('labels built-ins as the server does and humanizes a typed role', () => {
    // Same label as the server's NodeRoles, so a card and a dialog agree.
    expect(nodeRoleLabel('messagequeue')).toBe('Message queue');
    expect(nodeRoleLabel('cache')).toBe('Cache');
    expect(nodeRoleLabel('kafka-broker')).toBe('Kafka broker');
    expect(nodeRoleLabel(undefined)).toBe('');
    expect(Object.keys(NODE_ROLE_LABELS)).toHaveLength(11);
    expect(isBuiltInRole('database')).toBe(true);
    expect(isBuiltInRole('kafka-broker')).toBe(false);
  });
});

describe('nodeRoleState', () => {
  it('reads a user role and what was detected before it', () => {
    expect(nodeRoleState({ role: 'cache', engine: 'redis', role_source: 'user', detected_role: 'database' })).toEqual({
      role: 'cache',
      engine: 'redis',
      userSet: true,
      detectedRole: 'database',
    });
  });

  it('treats a role without a source as detected', () => {
    expect(nodeRoleState({ role: 'database', engine: 'postgres' })).toEqual({
      role: 'database',
      engine: 'postgres',
      userSet: false,
      detectedRole: 'database',
    });
  });

  it("ignores a custom kind's free role property and a non-text engine", () => {
    expect(nodeRoleState({ role: 'core-switch', engine: 3 })).toEqual({ role: '', engine: '', userSet: false, detectedRole: '' });
    expect(nodeRoleState(undefined)).toEqual({ role: '', engine: '', userSet: false, detectedRole: '' });
  });

  it('reads a role a user typed, and never calls a free property kept aside detected', () => {
    expect(nodeRoleState({ role: 'kafka-broker', role_source: 'user', detected_role: 'core-switch' })).toEqual({
      role: 'kafka-broker',
      engine: '',
      userSet: true,
      detectedRole: '',
    });
  });
});

it('lists the keys the details table hides', () => {
  expect(NODE_ROLE_BOOKKEEPING_KEYS).toEqual(['role_source', 'detected_role', 'detected_engine']);
});

it('lets the server decide while the target types are unknown', () => {
  expect(canCarryRole(null, 'Namespace')).toBe(true);
  expect(canCarryRole(['Workload'], 'Workload')).toBe(true);
  expect(canCarryRole(['Workload'], 'Namespace')).toBe(false);
});

it('shows only a built-in as detected', () => {
  // Only a classifier detects roles, and only built-ins; a switch's free
  // "core-switch" kept aside under a user role is not a detection.
  expect(detectedRoleText('core-switch')).toBe('');
  expect(detectedRoleText('database')).toBe('Database');
  expect(detectedRoleText('')).toBe('');
});
