// Declare / edit one Knowledge Graph node by hand.
//
// The form is driven by kg_get_manual_node_schema:
//   1. Where does it live — a connected cloud account, or outside any.
//   2. What is it — the types that place accepts.
//   3. The type's key fields, all of which decide the node's identity. In a
//      connected account they are exactly what the collector keys the same
//      resource by, so when it is later collected the two are one node.
//   4. Optional details from the type's schema.
//
// Outside any account the tenant may also use kinds of its own (NetworkSwitch
// under the CloudResource category): those take free key/value properties,
// and a tenant admin may introduce a new one from the type picker.
//
// Editing changes only the details: the key fields decide the node id, so
// changing one would be a different node (delete and declare again).

import { useEffect, useMemo, useState } from 'react';
import { Box, Typography } from '@mui/material';
import PropTypes from 'prop-types';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import { Banner } from '@ui/Banner';
import { Callout } from '@ui/Callout';
import { CollapsableCard } from '@ui/CollapsableCard';
import { toast as snackbar } from '@ui/Toast';
import { Form } from '@shared/forms/Form';
import apiKnowledgeGraph from '@api1/knowledge-graph';
import { humanizeType } from './ManualNodesTable';
import { resetNodeRoleVocabulary, useNodeRoles } from './nodeRoles';
import NodeRolePicker from './NodeRolePicker';
import KeyValueEditor from '@shared/forms/KeyValueEditor';
import { ds } from 'src/utils/colors';

// The schema's place for "outside any connected account" has no account id.
export const OUTSIDE_ACCOUNTS = '__outside__';
const placeValue = (place) => place.cloud_account_id || OUTSIDE_ACCOUNTS;

const EMPTY_KEYS = { name: '', region: '', namespace: '', resource_group: '', network: '' };

// Key fields offered as a pick-list of the values already in the graph (scoped
// to the account). A new value can still be typed: the resource is not
// collected yet, so its namespace, region or resource group may not be either.
const SUGGESTED_KEY_FIELDS = ['namespace', 'region', 'resource_group'];

// The current value stays selectable even when the graph does not have it.
const withCurrent = (options, value) => (value && !options.some((o) => o.value === value) ? [{ value, label: value }, ...options] : options);

// The type picker's entry for introducing a kind the tenant does not use yet.
export const NEW_KIND = '__new_kind__';

// The built-in categories a custom kind sits under; CloudResource is the catch-all.
const CATEGORIES = [
  'Service',
  'ExternalService',
  'Database',
  'Cache',
  'MessageQueue',
  'Queue',
  'Topic',
  'ComputeInstance',
  'LoadBalancer',
  'Storage',
  'APIGateway',
  'ServerlessFunction',
  'CloudResource',
];
const CATEGORY_OPTIONS = CATEGORIES.map((c) => ({ value: c, label: c === 'CloudResource' ? 'Other (Cloud Resource)' : humanizeType(c) }));
const DEFAULT_CATEGORY = 'CloudResource';

// Mirrors the server's rule for a kind name: PascalCase, 2-64 characters.
const KIND_NAME_PATTERN = /^[A-Z][A-Za-z0-9]{1,63}$/;

// Keys the server refuses on a custom kind: the node's identity and what the
// builder stamps (core.manualReservedProperties), and the endpoint keys
// observed traffic is matched on (flow_sources.customKindEndpointKeys).
const RESERVED_FREE_PROPERTIES = new Set([
  'name',
  'id',
  'resource_id',
  'region',
  'zone',
  'location',
  'vpc',
  'vpc_id',
  'vpc_name_hierarchy',
  'vnet_id',
  'vnet_name_hierarchy',
  'namespace',
  'cluster',
  'service_name',
  'source',
  'specific_type',
  'labels',
  'is_active',
  'description',
  'nb_resource_id',
  'nb_account_id',
  'manual_declared',
  'manual_node_id',
  // Where a node's role came from (core.IsNodeRoleBookkeepingProperty): set the role instead.
  'role_source',
  'detected_role',
  'detected_engine',
  'dns_name',
  'dns_aliases',
  'endpoint_address',
  'configuration_endpoint',
  'primary_endpoint',
  'reader_endpoint',
  'node_group_endpoints',
  'cache_node_endpoints',
]);
const MAX_FREE_PROPERTIES = 50;

// Schema fields the "Acts as" row edits instead.
const ROLE_FIELD_NAMES = new Set(['role', 'engine']);

