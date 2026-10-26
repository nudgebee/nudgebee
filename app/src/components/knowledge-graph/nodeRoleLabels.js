// How a Knowledge Graph node's role (database, cache, ...) is shown. Pure
// helpers, no data loading: the vocabulary hook lives in nodeRoles.js.
//
// The server owns the built-in roles (kg_list_node_roles); these labels render
// one before it loads and if it cannot be loaded, so a card never shows a raw
// value like "messagequeue". They match the server's labels. Users may also
// type roles of their own ("etl-worker"), shown humanized ("Etl worker").

export const NODE_ROLE_LABELS = {
  database: 'Database',
  cache: 'Cache',
  messagequeue: 'Message queue',
  search: 'Search',
  objectstorage: 'Object storage',
  loadbalancer: 'Load balancer',
  proxy: 'Proxy',
  apigateway: 'API gateway',
  scheduler: 'Scheduler',
  monitoring: 'Monitoring',
  auth: 'Auth',
};

export const isBuiltInRole = (role) => Object.prototype.hasOwnProperty.call(NODE_ROLE_LABELS, role);

// "etl-worker" → "Etl worker".
const humanizeRole = (role) => {
  const text = String(role).replace(/[-_]+/g, ' ').trim();
  return text ? text.charAt(0).toUpperCase() + text.slice(1) : '';
};

// The label for a role: a built-in's label, else the role humanized. Callers
// pass a value already known to be a role (nodeRoleState, or a graph node's
// role, which the server only fills in for one): this does not decide that.
export const nodeRoleLabel = (role) => (role ? NODE_ROLE_LABELS[role] || humanizeRole(role) : '');

// A detected role as text. Only a classifier detects roles, and only
// built-ins.
export const detectedRoleText = (role) => (isBuiltInRole(role) ? nodeRoleLabel(role) : '');

// What the role part of a node's properties says, for display. A role is a
// built-in, or anything a user set (role_source "user"); a custom kind's own
// free "role" property ("core-switch") is not one. Same rule as the server's
// NodeRoleOf: every screen that shows a role from properties goes through here.
export const nodeRoleState = (properties) => {
  const p = properties || {};
  const userSet = p.role_source === 'user';
  const role = p.role && (userSet || isBuiltInRole(p.role)) ? p.role : '';
  // What the classifier detected: kept aside when a user overrode it, or the
  // role itself when no user set one. A free property kept aside is not one.
  const detectedRole = userSet ? (isBuiltInRole(p.detected_role) ? p.detected_role : '') : role;
  return {
    role,
    engine: typeof p.engine === 'string' ? p.engine : '',
    userSet,
    detectedRole,
  };
};

// Keys the role overlay keeps on a node to say where its role came from.
// They are shown through the Role row, never as raw properties.
export const NODE_ROLE_BOOKKEEPING_KEYS = ['role_source', 'detected_role', 'detected_engine'];

// Whether a node of this type can be given a role. While the list is unknown
// the answer is yes and the server refuses what it does not accept.
export const canCarryRole = (targetNodeTypes, nodeType) => !targetNodeTypes || targetNodeTypes.includes(nodeType);
