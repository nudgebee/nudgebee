import { nodeRolePickerOptions } from '../NodeRolePicker';

const roles = [
  { value: 'database', label: 'Database' },
  { value: 'cache', label: 'Cache' },
];

describe('nodeRolePickerOptions', () => {
  it('offers the roles used in this workspace first, then the built-ins', () => {
    const options = nodeRolePickerOptions({ roles, custom: [{ value: 'etl-worker', count: 3 }], value: 'cache' });
    expect(options).toEqual([
      { value: 'etl-worker', label: 'Etl worker', group: 'Used in your workspace', searchText: 'etl-worker' },
      { value: 'database', label: 'Database', group: 'Built-in', searchText: 'database' },
      { value: 'cache', label: 'Cache', group: 'Built-in', searchText: 'cache' },
    ]);
  });

  it('keeps a role just typed selectable until it is saved', () => {
    const options = nodeRolePickerOptions({ roles, custom: [], value: 'ETL Worker' });
    expect(options[options.length - 1]).toEqual({ value: 'ETL Worker', label: 'ETL Worker', group: 'New role' });
  });

  it('starts with an empty choice when a role is optional', () => {
    const options = nodeRolePickerOptions({ roles, noneLabel: 'Nothing in particular', value: '' });
    expect(options[0]).toEqual({ value: '', label: 'Nothing in particular', group: 'No role' });
    expect(options).toHaveLength(3);
  });
});
