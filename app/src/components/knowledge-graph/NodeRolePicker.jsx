// Picks the role a Knowledge Graph node acts as: a built-in, a role already
// used in this workspace, or a new one typed in.
//
// The picker sends the text as typed. The server is the only normalizer: it
// stores "ETL Worker" as "etl-worker", folds a built-in typed loosely
// ("Message Queue") into the built-in, and refuses what it cannot store.

import PropTypes from 'prop-types';
import { Select } from '@ui/Select';
import { nodeRoleLabel } from './nodeRoleLabels';

// The picker's options, in the order their groups show: an optional "none"
// entry, the roles already used in the workspace (most used first, so a team
// reuses a name rather than coining a near-duplicate), the built-ins, and the
// current value when it is none of those (a role just typed, not saved yet).
export const nodeRolePickerOptions = ({ roles = [], custom = [], value = '', noneLabel = '' }) => {
  const options = [];
  if (noneLabel) {
    options.push({ value: '', label: noneLabel, group: 'No role' });
  }
  custom.forEach((c) => options.push({ value: c.value, label: nodeRoleLabel(c.value), group: 'Used in your workspace', searchText: c.value }));
  roles.forEach((r) => options.push({ value: r.value, label: r.label, group: 'Built-in', searchText: r.value }));
  if (value && !options.some((o) => o.value === value)) {
    options.push({ value, label: value, group: 'New role' });
  }
  return options;
};

const NodeRolePicker = ({ value, onChange, roles, custom, noneLabel, placeholder, required, id }) => (
  <Select
    size='sm'
    id={id}
    options={nodeRolePickerOptions({ roles, custom, value, noneLabel })}
    value={value}
    onChange={(next) => onChange(next || '')}
    grouped
    defaultGroupsOpen
    onCreateOption={(text) => {
      onChange(text.trim());
      return true;
    }}
    searchPlaceholder='Search, or type a new role'
    placeholder={placeholder}
    required={required}
  />
);

NodeRolePicker.propTypes = {
  value: PropTypes.string.isRequired,
  onChange: PropTypes.func.isRequired,
  // Built-in roles, as kg_list_node_roles lists them: [{ value, label }].
  roles: PropTypes.arrayOf(PropTypes.shape({ value: PropTypes.string.isRequired, label: PropTypes.string })).isRequired,
  // Roles typed in this workspace: [{ value, count }].
  custom: PropTypes.arrayOf(PropTypes.shape({ value: PropTypes.string.isRequired, count: PropTypes.number })),
  // Label of an empty "no role" choice; omitted when a role is required.
  noneLabel: PropTypes.string,
  placeholder: PropTypes.string,
  required: PropTypes.bool,
  id: PropTypes.string,
};

export default NodeRolePicker;