// The engine the "Acts as" row starts with for an edited declaration: its
// role's engine, else the engine the declaration itself names.
const seededRoleEngine = (row) => row?.engine || (typeof row?.properties?.engine === 'string' ? row.properties.engine : '');

// Free properties are edited as key/value text rows. A value that is not text
// (a number, a list, a map) shows as JSON and is sent back as it was unless
// edited; typed text starting with [ or { is read as JSON.
const toFreeRows = (props) => Object.entries(props || {}).map(([k, v]) => ({ k, v: typeof v === 'string' ? v : JSON.stringify(v), orig: v }));

const fromFreeValue = (row) => {
  const text = row.v.trim();
  if (row.orig !== undefined && typeof row.orig !== 'string' && text === JSON.stringify(row.orig)) {
    return row.orig;
  }
  if (text.startsWith('[') || text.startsWith('{')) {
    try {
      return JSON.parse(text);
    } catch {
      return text;
    }
  }
  return text;
};

// The VPC node's name is the last segment of its unique key
// (aws:<account>:<region>:VPC::<name>), and it is what the collector keys a
// resource in that VPC by.
const networkLabel = (uniqueKey) => {
  const parts = (uniqueKey || '').split(':');
  return parts.length >= 6 ? parts.slice(5).join(':') : uniqueKey;
};

// The node id of an "already in the graph" refusal, forwarded by the gateway.
const existingNodeIdOf = (errors) => errors?.[0]?.extensions?.upstream?.body?.node_id;

// A property's value is stored in the shape its collector uses: a key/value
// map (annotations), a list (subnet ids) or a single value. The form edits a
// map as rows and a list as comma-separated text.
const toEditable = (value) => {
  if (Array.isArray(value)) {
    return value.join(', ');
  }
  if (value && typeof value === 'object') {
    return Object.entries(value).map(([k, v]) => ({ k, v: String(v ?? '') }));
  }
  return value;
};

const fromEditable = (value, shape) => {
  if (shape === 'map') {
    const rows = Array.isArray(value) ? value.filter((r) => r.k.trim()) : [];
    return rows.length ? Object.fromEntries(rows.map((r) => [r.k.trim(), r.v.trim()])) : undefined;
  }
  const text = typeof value === 'string' ? value.trim() : value;
  if (shape === 'list') {
    const items = String(text ?? '')
      .split(',')
      .map((v) => v.trim())
      .filter(Boolean);
    return items.length ? items : undefined;
  }
  return text === '' ? undefined : text;
};

const EditManualNodeDialog = ({ open, row, initial, schema, onClose, onSaved, onUseExisting }) => {
  const isEdit = Boolean(row);
  const [place, setPlace] = useState(OUTSIDE_ACCOUNTS);
  const [specificType, setSpecificType] = useState('');
  const [keys, setKeys] = useState(EMPTY_KEYS);
  const [description, setDescription] = useState('');
  const [properties, setProperties] = useState({});
  const [freeProperties, setFreeProperties] = useState([]);
  const [newKindName, setNewKindName] = useState('');
  const [category, setCategory] = useState(DEFAULT_CATEGORY);
  const [labels, setLabels] = useState([]);
  const [networks, setNetworks] = useState([]);
  const [loadingNetworks, setLoadingNetworks] = useState(false);
  const [keyOptions, setKeyOptions] = useState({});
  const [loadingKeyOptions, setLoadingKeyOptions] = useState(false);
  const [existingNodeId, setExistingNodeId] = useState('');
  const [submitting, setSubmitting] = useState(false);
  // What the node acts as (kg_node_roles): sent with a new declaration, and set
  // through the role actions when an existing one is edited.
  const [role, setRole] = useState('');
  const [roleEngine, setRoleEngine] = useState('');
  const { roles, custom } = useNodeRoles();

  // Seed the form whenever it opens: the row being edited, a prefill from an
  // unmatched dependency endpoint, or blank.
  useEffect(() => {
    if (!open) {
      return;
    }
    setExistingNodeId('');
    if (row) {
      setPlace(row.cloud_account_id || OUTSIDE_ACCOUNTS);
      // Outside an account specific_type is the node type, or the tenant's own kind.
      setSpecificType(row.specific_type || row.node_type);
      setKeys({
        name: row.name,
        region: row.region || '',
        namespace: row.namespace || '',
        resource_group: row.resource_group || '',
        network: row.network_node_id || '',
      });
      setDescription(row.description || '');
      setProperties(Object.fromEntries(Object.entries(row.properties || {}).map(([k, v]) => [k, toEditable(v)])));
      setFreeProperties(toFreeRows(row.properties));
      setLabels(Object.entries(row.labels || {}).map(([k, v]) => ({ k, v })));
      setRole(row.role || '');
      setRoleEngine(seededRoleEngine(row));
      return;
    }
    setRole('');
    setRoleEngine('');
    setPlace(OUTSIDE_ACCOUNTS);
    setSpecificType(initial?.node_type || '');
    setKeys({ ...EMPTY_KEYS, name: initial?.name || '', namespace: initial?.namespace || '', region: initial?.region || '' });
    setDescription('');
    setProperties({});
    setFreeProperties([]);
    setNewKindName('');
    setCategory(DEFAULT_CATEGORY);
    setLabels([]);
  }, [open, row, initial]);

  const places = schema || [];
  const currentPlace = places.find((p) => placeValue(p) === place);
  const kinds = currentPlace?.kinds ?? [];
  const isOutside = place === OUTSIDE_ACCOUNTS;
  const canDefineKinds = isOutside && Boolean(currentPlace?.can_define_kinds);
  const isNewKind = canDefineKinds && specificType === NEW_KIND;
  // A new kind has the key fields of any node outside an account and free properties.
  const kind = isNewKind
    ? {
        specific_type: newKindName.trim(),
        node_type: category,
        key_fields: kinds.find((k) => !k.free_properties)?.key_fields ?? [],
        properties: [],
        free_properties: true,
      }
    : kinds.find((k) => k.specific_type === specificType);
  // An edited declaration of the tenant's own kind is one even before the schema lists it.
  const isCustomKind = Boolean(kind?.free_properties) || (isEdit && isOutside && Boolean(row.specific_type) && row.specific_type !== row.node_type);

  const newKindError = useMemo(() => {
    const name = newKindName.trim();
    if (!isNewKind || !name) {
      return '';
    }
    if (!KIND_NAME_PATTERN.test(name)) {
      return 'Start with a capital letter and use only letters and digits (2-64), e.g. NetworkSwitch.';
    }
    const builtIn = (k) => !k.free_properties && (k.specific_type === name || k.node_type === name);
    if (CATEGORIES.includes(name) || places.some((p) => (p.kinds ?? []).some(builtIn))) {
      return `${name} is a built-in type — pick it as the category, or name the kind differently.`;
    }
    if (kinds.some((k) => k.specific_type === name)) {
      return `${name} is already in the type list — pick it there.`;
    }
    return '';
  }, [isNewKind, newKindName, kinds, places]);

  const freePropertiesError = useMemo(() => {
    if (!isCustomKind) {
      return '';
    }
    const keys = freeProperties.map((r) => r.k.trim()).filter(Boolean);
    const reserved = keys.find((k) => RESERVED_FREE_PROPERTIES.has(k));
    if (reserved) {
      return `“${reserved}” cannot be a property: it is part of the node’s identity or used to match observed traffic.`;
    }
    if (new Set(keys).size !== keys.length) {
      return 'Each property name may be used once.';
    }
    if (keys.length > MAX_FREE_PROPERTIES) {
      return `At most ${MAX_FREE_PROPERTIES} properties.`;
    }
    return '';
  }, [isCustomKind, freeProperties]);

  const placeOptions = useMemo(
    () =>
      places.map((p) =>
        p.cloud_account_id
          ? {
              value: p.cloud_account_id,
              label: [p.account_name || p.account_number || p.cloud_account_id, p.account_number].filter(Boolean).join(' · '),
              group: p.cloud_provider,
            }
          : { value: OUTSIDE_ACCOUNTS, label: 'Not in a connected account', group: 'Other' }
      ),
    [places]
  );

  // Built-in kinds grouped by category; the tenant's own kinds after them, then
  // the entry for a new one.
  const typeOptions = useMemo(() => {
    const builtIn = kinds
      .filter((k) => !k.free_properties)
      .map((k) => ({ value: k.specific_type, label: humanizeType(k.specific_type), group: humanizeType(k.node_type) }))
      .sort((a, b) => a.group.localeCompare(b.group) || a.label.localeCompare(b.label));
    const custom = kinds
      .filter((k) => k.free_properties)
      .map((k) => ({ value: k.specific_type, label: humanizeType(k.specific_type), group: 'Your kinds' }))
      .sort((a, b) => a.label.localeCompare(b.label));
    const newKind = canDefineKinds ? [{ value: NEW_KIND, label: 'New kind…', group: 'Your kinds' }] : [];
    return [...builtIn, ...custom, ...newKind];
  }, [kinds, canDefineKinds]);

  const networkField = kind?.key_fields?.find((f) => f.name === 'network');

  // VPCs of the account, read from the graph — the value is the node id; the
  // server reads the name the key needs off that node.
  useEffect(() => {
    setNetworks([]);
    if (!open || isOutside || !networkField?.pick_node_type) {
      return;
    }
    let cancelled = false;
    setLoadingNetworks(true);
    apiKnowledgeGraph
      .getFilterOptions({ accountIds: [place], nodeTypes: [networkField.pick_node_type] })
      .then((res) => {
        if (cancelled) {
          return;
        }
        const d = res?.data?.data?.kg_get_filter_options?.data ?? {};
        const keysList = d.node_keys ?? [];
        const ids = d.node_ids ?? [];
        setNetworks(keysList.map((k, i) => ({ value: ids[i], label: networkLabel(k) })).filter((o) => o.value));
      })
      .catch((err) => {
        console.error('Failed to load networks:', err);
        snackbar.error('Failed to load the networks for this account.');
      })
      .finally(() => !cancelled && setLoadingNetworks(false));
    return () => {
      cancelled = true;
    };
  }, [open, place, isOutside, networkField?.pick_node_type]);

  // Values the graph already holds for the type's namespace / region / resource
  // group, read from the nodes' query attributes. Editing locks the key fields,
  // so only on declare.
  const suggestedFields = (kind?.key_fields ?? []).filter((f) => SUGGESTED_KEY_FIELDS.includes(f.name)).map((f) => f.name);
  const suggestedFieldsKey = suggestedFields.join(',');
  useEffect(() => {
    setKeyOptions({});
    setLoadingKeyOptions(false);
    if (!open || isEdit || !suggestedFieldsKey) {
      return;
    }
    let cancelled = false;
    setLoadingKeyOptions(true);
    const accountIds = isOutside ? undefined : [place];
    // One field's failed lookup leaves only that list empty; typing still works.
    Promise.all(
      suggestedFieldsKey.split(',').map((filterKey) =>
        apiKnowledgeGraph
          .getFilterOptionLabelValues({ filterType: 'attribute', filterKey, accountIds })
          .then((res) => {
            const values = res?.data?.data?.kg_get_filter_values?.data?.values ?? [];
            return [filterKey, values.map((v) => ({ value: v, label: v }))];
          })
          .catch((err) => {
            console.error(`Failed to load ${filterKey} values:`, err);
            return [filterKey, []];
          })
      )
    )
      .then((entries) => !cancelled && setKeyOptions(Object.fromEntries(entries)))
      .finally(() => !cancelled && setLoadingKeyOptions(false));
    return () => {
      cancelled = true;
    };
  }, [open, isEdit, place, isOutside, suggestedFieldsKey]);

  const handlePlaceChange = (next) => {
    setPlace(next || OUTSIDE_ACCOUNTS);
    setSpecificType('');
    setKeys((prev) => ({ ...EMPTY_KEYS, name: prev.name }));
    setProperties({});
    setFreeProperties([]);
  };

  const handleTypeChange = (next) => {
    setSpecificType(next || '');
    setKeys((prev) => ({ ...prev, network: '' }));
    setProperties({});
    setFreeProperties([]);
  };

  const setKey = (name) => (next) => setKeys((prev) => ({ ...prev, [name]: next }));

  const missingRequired = (kind?.key_fields ?? []).some((f) => f.required && !String(keys[f.name] || '').trim());
  const newKindIncomplete = isNewKind && (!newKindName.trim() || Boolean(newKindError));
  const canSubmit = !freePropertiesError && (isEdit || (kind && !missingRequired && !newKindIncomplete));

  const shapeOf = (name) => kind?.properties?.find((p) => p.name === name)?.shape;

  const setProperty = (name) => (next) => setProperties((prev) => ({ ...prev, [name]: next }));
  // The "Acts as" row edits the role and its engine; a type whose schema has
  // its own role or engine field shows that through the row, not twice.
  const fieldProperties = (kind?.properties ?? []).filter((p) => p.shape !== 'map' && !ROLE_FIELD_NAMES.has(p.name));
  const mapProperties = (kind?.properties ?? []).filter((p) => p.shape === 'map');
  const kindHasEngine = !isCustomKind && (kind?.properties ?? []).some((p) => p.name === 'engine');

  const cleanedProperties = () => {
    if (isCustomKind) {
      return Object.fromEntries(freeProperties.filter((r) => r.k.trim()).map((r) => [r.k.trim(), fromFreeValue(r)]));
    }
    const cleaned = Object.fromEntries(
      Object.entries(properties)
        .map(([k, v]) => [k, fromEditable(v, shapeOf(k))])
        .filter(([, v]) => v !== undefined && v !== null)
    );
    // The row's engine is also the declared engine when the type has one.
    if (kindHasEngine) {
      if (roleEngine.trim()) {
        cleaned.engine = roleEngine.trim();
      } else {
        delete cleaned.engine;
      }
    }
    return cleaned;
  };

  const cleanedLabels = () => Object.fromEntries(labels.filter((l) => l.k.trim()).map((l) => [l.k.trim(), l.v.trim()]));

  // Sets or removes the edited node's role when it changed. Throws with the
  // server's message when the role action refuses.
  const syncEditedRole = async () => {
    const engine = roleEngine.trim();
    // Compared with what the form was seeded with: a role row may have no
    // engine while the declaration's own engine property fills the field.
    const was = { role: row.role || '', engine: seededRoleEngine(row) };
    if (role === was.role && (!role || engine === was.engine)) {
      return {}; // unchanged: the saved row already carries it
    }
    const res = role
      ? await apiKnowledgeGraph.setNodeRole({ node_id: row.kg_node_id, role, engine })
      : await apiKnowledgeGraph.removeNodeRole({ node_id: row.kg_node_id });
    const errors = res?.data?.errors;
    if (errors?.length) {
      throw new Error(errors[0]?.message ?? 'Unknown error');
    }
    if (!role) {
      return { role: undefined, engine: undefined };
    }
    // The server stores the role normalized ("ETL Worker" → "etl-worker"):
    // show what it stored, not what was typed.
    const stored = res?.data?.data?.kg_upsert_node_role?.data?.node?.properties;
    return { role: stored?.role || role, engine: (stored ? stored.engine : engine) || undefined };
  };

  const handleSubmit = async () => {
    setSubmitting(true);
    setExistingNodeId('');
    try {
      if (isEdit) {
        const res = await apiKnowledgeGraph.updateManualNode({
          id: row.id,
          node: { description: description.trim(), properties: cleanedProperties(), labels: cleanedLabels() },
        });
        const errors = res?.data?.errors;
        if (errors?.length) {
          snackbar.error(`Save failed: ${errors[0]?.message ?? 'Unknown error'}`);
          return;
        }
        const updated = res?.data?.data?.kg_update_manual_node?.data;
        try {
          const nextRole = await syncEditedRole();
          resetNodeRoleVocabulary(); // a new custom role is suggested from now on
          snackbar.success('Node updated.');
          onSaved(updated ? { ...updated, ...nextRole } : updated);
        } catch (roleErr) {
          snackbar.error(`Node updated, but its role could not be changed: ${roleErr.message}`);
          onSaved(updated);
        }
        return;
      }

      const request = {
        name: keys.name.trim(),
        description: description.trim(),
        properties: cleanedProperties(),
        labels: cleanedLabels(),
      };
      if (role) {
        request.role = role;
        if (roleEngine.trim()) {
          request.engine = roleEngine.trim();
        }
      }
      if (isOutside) {
        request.node_type = kind.node_type;
        if (isCustomKind) {
          request.specific_type = kind.specific_type;
        }
        if (keys.namespace.trim()) {
          request.namespace = keys.namespace.trim();
        }
        if (keys.region.trim()) {
          request.region = keys.region.trim();
        }
      } else {
        // Send exactly the key fields this type declares, whatever they are: a
        // cloud resource has a region (and maybe a VPC or resource group), a
        // Kubernetes one a namespace. Reading the list rather than naming each
        // field keeps a new key field working without a change here.
        request.cloud_account_id = place;
        request.specific_type = kind.specific_type;
        for (const f of kind.key_fields) {
          if (f.name !== 'name' && f.name !== 'network') {
            request[f.name] = String(keys[f.name] || '').trim();
          }
        }
        if (keys.network) {
          request.network_node_id = keys.network;
        }
      }
      const res = await apiKnowledgeGraph.createManualNode(request);
      const errors = res?.data?.errors;
      if (errors?.length) {
        const existing = existingNodeIdOf(errors);
        if (existing) {
          setExistingNodeId(existing);
          return;
        }
        snackbar.error(`Declare failed: ${errors[0]?.message ?? 'Unknown error'}`);
        return;
      }
      snackbar.success('Node declared.');
      resetNodeRoleVocabulary(); // a new custom role is suggested from now on
      onSaved(res?.data?.data?.kg_create_manual_node?.data);
    } catch (err) {
      console.error('Manual node save failed:', err);
      snackbar.error('Save failed.');
    } finally {
      setSubmitting(false);
    }
  };

  const identityHelp = isEdit ? 'Decides the node’s identity — to change it, delete this node and declare it again.' : undefined;

  return (
    <Modal width='md' title={isEdit ? 'Edit Manual Node' : 'Declare Node'} open={open} handleClose={onClose} onClose={onClose}>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4], p: ds.space[4] }}>
        <Typography sx={{ fontSize: ds.text.small, color: ds.gray[500], lineHeight: 1.5 }}>
          Declare a resource the Knowledge Graph has not discovered, so dependencies can point at it. In a connected account the node is keyed exactly
          as the collector keys the same resource — when the resource is later collected the two become one node.
        </Typography>

        {existingNodeId && (
          <Banner
            tone='warning'
            surface='section'
            title='Already in the graph'
            message='The collector already provides this resource. Point your dependency at that node instead of declaring a second one.'
            actions={onUseExisting ? [{ label: 'Use existing node', onClick: () => onUseExisting(existingNodeId) }] : undefined}
          />
        )}

        <Form variant='stacked' density='compact'>
          <Form.Row ratio={[1, 1]}>
            <Form.Field label='Where does it live?' required helperText={identityHelp}>
              <Select
                size='sm'
                options={placeOptions}
                value={place}
                onChange={handlePlaceChange}
                grouped
                required
                disabled={isEdit}
                id='manual-node-place'
              />
            </Form.Field>
            <Form.Field label='Type' required>
              <Select
                size='sm'
                options={typeOptions}
                value={specificType}
                onChange={handleTypeChange}
                grouped
                defaultGroupsOpen
                required
                placeholder='Pick a type'
                disabled={isEdit}
                id='manual-node-type'
              />
            </Form.Field>
          </Form.Row>

          {isOutside && !isEdit && (
            <Callout
              tone='info'
              message='A node outside your connected accounts can never be matched by a collector. If the resource is in a connected account, pick that account so the two merge when it is discovered.'
            />
          )}

          {isNewKind && (
            <Form.Row ratio={[1, 1]}>
              <Form.Field
                label='Kind name'
                required
                error={newKindError || undefined}
                helperText='Your own type, e.g. NetworkSwitch. Once it exists anyone who can declare nodes can add more of it.'
              >
                <Input size='sm' value={newKindName} onChange={setNewKindName} placeholder='NetworkSwitch' data-testid='manual-node-kind-name' />
              </Form.Field>
              <Form.Field label='Category' required helperText='The built-in type it behaves as on the map and in impact.'>
                <Select
                  size='sm'
                  options={CATEGORY_OPTIONS}
                  value={category}
                  onChange={(next) => setCategory(next || DEFAULT_CATEGORY)}
                  required
                  id='manual-node-category'
                />
              </Form.Field>
            </Form.Row>
          )}

          {kind && (
            <Form.Section title='Identity' description='These fields decide which resource this is.'>
              <Form.Row ratio={kind.key_fields.map(() => 1)}>
                {kind.key_fields.map((f) => (
                  <Form.Field key={f.name} label={f.label} required={f.required} helperText={f.hint}>
                    {f.pick_node_type ? (
                      <Select
                        size='sm'
                        options={networks}
                        value={keys.network}
                        onChange={(next) => setKey('network')(next || '')}
                        loading={loadingNetworks}
                        placeholder={networks.length || loadingNetworks ? 'Pick a VPC' : 'No VPCs in this account’s graph'}
                        disabled={isEdit}
                        id='manual-node-network'
                      />
                    ) : SUGGESTED_KEY_FIELDS.includes(f.name) && !isEdit ? (
                      <Select
                        size='sm'
                        options={withCurrent(keyOptions[f.name] ?? [], keys[f.name])}
                        value={keys[f.name] || null}
                        onChange={(next) => setKey(f.name)(next || '')}
                        onCreateOption={(next) => setKey(f.name)(next)}
                        loading={loadingKeyOptions}
                        placeholder={`Pick or type a ${f.label.toLowerCase()}`}
                        id={`manual-node-${f.name}`}
                      />
                    ) : (
                      <Input size='sm' value={keys[f.name] || ''} onChange={setKey(f.name)} disabled={isEdit} data-testid={`manual-node-${f.name}`} />
                    )}
                  </Form.Field>
                ))}
              </Form.Row>
            </Form.Section>
          )}

          {kind && (
            <CollapsableCard
              header={<Typography sx={{ fontSize: ds.text.small, fontWeight: ds.weight.semibold }}>More details</Typography>}
              elevation='flat'
              defaultOpen={isEdit || isCustomKind}
            >
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }}>
                <Form.Field label='Description'>
                  <Input size='sm' value={description} onChange={setDescription} placeholder='What it is and who owns it' />
                </Form.Field>
                <Form.Row ratio={[1, 1]}>
                  <Form.Field
                    label='Acts as'
                    helperText='What the node does: pick a role or type your own. The graph, its filters and the assistant use it.'
                  >
                    <NodeRolePicker
                      roles={roles}
                      custom={custom}
                      value={role}
                      onChange={setRole}
                      noneLabel='Nothing in particular'
                      placeholder='Nothing in particular'
                      id='manual-node-role'
                    />
                  </Form.Field>
                  <Form.Field label='Engine' helperText='Optional: postgres, redis, kafka, … It sets the icon shown on the node.'>
                    <Input
                      size='sm'
                      value={roleEngine}
                      onChange={setRoleEngine}
                      placeholder='postgres'
                      disabled={!role && !kindHasEngine}
                      data-testid='manual-node-role-engine'
                    />
                  </Form.Field>
                </Form.Row>
                {isCustomKind && (
                  <>
                    <KeyValueEditor title='Properties' addLabel='Add property' rows={freeProperties} onChange={setFreeProperties} />
                    {freePropertiesError && <Callout tone='critical' message={freePropertiesError} />}
                  </>
                )}
                {fieldProperties.length > 0 && (
                  <Box sx={{ display: 'grid', gridTemplateColumns: 'repeat(2, minmax(0, 1fr))', gap: ds.space[3] }}>
                    {fieldProperties.map((p) => (
                      <Form.Field key={p.name} label={p.name} helperText={p.shape === 'list' ? 'Separate values with commas' : undefined}>
                        <Input size='sm' value={String(properties[p.name] ?? '')} onChange={setProperty(p.name)} />
                      </Form.Field>
                    ))}
                  </Box>
                )}
                {mapProperties.map((p) => (
                  <KeyValueEditor
                    key={p.name}
                    title={p.name}
                    addLabel='Add entry'
                    rows={Array.isArray(properties[p.name]) ? properties[p.name] : []}
                    onChange={setProperty(p.name)}
                  />
                ))}
                <KeyValueEditor title='Labels' addLabel='Add label' rows={labels} onChange={setLabels} />
              </Box>
            </CollapsableCard>
          )}
        </Form>

        <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[2], pt: ds.space[1] }}>
          <Button tone='secondary' size='md' onClick={onClose} disabled={submitting}>
            Cancel
          </Button>
          <Button
            tone='primary'
            size='md'
            onClick={handleSubmit}
            disabled={!canSubmit || submitting}
            loading={submitting}
            data-testid='manual-node-submit'
          >
            {isEdit ? 'Save' : 'Declare'}
          </Button>
        </Box>
      </Box>
    </Modal>
  );
};

EditManualNodeDialog.propTypes = {
  open: PropTypes.bool.isRequired,
  row: PropTypes.object,
  // Prefill from an unmatched dependency endpoint: { node_type, name, namespace, region }.
  initial: PropTypes.object,
  schema: PropTypes.array,
  onClose: PropTypes.func.isRequired,
  onSaved: PropTypes.func.isRequired,
  // Offered when the resource is already in the graph (from the dependency flow).
  onUseExisting: PropTypes.func,
};

export default EditManualNodeDialog;
