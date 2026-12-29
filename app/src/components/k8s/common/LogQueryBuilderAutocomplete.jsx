import { useState, useRef, useEffect, useCallback, memo } from 'react';
import {
  Box,
  TextField,
  Paper,
  Typography,
  List,
  ListItem,
  ListItemText,
  InputAdornment,
  Popper,
  CircularProgress,
  ListItemButton,
} from '@mui/material';
import {
  Label as LabelIcon,
  FilterList as FilterIcon,
  Search as SearchIcon,
  Close as CloseIcon,
  InfoOutlined as InfoIcon,
  Storage as ValueIcon,
  WarningAmber as WarningIcon,
  Add as AddIcon,
} from '@mui/icons-material';
import SafeIcon from '@shared/icons/SafeIcon';
import { DeleteIconRed } from '@assets';
import { toast as snackbar } from '@ui/Toast';
import { parseHttpResponseBodyMessage } from 'src/utils/common';
import observability from '@api1/observability';
import FilterDropdown from '@ui/FilterDropdown';
import { Button as DsButton } from '@ui/Button';
import { Chip as DsChip } from '@ui/Chip';
import { Input } from '@ui/Input';
import DsTooltip from '@ui/Tooltip';
import { generateQuery, groupSameLabelChips, isPromQLFamilyProvider } from './LogGenerateQuery';
import { getLineOperators } from './QueryBuilder';
import { getOperatorsForLabel, getOperatorDisplayLabel, narrowOperatorsForLabel, normalizeLegacyOperator } from './operatorCatalog';

// TODO: move server-side when service_map/knowledge_graph gain a backend
// GetSupportedOperators. Both are served by triage/service_map.go and
// traces/knowledge_graph_service.go which don't implement the LogSource /
// TraceSource operator interface today.
const SERVICE_MAP_OPERATORS = [
  { value: '_eq', label: '= (equals)', description: 'Exact match' },
  { value: '_neq', label: '!= (not equals)', description: 'Not equal to' },
  { value: '_lt', label: '< (less than)', description: 'Less than a given value' },
  { value: '_lte', label: '<= (less than or equal)', description: 'Less than or equal to a given value' },
  { value: '_gt', label: '> (greater than)', description: 'Greater than a given value' },
  { value: '_gte', label: '>= (greater than or equal)', description: 'Greater than or equal to a given value' },
  { value: '_in', label: 'IN (in list)', description: 'Matches any value in the list' },
  { value: '_not_in', label: 'NOT IN (not in list)', description: 'Does not match any value in the list' },
  { value: '_like', label: 'LIKE (pattern match)', description: 'Matches using SQL LIKE pattern (e.g. %value%)' },
  { value: '_nlike', label: 'NOT LIKE (not pattern match)', description: 'Does not match SQL LIKE pattern' },
  { value: '_contains', label: 'CONTAINS', description: 'Checks if value contains a substring' },
  { value: '_ilike', label: 'ILIKE (case-insensitive like)', description: 'Case-insensitive pattern match' },
  { value: '_has_key', label: 'HAS KEY', description: 'Checks if JSON/Map has the given key' },
  { value: '_is_null', label: 'IS NULL', description: 'Checks if the value is null' },
  { value: '_between', label: 'BETWEEN', description: 'Checks if value lies within a range' },
];

const KNOWLEDGE_GRAPH_OPERATORS = [{ value: '=', label: '= (equals)', description: 'Exact match' }];

// Number of filter chips shown inline before the rest collapse into a +N tooltip.
const CHIP_LIMIT = 6;
// Max chars rendered inside a chip before its label truncates and reveals on hover.
const CHIP_CHAR_LIMIT = 40;

import cache from '@lib/cache';
import { v4 as uuidv4 } from 'uuid';
import apiKubernetes1 from '@api1/kubernetes1';
import { filterValueLabels } from '@components/knowledge-graph/kgFilterCascade';
import { ds } from '@utils/colors';

// Normalize legacy UI operator values (CONTAINS, NOT ILIKE, =, ...) on chips
// and line operations so hydrated state from URL params, persisted blocks, or
// saved queries matches the backend-token vocabulary the catalog now emits.
// service_map/knowledge_graph are opted out — they consume chip.operator verbatim
// and keep their own legacy vocabularies (see LogGenerateQuery.js service_map branch).
const shouldNormalizeOperators = (provider) => provider !== 'service_map' && provider !== 'knowledge_graph';
const normalizeChip = (chip) => (chip?.operator ? { ...chip, operator: normalizeLegacyOperator(chip.operator) } : chip);
const normalizeOperation = (op) => (op?.op ? { ...op, op: normalizeLegacyOperator(op.op) } : op);

// Grafana-style chaining for the Prometheus label-value picker:
// scope a label's value lookup by the other label=value chips already selected, so
// picking `pod` after `namespace=foo` only offers pods that exist in that namespace.
// Only operators the backend's PromQL matcher builder supports qualify (GetSupportedOperators);
// the label currently being queried is excluded so its own dropdown doesn't self-filter.
const PROMQL_MATCHER_OPERATORS = ['_eq', '_neq', '_regex'];
const escapeRegExpValue = (value) => (typeof value === 'string' ? value : '').replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
const buildLabelMatchersForScoping = (queryItems, excludeLabel) => {
  const byLabel = new Map();
  (queryItems || []).forEach((chip) => {
    const operator = normalizeLegacyOperator(chip.operator);
    if (chip.label === excludeLabel || !chip.value || !PROMQL_MATCHER_OPERATORS.includes(operator)) return;
    if (!byLabel.has(chip.label)) byLabel.set(chip.label, []);
    byLabel.get(chip.label).push({ operator, value: chip.value });
  });

  const matchers = [];
  byLabel.forEach((entries, label) => {
    if (entries.length === 1) {
      matchers.push({ label, operator: entries[0].operator, value: entries[0].value });
      return;
    }
    // Multiple chips on the same label (e.g. two `namespace=` selections) mean OR in the
    // UI, which a repeated `=` matcher can't express in PromQL -- `{namespace="a",
    // namespace="b"}` ANDs to zero series instead. Collapse same-label `_eq` entries into
    // one regex-alternation matcher; anything else (mixed/non-eq operators) has no single
    // correct combination, so skip scoping by that label rather than guess wrong.
    if (entries.every((e) => e.operator === '_eq')) {
      matchers.push({ label, operator: '_regex', value: entries.map((e) => escapeRegExpValue(e.value)).join('|') });
    }
  });
  return matchers;
};

// Loki counterpart of buildLabelMatchersForScoping above:
// scope a label's value lookup by sibling chips as a LogQL stream selector, the same
// chaining the Prometheus picker got. LogQL selectors use the same four matcher
// operators as PromQL (=, !=, =~, !~); GetSupportedOperators() in loki.go also lists
// contains/like-family operators, but those are line/label filters valid only in the
// query pipeline, not inside `{...}`, so they're excluded here.
const LOKI_SELECTOR_OPERATORS = ['_eq', '_neq', '_regex', '_nregex'];
const renderLokiMatcher = (label, operator, value) => {
  switch (operator) {
    case '_neq':
      return `${label}!="${value}"`;
    case '_regex':
      return `${label}=~"${value}"`;
    case '_nregex':
      return `${label}!~"${value}"`;
    default:
      return `${label}="${value}"`;
  }
};
const buildLokiSelectorForScoping = (queryItems, excludeLabel) => {
  const byLabel = new Map();
  (queryItems || []).forEach((chip) => {
    const operator = normalizeLegacyOperator(chip.operator);
    if (chip.label === excludeLabel || !chip.value || !LOKI_SELECTOR_OPERATORS.includes(operator)) return;
    if (!byLabel.has(chip.label)) byLabel.set(chip.label, []);
    byLabel.get(chip.label).push({ operator, value: chip.value });
  });

  const matchers = [];
  byLabel.forEach((entries, label) => {
    if (entries.length === 1) {
      matchers.push({ label, operator: entries[0].operator, value: entries[0].value });
      return;
    }
    // Same merge rule as buildLabelMatchersForScoping: a label can only appear once in a
    // selector, so collapse same-label `=` chips into `=~"a|b"` and same-label `!=` chips
    // into `!~"a|b"`. Any other combination has no single valid matcher -- skip scoping by
    // that label rather than guess wrong.
    if (entries.every((e) => e.operator === '_eq')) {
      matchers.push({ label, operator: '_regex', value: entries.map((e) => escapeRegExpValue(e.value)).join('|') });
    } else if (entries.every((e) => e.operator === '_neq')) {
      matchers.push({ label, operator: '_nregex', value: entries.map((e) => escapeRegExpValue(e.value)).join('|') });
    }
  });
  if (matchers.length === 0) return '';

  // Loki rejects a selector with no positive (=, =~) matcher at all -- "queries require
  // at least one regexp or equality matcher that does not have an empty-compatible
  // value" (reproduced live: a lone `!=`/`!~` chip, or an all-`!=` merge, errors the
  // lookup outright). Mirrors the fallback loki.go's extractLabelSelectors already
  // applies to the real submitted query: prepend a catch-all positive match on the
  // first matcher's label so the selector stays valid.
  if (!matchers.some((m) => m.operator === '_eq' || m.operator === '_regex')) {
    matchers.unshift({ label: matchers[0].label, operator: '_regex', value: '.+' });
  }
  return `{${matchers.map((m) => renderLokiMatcher(m.label, m.operator, m.value)).join(',')}}`;
};

// Log providers whose label-value lookup applies `current_filters` (#43218). Mirrors the
// backend's ScopedLogLabelValuesSource (the LabelValuesApplyCurrentFilters marker in
// api-server observability); since #43179 logs_list_label_values refuses current_filters
// for any other source, so the two lists must change together. Loki is not listed: its
// lookup is scoped through the request.query selector above.
const CURRENT_FILTERS_LOG_PROVIDERS = ['otel_clickhouse', 'splunk_enterprise'];
// gqlStringify inlines the map as a GraphQL object literal, whose keys must be Names.
const GRAPHQL_NAME_KEY = /^[_A-Za-z][_0-9A-Za-z]*$/;
// Fields that hold the log line rather than a label; never a scope.
const LINE_TEXT_FIELDS = ['content', 'message', '_body', 'body', 'log', '_raw'];

// Builds `current_filters` ({label: value}) for a scoped value lookup from the sibling
// chips. The contract is equality only, as the backend's own otherExactFilters scopes:
// one normalized `_eq` chip per label, on a label the builder knows, keyed by a GraphQL
// Name (so a dotted Splunk field does not narrow the list), never a line-text field, and
// never the label being listed. Any other chip leaves the list unscoped, which can show
// extra values but never hides a valid one.
const buildExactFiltersForScoping = (queryItems, excludeLabel, knownLabels) => {
  const known = new Set((knownLabels || []).map((l) => l.label || l.index || l.field));
  const chipCount = new Map();
  (queryItems || []).forEach((chip) => chipCount.set(chip.label, (chipCount.get(chip.label) || 0) + 1));

  const filters = {};
  (queryItems || []).forEach((chip) => {
    const label = chip?.label;
    if (
      normalizeLegacyOperator(chip?.operator) !== '_eq' ||
      typeof chip.value !== 'string' ||
      !chip.value ||
      label === excludeLabel ||
      !known.has(label) ||
      !GRAPHQL_NAME_KEY.test(label) ||
      LINE_TEXT_FIELDS.includes(label) ||
      chipCount.get(label) > 1
    ) {
      return;
    }
    filters[label] = chip.value;
  });
  return filters;
};

// For PromQL-family providers (isPromQLFamilyProvider), a label can only appear once
// in a selector's match list. generateQuery can merge repeated `=` or repeated `!=`
// chips on the same label into one regex matcher, but any other combination (mixing
// `=`/`!=`, or anything alongside `_regex`/`_nregex`) has no single valid PromQL
// matcher -- block adding that chip instead of silently building a query that will
// fail. Returns a user-facing reason, or null
// when the chip is fine to add.
//
// Knowledge Graph sends its chips as one object keyed by name (labels / attributes are
// map[string]string on the backend), so a second chip for the same key silently
// replaced the first in the request while both stayed on screen (#42120). A node has
// one value per key, so the pair could never match under AND anyway -- block it.
const MATCHER_OPERATORS = ['_eq', '_neq', '_regex', '_nregex'];
const describeChipConflict = (queryItems, label, operator, logProvider, providerType) => {
  if (logProvider === 'knowledge_graph') {
    return (queryItems || []).some((chip) => chip.label === label)
      ? `"${label}" already has a filter. A node has only one value for it, so remove that chip first to filter on a different value.`
      : null;
  }
  const normalizedOperator = normalizeLegacyOperator(operator);
  if (!isPromQLFamilyProvider(logProvider, providerType) || !MATCHER_OPERATORS.includes(normalizedOperator)) {
    return null;
  }
  const existingOperators = (queryItems || []).filter((chip) => chip.label === label).map((chip) => normalizeLegacyOperator(chip.operator));
  if (existingOperators.length === 0) {
    return null;
  }
  const combined = new Set([...existingOperators, normalizedOperator]);
  const mergeable = combined.size === 1 && (combined.has('_eq') || combined.has('_neq'));
  if (mergeable) {
    return null;
  }
  return `"${label}" already has a filter with a different operator -- only repeating "=" or only repeating "!=" on the same label is supported.`;
};

const normalizeBlock = (block) => ({
  ...block,
  queryItems: Array.isArray(block?.queryItems) ? block.queryItems.map(normalizeChip) : block?.queryItems,
  operations: Array.isArray(block?.operations) ? block.operations.map(normalizeOperation) : block?.operations,
});

const TruncatedTooltip = memo(({ title, children }) => {
  const [open, setOpen] = useState(false);

  const handleMouseEnter = useCallback((e) => {
    const el = e.currentTarget;
    if (el.scrollWidth > el.clientWidth) setOpen(true);
  }, []);

  const handleMouseLeave = useCallback(() => setOpen(false), []);

  return (
    <DsTooltip
      title={title}
      open={open}
      placement='top'
      disableHoverListener
      disableFocusListener
      disableTouchListener
      componentsProps={{ popper: { style: { zIndex: 1600 } } }}
    >
      <span
        onMouseEnter={handleMouseEnter}
        onMouseLeave={handleMouseLeave}
        style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', display: 'block' }}
      >
        {children}
      </span>
    </DsTooltip>
  );
});

// Knowledge-Graph-only segmented chip: key | operator | value fused into one
// rounded rect (mono), each segment tinted. Gated to logProvider ===
// 'knowledge_graph' so logs / service-map keep their DsChip 'tag' rendering.
// Presentation only — dismissal reuses the caller's handleChipDelete.
// Each truncating segment is a flex cell (fills chip height, centers content)
// wrapping a block <span> — text-overflow:ellipsis does NOT apply to a flex
// element, so the ellipsis must live on an inner block. minWidth:0 lets the cell
// shrink below its content so the chip caps at maxWidth:100%. Hoisted (static, no
// props/state) so they aren't re-allocated per chip render.
const KG_CHIP_CELL_SX = { minWidth: 0, overflow: 'hidden', display: 'flex', alignItems: 'center', px: 'var(--ds-space-2)' };
const KG_CHIP_ELLIPSIS_SX = { overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' };

const KgSegmentedChip = ({ chipKey, operator, value, onDismiss }) => {
  return (
    <DsTooltip title={`${chipKey} ${operator} ${value}`} placement='top' componentsProps={{ popper: { style: { zIndex: 1600 } } }}>
      <Box
        sx={{
          display: 'flex',
          alignItems: 'stretch',
          maxWidth: '100%',
          minWidth: 0,
          boxSizing: 'border-box',
          border: '1px solid var(--ds-gray-200)',
          borderRadius: 'var(--ds-radius-sm)',
          overflow: 'hidden',
          fontFamily: 'var(--ds-font-mono)',
          fontSize: 'var(--ds-text-small)',
          lineHeight: 1.6,
          transition: 'box-shadow 120ms var(--ds-motion-ease)',
          '&:hover': { boxShadow: '0 0 0 2px var(--ds-blue-200)' },
        }}
      >
        <Box sx={{ ...KG_CHIP_CELL_SX, backgroundColor: 'var(--ds-background-100)', color: 'var(--ds-gray-700)' }}>
          <Box component='span' sx={KG_CHIP_ELLIPSIS_SX}>
            {chipKey}
          </Box>
        </Box>
        <Box
          component='span'
          sx={{
            flexShrink: 0,
            display: 'flex',
            alignItems: 'center',
            px: 'var(--ds-space-2)',
            backgroundColor: 'var(--ds-blue-100)',
            color: 'var(--ds-blue-700)',
            fontSize: 'var(--ds-text-caption)',
          }}
        >
          {operator}
        </Box>
        <Box sx={{ ...KG_CHIP_CELL_SX, backgroundColor: 'var(--ds-gray-100)', color: 'var(--ds-gray-700)' }}>
          <Box component='span' sx={KG_CHIP_ELLIPSIS_SX}>
            {value}
          </Box>
        </Box>
        <Box
          component='button'
          type='button'
          aria-label='Remove filter'
          onClick={onDismiss}
          sx={{
            flexShrink: 0,
            display: 'flex',
            alignItems: 'center',
            px: 'var(--ds-space-1)',
            border: 'none',
            background: 'transparent',
            cursor: 'pointer',
            color: 'var(--ds-gray-400)',
            transition: 'color 120ms var(--ds-motion-ease), background-color 120ms var(--ds-motion-ease)',
            '&:hover': { color: 'var(--ds-red-600)', backgroundColor: 'var(--ds-red-100)' },
          }}
        >
          <CloseIcon sx={{ fontSize: 'var(--ds-text-body)' }} />
        </Box>
      </Box>
    </DsTooltip>
  );
};

// Rich "Filter by <heading>" help popover — guided flow + quick input + keyboard
// shortcuts + tips. Rendered only by the KG section-header ⓘ, so its copy names the
// Knowledge Graph's operators (KNOWLEDGE_GRAPH_OPERATORS) and keys; the in-field ⓘ
// for logs / service-map keeps its own inline copy in the render below.
export const PropertyFilterHelp = ({ heading }) => (
  <Box>
    <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-semibold)', color: 'var(--ds-gray-700)', mb: 0 }}>
      Filter by {heading}
    </Typography>
    <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mb: ds.space[3] }}>
      {heading === 'Attribute'
        ? 'Attributes are resource-level metadata (e.g. cluster, namespace, pod).'
        : 'Labels are the key/value tags on a node (e.g. app, environment, team).'}
    </Typography>

    <Typography
      sx={{
        fontSize: 'var(--ds-text-caption)',
        fontWeight: 'var(--ds-font-weight-semibold)',
        color: 'var(--ds-gray-600)',
        mb: ds.space[1],
        textTransform: 'uppercase',
        letterSpacing: '0.5px',
      }}
    >
      Guided Flow
    </Typography>
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
      {[
        `Click the selector and pick ${heading === 'Attribute' ? 'an' : 'a'} ${heading.toLowerCase()} from the dropdown`,
        'Choose the = operator (the only one the Knowledge Graph supports)',
        `Select a value for that ${heading.toLowerCase()}`,
        'Filter is applied automatically as a chip',
      ].map((text, i) => (
        <Box key={text} sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[2] }}>
          <Typography
            sx={{
              fontSize: 'var(--ds-text-caption)',
              fontWeight: 'var(--ds-font-weight-semibold)',
              color: 'var(--ds-blue-600)',
              background: 'var(--ds-blue-100)',
              padding: 'var(--ds-space-1)',
              borderRadius: 'var(--ds-radius-pill)',
              width: ds.space[4],
              minWidth: ds.space[4],
              textAlign: 'center',
            }}
          >
            {i + 1}
          </Typography>
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)' }}>{text}</Typography>
        </Box>
      ))}
    </Box>

    {/* Free-text shortcut */}
    <Box sx={{ mt: ds.space[3], pt: ds.space[3], borderTop: '1px solid var(--ds-blue-300)' }}>
      <Typography
        sx={{
          fontSize: 'var(--ds-text-caption)',
          fontWeight: 'var(--ds-font-weight-semibold)',
          color: 'var(--ds-gray-600)',
          mb: ds.space[1],
          textTransform: 'uppercase',
          letterSpacing: '0.5px',
        }}
      >
        Quick Input
      </Typography>
      <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)', mb: ds.space[1] }}>
        Type the full filter directly and press <strong>Enter</strong>:
      </Typography>
      <Box
        sx={{
          backgroundColor: 'var(--ds-blue-100)',
          borderRadius: 'var(--ds-radius-sm)',
          padding: 'var(--ds-space-1) var(--ds-space-2)',
          fontFamily: ds.font.mono,
          fontSize: 'var(--ds-text-small)',
          color: 'var(--ds-gray-700)',
        }}
      >
        {heading === 'Attribute' ? 'namespace = default' : 'environment = production'}
      </Box>
    </Box>

    {/* Keyboard shortcuts */}
    <Box sx={{ mt: ds.space[3], pt: ds.space[3], borderTop: '1px solid var(--ds-blue-300)' }}>
      <Typography
        sx={{
          fontSize: 'var(--ds-text-caption)',
          fontWeight: 'var(--ds-font-weight-semibold)',
          color: 'var(--ds-gray-600)',
          mb: ds.space[1],
          textTransform: 'uppercase',
          letterSpacing: '0.5px',
        }}
      >
        Keyboard Shortcuts
      </Typography>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
        {[
          { key: '↑ ↓', desc: 'Navigate suggestions' },
          { key: 'Tab', desc: 'Select highlighted suggestion' },
          { key: 'Enter', desc: 'Confirm selection or apply filter' },
          { key: 'Esc', desc: 'Dismiss suggestions' },
        ].map(({ key, desc }) => (
          <Box key={key} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
            <Typography
              component='span'
              sx={{
                fontSize: 'var(--ds-text-caption)',
                fontWeight: 'var(--ds-font-weight-semibold)',
                fontFamily: ds.font.mono,
                color: 'var(--ds-gray-700)',
                backgroundColor: 'var(--ds-blue-100)',
                border: '1px solid var(--ds-blue-300)',
                borderRadius: 'var(--ds-radius-sm)',
                padding: 'var(--ds-space-1) var(--ds-space-1)',
                minWidth: ds.space[6],
                textAlign: 'center',
              }}
            >
              {key}
            </Typography>
            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)' }}>{desc}</Typography>
          </Box>
        ))}
      </Box>
    </Box>

    {/* Multiple filters tip */}
    <Box sx={{ mt: ds.space[3], pt: ds.space[3], borderTop: '1px solid var(--ds-blue-300)' }}>
      <Typography
        sx={{
          fontSize: 'var(--ds-text-caption)',
          fontWeight: 'var(--ds-font-weight-semibold)',
          color: 'var(--ds-gray-600)',
          mb: ds.space[1],
          textTransform: 'uppercase',
          letterSpacing: '0.5px',
        }}
      >
        Tips
      </Typography>
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
        <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[2] }}>
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)' }}>
            Add multiple filters to narrow results — all filters must match (AND)
          </Typography>
        </Box>
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
          <CloseIcon sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)', minWidth: ds.space.mul(0, 7) }} />
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)' }}>Click × on any chip to remove that filter</Typography>
        </Box>
      </Box>
    </Box>
  </Box>
);

const DEFAULT_QUERY_BLOCK = () => ({
  id: 0,
  query_key: uuidv4(),
  selectedMetric: '',
  queryItems: [],
  operations: [],
  aggregator: 'avg',
  aggregatorBy: [],
});

const initializeQueryBlocks = (prebuildQueryBlocks, logProvider) => {
  if (!Array.isArray(prebuildQueryBlocks) || prebuildQueryBlocks.length === 0) {
    return [DEFAULT_QUERY_BLOCK()];
  }
  if (shouldNormalizeOperators(logProvider)) {
    return prebuildQueryBlocks.map(normalizeBlock);
  }
  return prebuildQueryBlocks;
};

// resolveMockOperators returns the operators offered for one label. dataType narrows
// the list to what that label's type accepts — so a numeric column offers =, !=, <, >
// but not =~ / LIKE / contains, which the provider would reject at query time. Omit
// dataType (or pass 'unknown') to get the provider's full list.
//
// service_map / knowledge_graph query their own in-memory graph rather than a log
// backend and carry no label types, so they keep their fixed operator lists.
const resolveMockOperators = (logProvider, operatorDescriptors, dataType) => {
  if (logProvider === 'service_map') return SERVICE_MAP_OPERATORS;
  if (logProvider === 'knowledge_graph') return KNOWLEDGE_GRAPH_OPERATORS;
  return getOperatorsForLabel(operatorDescriptors, 'chip', dataType);
};

const resolveCombinedQuery = (queries) => {
  if (queries.length === 0) {
    return { combinedQuery: '', queryKeys: [''] };
  }
  if (queries.length === 1 && Array.isArray(queries[0].query)) {
    return { combinedQuery: queries[0].query, queryKeys: [queries[0].query_key] };
  }
  if (queries.length > 1 && queries.some((q) => Array.isArray(q.query))) {
    const queryBlock = queries.find((q) => Array.isArray(q.query));
    return queryBlock ? { combinedQuery: queryBlock.query, queryKeys: [queryBlock.query_key] } : { combinedQuery: [], queryKeys: [] };
  }
  const stringQueries = queries.filter((q) => typeof q.query === 'string');
  return {
    combinedQuery: stringQueries.length > 0 ? stringQueries.map((q) => q.query).join('; ') : '',
    queryKeys: stringQueries.length > 0 ? stringQueries.map((q) => q.query_key) : [''],
  };
};

const LogQueryBuilderAutocomplete = ({
  accountId,
  onQueryChange,
  queryItems,
  logProvider,
  providerOverride,
  operatorDescriptors,
  // The field line filters target, threaded from KubernetesLogs via QueryModeSwitcher
  // (#39573). Defaults to the legacy spelling, so the Knowledge Graph and Service Map
  // renderers of this component are unchanged.
  logTextField = 'content',
  params,
  queryOperations = [],
  onQueryItemsChange,
  getLabelsFromProps = [],
  getLabelValuesFromProps = {},
  height = '10vh',
  width = '50%',
  allowMultipleQueries = true,
  deleteDataOnQueryBlockDeletion = (_query_key) => {},
  prebuildQueryBlocks,
  setPrebuildQueryBlocks,
  heading = 'Label',
  providerType = '',
  suggestionsMinWidth = 280,
  kgFilters,
}) => {
  // State for multiple query blocks
  const [queryBlocks, setQueryBlocks] = useState(() => initializeQueryBlocks(prebuildQueryBlocks, logProvider));
  const [activeBlockId, setActiveBlockId] = useState(0);
  const queryBlockIdCounter = useRef(1);
  const hasMultipleBlocks = useRef(false);

  const [inputValue, setInputValue] = useState('');
  const [suggestions, setSuggestions] = useState([]);
  const [showSuggestions, setShowSuggestions] = useState(false);
  const [isSuggestionsCapped, setIsSuggestionsCapped] = useState(false);
  const [selectedIndex, setSelectedIndex] = useState(-1);
  const [currentStep, setCurrentStep] = useState('label');
  const [pendingChip, setPendingChip] = useState({ label: '', operator: '', value: '' });
  const [labels, setLabels] = useState([]);
  const [values, setValues] = useState({});
  // Knowledge graph only: per label, the dropdown label of each value that carries its
  // providers (`us-east1 · GCP`). A ref, because the value suggestions are built right
  // after fetchValuesForLabel resolves, before a state update would be visible.
  const valueLabelsRef = useRef({});
  const [loadingValues, setLoadingValues] = useState(false);
  const [loadingLabels, setLoadingLabels] = useState(false);

  const [metricsList, setMetricsList] = useState([]);
  const [isMetricsLoading, setIsMetricsLoading] = useState(false);

  // KG filters render as flat fields (like the sibling Account / Node Type
  // dropdowns) with segmented chips and a neutral lead icon. Everything below is
  // gated on this so the shared logs / service-map UIs are untouched.
  const isKg = logProvider === 'knowledge_graph';

  // Query block management
  const addQueryBlock = () => {
    hasMultipleBlocks.current = true; // Mark that we've entered multi-block mode
    const newBlock = {
      id: queryBlockIdCounter.current++,
      query_key: uuidv4(),
      selectedMetric: '',
      queryItems: [],
      operations: [],
      aggregator: 'avg',
      aggregatorBy: [],
    };
    setQueryBlocks([...queryBlocks, newBlock]);
    if (setPrebuildQueryBlocks) {
      setPrebuildQueryBlocks([...queryBlocks, newBlock]);
    }
    setActiveBlockId(newBlock.id);
  };

  const removeQueryBlock = (blockId) => {
    if (queryBlocks.length === 1) {
      snackbar.warning('Cannot remove the last query block');
      return;
    }
    const deletedBlock = queryBlocks.find((block) => block.id === blockId);
    deleteDataOnQueryBlockDeletion(deletedBlock.query_key);
    const updatedBlocks = queryBlocks.filter((block) => block.id !== blockId);
    setQueryBlocks(updatedBlocks);
    if (setPrebuildQueryBlocks) {
      setPrebuildQueryBlocks(updatedBlocks);
    }
    // Keep hasMultipleBlocks true to prevent props from overwriting user data
    // Once user has used multiple blocks, we should never sync from props again
    if (activeBlockId === blockId) {
      setActiveBlockId(updatedBlocks[0].id);
    }
  };

  useEffect(() => {
    if (setPrebuildQueryBlocks) {
      setPrebuildQueryBlocks(queryBlocks);
    }
  }, [queryBlocks, setPrebuildQueryBlocks]);

  // Mirror the externally-controlled selectedMetric (e.g. integration-configured
  // default ES index seeded by QueryModeSwitcher) into the internal block state
  // so derived values like activeSelectedMetric pick it up. Only runs while we
  // are still in single-block mode.
  useEffect(() => {
    if (!prebuildQueryBlocks || hasMultipleBlocks.current) return;
    const incoming = prebuildQueryBlocks[0]?.selectedMetric ?? '';
    setQueryBlocks((prev) => {
      if (prev[0]?.selectedMetric === incoming) return prev;
      return prev.map((b, i) => (i === 0 ? { ...b, selectedMetric: incoming } : b));
    });
  }, [prebuildQueryBlocks]);

  const updateQueryBlock = (blockId, updates) => {
    setQueryBlocks((blocks) => blocks.map((block) => (block.id === blockId ? { ...block, ...updates } : block)));
  };

  const getActiveBlock = () => {
    return queryBlocks.find((block) => block.id === activeBlockId) || queryBlocks[0];
  };

  const addOperation = () => {
    const activeBlock = getActiveBlock();
    const defaultOp = getLineOperators(operatorDescriptors)[0]?.value ?? '';
    const newOperations = [...activeBlock.operations, { id: Date.now(), op: defaultOp, value: '' }];
    updateQueryBlock(activeBlock.id, { operations: newOperations });
  };

  const updateOperation = (id, field, newValue) => {
    const activeBlock = getActiveBlock();
    const newOperations = activeBlock.operations.map((op) => (op.id === id ? { ...op, [field]: newValue } : op));
    updateQueryBlock(activeBlock.id, { operations: newOperations });
  };

  const deleteOperation = (id) => {
    const activeBlock = getActiveBlock();
    const newOperations = activeBlock.operations.filter((op) => op.id !== id);
    updateQueryBlock(activeBlock.id, { operations: newOperations });
  };

  const MAX_SUGGESTIONS = 100;
  const DEBOUNCE_DELAY = 150;

  const inputRef = useRef(null);
  const suggestionsRef = useRef(null);
  const chipIdCounter = useRef(0);
  const prevPairRef = useRef({ accountId: null, logProvider: null });
  const debounceTimerRef = useRef(null);

  const resetStates = () => {
    setInputValue('');
    setSuggestions([]);
    setShowSuggestions(false);
    setIsSuggestionsCapped(false);
    setSelectedIndex(-1);
    setCurrentStep('label');
    setPendingChip({ label: '', operator: '', value: '' });
    setLabels([]);
    setValues({});
    setLoadingValues(false);
    setLoadingLabels(false);
    setMetricsList([]);
    setIsMetricsLoading(false);
    if (onQueryChange) {
      onQueryChange({ query: '', queryKeys: [''] });
    }
  };

  useEffect(() => {
    resetStates();
  }, [accountId]);

  // Switching the log provider (provider switcher) must not leave the previous
  // provider's labels/values in the filter. The fetch effects below only
  // *replace* labels on a non-empty response, so a new provider that returns an
  // empty/slow/errored label response would otherwise leave the old provider's
  // labels visible. Clear the provider-specific transient state here (before the
  // fetch effects run) so the builder always reflects the active provider; the
  // fetch effects then repopulate it. Query chips are owned by the parent.
  useEffect(() => {
    setLabels([]);
    setValues({});
    setInputValue('');
    setSuggestions([]);
    setShowSuggestions(false);
    setIsSuggestionsCapped(false);
    setSelectedIndex(-1);
    setCurrentStep('label');
    setPendingChip({ label: '', operator: '', value: '' });
    setMetricsList([]);
    setIsMetricsLoading(false);
  }, [logProvider]);

  // Cleanup debounce timer on unmount
  useEffect(() => {
    return () => {
      if (debounceTimerRef.current) clearTimeout(debounceTimerRef.current);
    };
  }, []);

  useEffect(() => {
    if (
      (logProvider == 'prometheus' ||
        logProvider == 'datadog' ||
        logProvider == 'newrelic' ||
        logProvider == 'dynatrace' ||
        logProvider == 'solarwinds' ||
        logProvider == 'openobserve' ||
        logProvider == 'cubeapm' ||
        logProvider == 'signoz' ||
        logProvider == 'sciencelogic') &&
      providerType == 'metrics'
    ) {
      const fetchMetrics = async () => {
        setIsMetricsLoading(true);
        try {
          // .v2: entries written before the provider was pinned below hold the
          // ACCOUNT DEFAULT provider's metrics under the selected provider's key.
          const cachedPrometheusLabels = cache.getWithSuffix(`${accountId}.${logProvider}.labels.v2`, null, {});
          if (cachedPrometheusLabels) {
            setMetricsList(cachedPrometheusLabels);
          } else {
            setMetricsList([]);
            // Without metric_provider the backend answers from the account default,
            // so picking Datadog on a Prometheus-default account listed Prometheus
            // metrics. Only sent when the caller pinned a provider.
            const res = await observability.metricsList(accountId, providerOverride ? { metricProvider: providerOverride } : undefined);
            // GraphQL errors arrive in the body (res.data.errors); res.errors is never set.
            if (res?.data?.errors?.length) {
              snackbar.error(`Couldn't load metrics: ${parseHttpResponseBodyMessage(res.data)}`);
              return;
            }
            const metricsList = res?.data?.data?.metrics_list_names?.map((m) => m.metric) || [];
            if (metricsList.length) {
              cache.setWithSuffix(`${accountId}.${logProvider}.labels.v2`, metricsList, {}, 60 * 60 * 6);
              setMetricsList(metricsList);
            }
          }
        } catch (err) {
          snackbar.error(`Unexpected error fetching metrics: ${String(err)}`);
        } finally {
          setIsMetricsLoading(false);
        }
      };
      fetchMetrics();
    } else if (logProvider == 'ES' && providerType == 'metrics') {
      const fetchIndexes = async () => {
        setIsMetricsLoading(true);
        try {
          // .v2: pre-fix entries hold the account default's metric names, not indexes.
          const cachedESIndexes = cache.getWithSuffix(`${accountId}.es.metrics.indexes.v2`, null, {});
          if (cachedESIndexes) {
            setMetricsList(cachedESIndexes);
          } else {
            setMetricsList([]);
            // ES answers metrics_list_names with its data-stream names, which is what
            // this picker wants — but only when asked as ES. Unpinned, a Prometheus
            // -default account returned Prometheus metric names into the index list.
            const res = await observability.metricsList(accountId, providerOverride ? { metricProvider: providerOverride } : undefined);
            if (res?.data?.errors?.length) {
              snackbar.error(`failed to fetch indices- ${parseHttpResponseBodyMessage(res.data)}`);
              return;
            }
            const indexList = res?.data?.data?.metrics_list_names?.map((m) => m.metric) || [];
            if (indexList.length) {
              cache.setWithSuffix(`${accountId}.es.metrics.indexes.v2`, indexList, {}, 60 * 60 * 6);
              setMetricsList(indexList);
            }
          }
        } catch (err) {
          snackbar.error(`Unexpected error fetching indices: ${String(err)}`);
        } finally {
          setIsMetricsLoading(false);
        }
      };
      fetchIndexes();
    } else if (logProvider == 'ES') {
      const fetchIndexes = async () => {
        setIsMetricsLoading(true);
        try {
          const cachedESIndexes = cache.getWithSuffix(`${accountId}.es.indexes`, null, {});
          if (cachedESIndexes) {
            setMetricsList(cachedESIndexes);
          } else {
            setMetricsList([]);
            const res = await observability.logIndexList(accountId, providerOverride);
            if (res?.data?.errors?.length) {
              snackbar.error(`failed to fetch indexes - ${parseHttpResponseBodyMessage(res.data)}`);
              return;
            }
            const indexList = res?.data?.data?.logs_list_labels?.map((m) => m.label) || [];
            if (indexList.length) {
              cache.setWithSuffix(`${accountId}.es.indexes`, indexList, {}, 60 * 60 * 6);
              setMetricsList(indexList);
            }
          }
        } catch (err) {
          snackbar.error(`Unexpected error fetching metrics: ${String(err)}`);
        } finally {
          setIsMetricsLoading(false);
        }
      };
      fetchIndexes();
    }
  }, [logProvider, accountId]);

  const activeSelectedMetric = queryBlocks.find((b) => b.id === activeBlockId)?.selectedMetric || '';

  useEffect(() => {
    if (!activeSelectedMetric) return;
    let cancelled = false;
    const fetchLabels = async () => {
      if (
        (logProvider === 'prometheus' ||
          logProvider == 'datadog' ||
          logProvider == 'newrelic' ||
          logProvider == 'dynatrace' ||
          logProvider == 'solarwinds' ||
          logProvider == 'openobserve' ||
          logProvider == 'cubeapm' ||
          logProvider == 'signoz' ||
          logProvider == 'sciencelogic') &&
        providerType == 'metrics'
      ) {
        try {
          setLoadingLabels(true);
          const response = await observability.metricsLabelList(
            accountId,
            activeSelectedMetric,
            providerOverride ? { metricProvider: providerOverride } : undefined
          );
          if (response?.data?.errors) {
            snackbar.error(`Failed to fetch labels - ${response?.data?.error_msg || parseHttpResponseBodyMessage(response?.data)}`);
            return;
          }
          const responseAttributes = (response?.data?.data?.metrics_list_labels || []).filter((l) => l !== '__name__');
          if (!cancelled && responseAttributes.length > 0) {
            setLabels(responseAttributes);
          }
        } catch (err) {
          snackbar.error(`Failed to fetch labels - ${err.message}`);
        } finally {
          if (!cancelled) {
            setLoadingLabels(false);
          }
        }
      } else if (logProvider == 'ES' && providerType == 'metrics') {
        try {
          setLoadingLabels(true);
          const response = await observability.metricsLabelList(
            accountId,
            activeSelectedMetric,
            providerOverride ? { metricProvider: providerOverride } : undefined
          );
          if (response?.data?.errors) {
            snackbar.error(`Failed to fetch labels - ${response?.data?.error_msg || parseHttpResponseBodyMessage(response?.data)}`);
            return;
          }
          const responseAttributes = response?.data?.data?.metrics_list_labels || [];
          if (!cancelled && responseAttributes.length > 0) {
            setLabels(responseAttributes);
          }
        } catch (err) {
          snackbar.error(`Failed to fetch labels - ${err.message}`);
        } finally {
          if (!cancelled) {
            setLoadingLabels(false);
          }
        }
      } else if (logProvider == 'ES') {
        try {
          setLoadingLabels(true);
          const response = await observability.logIndexFields(accountId, activeSelectedMetric);
          if (response?.data?.errors) {
            snackbar.error(`Failed to fetch index fields - ${response?.data?.error_msg || parseHttpResponseBodyMessage(response?.data)}`);
            return;
          }
          const responseAttributes = response?.data?.data?.logs_list_labels || [];
          if (!cancelled && responseAttributes.length > 0) {
            setLabels(responseAttributes);
          }
        } catch (err) {
          snackbar.error(`Failed to fetch labels - ${err.message}`);
        } finally {
          if (!cancelled) {
            setLoadingLabels(false);
          }
        }
      }
    };
    fetchLabels();
    return () => {
      cancelled = true;
    };
    // accountId is the fetch argument and providerType picks the branch, so both
    // must re-run the effect. The two sibling label effects in this file already
    // key on accountId; this one was the outlier.
  }, [logProvider, accountId, providerType, activeBlockId, activeSelectedMetric]);

  useEffect(() => {
    if (
      !logProvider ||
      !accountId ||
      logProvider == 'service_map' ||
      logProvider == 'prometheus' ||
      logProvider == 'knowledge_graph' ||
      providerType == 'metrics'
    ) {
      return;
    }

    const prevPair = prevPairRef.current;
    const currPair = { accountId, logProvider };
    if (prevPair.accountId === accountId && prevPair.logProvider === logProvider) {
      return;
    }
    if (logProvider != 'loki' && logProvider != 'ES') {
      setLoadingLabels(true);
      observability
        .fetchLogLabels({
          account_id: accountId,
          ...(providerOverride ? { log_provider: providerOverride } : {}),
        })
        .then((res) => {
          const responseAttributes = res?.data?.data?.logs_list_labels || [];
          if (responseAttributes.length > 0) {
            setLabels(responseAttributes);
          }
        })
        .finally(() => {
          setLoadingLabels(false);
        });
    } else if (logProvider == 'loki') {
      setLoadingLabels(true);
      observability
        .fetchLogLabels({
          account_id: accountId,
          ...(providerOverride ? { log_provider: providerOverride } : {}),
          request: {
            query: `start=${params.startTime * 1000000}&end=${params.endTime * 1000000}`,
          },
        })
        .then((res) => {
          const responseAttributes = res?.data?.data?.logs_list_labels || [];
          if (responseAttributes.length > 0) {
            setLabels(responseAttributes);
          }
        })
        .finally(() => {
          setLoadingLabels(false);
        });
    }
    prevPairRef.current = currPair;
  }, [logProvider, accountId]);

  useEffect(() => {
    if (logProvider == 'service_map' || logProvider == 'knowledge_graph') {
      setLabels(getLabelsFromProps);
    }
  }, [getLabelsFromProps, logProvider]);

  // The operator list is per-LABEL, not per-provider: a numeric column must not be
  // offered =~ / LIKE / contains, which the backend rejects. Resolve the label's
  // data_type (same lookup fetchValuesForLabel does below) and narrow accordingly.
  // Labels with no known type keep the full list.
  const getLabelDataType = (labelName) => labels.find((l) => (l.label || l.index || l.field) === labelName)?.data_type;

  const operatorsForLabel = (labelName) =>
    narrowOperatorsForLabel(resolveMockOperators(logProvider, operatorDescriptors, getLabelDataType(labelName)), logProvider, labelName);

  // Providers whose logs builder offers line filters (the Operations panel).
  const hasLineOperations = ['loki', 'otel_clickhouse', 'newrelic', 'dynatrace', 'loggly'].includes(logProvider);

  // Prometheus and Loki label-value lookups are scoped by sibling chips
  // (buildLabelMatchersForScoping / buildLokiSelectorForScoping above), so the per-label
  // value cache below goes stale the moment those chips change -- e.g. reopening the `pod`
  // dropdown after swapping `namespace` must refetch, not replay the previous namespace's
  // cached pod list. The CURRENT_FILTERS_LOG_PROVIDERS logs lookups are scoped the same way
  // (buildExactFiltersForScoping), so their cache resets too.
  useEffect(() => {
    if (
      ((logProvider === 'prometheus' || logProvider === 'sciencelogic') && providerType === 'metrics') ||
      logProvider === 'loki' ||
      (CURRENT_FILTERS_LOG_PROVIDERS.includes(logProvider) && providerType === 'logs')
    ) {
      setValues({});
    }
  }, [JSON.stringify(queryBlocks), logProvider, providerType]);

  // Fetch values for a specific label
  const fetchValuesForLabel = async (labelName) => {
    if (values[labelName]) {
      return values[labelName]; // Return cached values
    }

    setLoadingValues(true);
    try {
      const findLabel = labels.find((l) => (l.label || l.index || l.field) === labelName);
      let response = {};

      if (findLabel) {
        if (logProvider === 'service_map') {
          const labelVals = getLabelValuesFromProps[labelName];
          if (labelVals?.length > 0) {
            const labelValues = labelVals.map((e) => e.value);
            setValues((prev) => ({
              ...prev,
              [labelName]: labelValues,
            }));
            return labelValues;
          }
          return [];
        } else if (logProvider === 'knowledge_graph') {
          const res = await apiKubernetes1.knowledgeGraphFilterOptionLabelValues({
            filterType: heading === 'Attribute' ? 'attribute' : 'label',
            filterKey: findLabel.label,
            // Scope candidate values to the user's currently-composed (draft) filters.
            ...(kgFilters || {}),
          });
          const data = res?.data?.data?.kg_get_filter_values?.data;
          const labelValues = data?.values || [];
          valueLabelsRef.current[findLabel.label] = filterValueLabels(labelValues, data?.value_providers);
          setValues((prev) => ({
            ...prev,
            [findLabel.label]: labelValues,
          }));
          return labelValues;
        }
        if (logProvider === 'signoz') {
          response = await observability.fetchLogLabelValues({
            account_id: accountId,
            label_name: findLabel.label,
            ...(providerOverride ? { log_provider: providerOverride } : {}),
            request: {
              filterAttributeKeyDataType: findLabel?.attributes?.dataType || 'string',
              searchText: '',
              tagType: findLabel?.attributes?.type || 'resource',
            },
          });
        } else if (logProvider === 'loki') {
          const activeBlock = getActiveBlock();
          const selector = buildLokiSelectorForScoping(activeBlock?.queryItems, labelName);
          // Request.query is forwarded to the relay as a raw querystring tail on Loki's
          // label-values call (see the pre-existing `start=..&end=..` fallback this is built
          // alongside) -- Loki's real API takes query/start/end as independent params, so the
          // selector has to be added as a `query=` pair in that same string, not sent bare.
          const timeRangeQuery = `start=${params.startTime * 1000000}&end=${params.endTime * 1000000}`;
          response = await observability.fetchLogLabelValues({
            account_id: accountId,
            label_name: findLabel.label,
            ...(providerOverride ? { log_provider: providerOverride } : {}),
            request: {
              query: selector ? `query=${encodeURIComponent(selector)}&${timeRangeQuery}` : timeRangeQuery,
            },
          });
        } else if (
          (logProvider === 'observe' ||
            logProvider === 'loggly' ||
            logProvider === 'azure_app_insights' ||
            logProvider == 'newrelic' ||
            logProvider == 'dynatrace' ||
            logProvider == 'pinot' ||
            logProvider == 'hive' ||
            logProvider == 'openobserve' ||
            logProvider == 'cubeapm' ||
            logProvider == 'splunk_enterprise' ||
            logProvider == 'orion' ||
            logProvider == 'site24x7' ||
            logProvider === 'otel_clickhouse') &&
          providerType == 'logs'
        ) {
          // Only the providers that apply current_filters get them; the rest refuse them.
          const currentFilters = CURRENT_FILTERS_LOG_PROVIDERS.includes(logProvider)
            ? buildExactFiltersForScoping(getActiveBlock()?.queryItems, labelName, labels)
            : {};
          response = await observability.fetchLogLabelValues({
            account_id: accountId,
            label_name: findLabel.label,
            ...(providerOverride ? { log_provider: providerOverride } : {}),
            // Scope the value lookup to the selected range. Providers that scan raw
            // records (OpenObserve) return nothing without a window; the rest ignore it.
            ...(params?.startTime && params?.endTime ? { start_time: params.startTime, end_time: params.endTime } : {}),
            ...(Object.keys(currentFilters).length ? { current_filters: currentFilters } : {}),
            request: {},
          });
        } else if (
          (logProvider === 'prometheus' ||
            logProvider === 'datadog' ||
            logProvider == 'newrelic' ||
            logProvider == 'dynatrace' ||
            logProvider == 'solarwinds' ||
            logProvider == 'openobserve' ||
            logProvider == 'cubeapm' ||
            logProvider == 'signoz' ||
            logProvider == 'sciencelogic') &&
          providerType == 'metrics'
        ) {
          const activeBlock = getActiveBlock();
          response = await observability.metricsLabelValueList(
            accountId,
            findLabel.label,
            {
              metric_name: activeBlock.selectedMetric,
              ...(logProvider === 'prometheus' || logProvider === 'sciencelogic'
                ? { label_matchers: buildLabelMatchersForScoping(activeBlock.queryItems, labelName) }
                : {}),
            },
            providerOverride ? { metricProvider: providerOverride } : undefined
          );
        } else if (logProvider === 'ES' && providerType === 'metrics') {
          const activeBlock = getActiveBlock();
          response = await observability.metricsLabelValueList(
            accountId,
            findLabel.label,
            { metric_name: activeBlock.selectedMetric },
            providerOverride ? { metricProvider: providerOverride } : undefined
          );
        } else if (logProvider === 'ES') {
          const activeBlock = getActiveBlock();
          response = await observability.fetchLogLabelValues({
            account_id: accountId,
            label_name: findLabel.label,
            ...(providerOverride ? { log_provider: providerOverride } : {}),
            request: {
              index: activeBlock.selectedMetric,
            },
          });
        }
        if (response?.data?.errors?.length) {
          snackbar.error(`Failed to fetch values - ${parseHttpResponseBodyMessage(response.data)}`);
        }
        const data = response?.data?.data || {};
        const labelValues = data.logs_list_label_values?.map((d) => d.value) || data.metrics_list_label_values?.map((d) => d.value) || [];

        if (labelValues.length > 0) {
          // Cache the values
          setValues((prev) => ({
            ...prev,
            [labelName]: labelValues,
          }));
        }

        return labelValues;
      }
    } catch (error) {
      console.error('Error fetching values for label:', labelName, error);
      snackbar.error(`Failed to fetch values for ${labelName} - ${error.message}`);
    } finally {
      setLoadingValues(false);
    }

    return [];
  };

  const getAvailableLabels = useCallback(() => {
    // Allow all labels to be used multiple times
    // If wanted to filter already selected label const usedLabels = new Set(chips.map((chip) => chip.label));
    return labels.map((g) => g.label || g.field);
  }, [labels]);

  const filterSuggestions = (suggestions, filter) => {
    if (!filter) {
      return suggestions;
    }
    return suggestions.filter(
      (suggestion) =>
        suggestion.value.toLowerCase().includes(filter.toLowerCase()) ||
        (suggestion.label && suggestion.label.toLowerCase().includes(filter.toLowerCase()))
    );
  };

  const getDisplayValue = () => {
    return inputValue;
  };

  const processSuggestions = async (value) => {
    const parts = value.trim().split(/\s+/);

    if (parts.length === 1) {
      // Only one word - could be label
      setCurrentStep('label');
      setPendingChip({ label: '', operator: '', value: '' });

      // Check if the typed label exists in available labels
      const availableLabels = getAvailableLabels();
      const matchingLabel = availableLabels.find((label) => label.toLowerCase() === parts[0].toLowerCase());

      if (matchingLabel) {
        // Exact match found - show operators immediately
        setPendingChip({ label: matchingLabel, operator: '', value: '' });
        setCurrentStep('operator');

        const operatorSuggestions = operatorsForLabel(matchingLabel).map((op) => ({
          type: 'operator',
          value: op.value,
          label: op.label,
          description: op.description,
        }));
        setIsSuggestionsCapped(false);
        setSuggestions(operatorSuggestions);
        setShowSuggestions(true);
        setSelectedIndex(-1);
        return;
      }

      // Show label suggestions (capped at MAX_SUGGESTIONS)
      const allLabels = getAvailableLabels().map((label) => ({ type: 'label', value: label, label }));
      const allFiltered = filterSuggestions(allLabels, parts[0]);
      const filtered = allFiltered.slice(0, MAX_SUGGESTIONS);
      setIsSuggestionsCapped(allFiltered.length > MAX_SUGGESTIONS);
      setSuggestions(filtered);
      setShowSuggestions(filtered.length > 0);
      setSelectedIndex(-1);
    } else if (parts.length === 2) {
      // Two parts - label + operator (or partial operator)
      const [label, operatorPart] = parts;
      setCurrentStep('operator');
      setPendingChip({ label, operator: '', value: '' });

      // Match against display label, backend token, and normalized legacy
      // value so typing `=` / `CONTAINS` / `_eq` all resolve to the same entry.
      // Matching against the label's own operator list means free text like
      // `status_code =~ 5..` fails to resolve for a numeric column, exactly as the
      // dropdown refuses to offer it.
      const normalizedPart = normalizeLegacyOperator(operatorPart).toLowerCase();
      const matchingOperator = operatorsForLabel(label).find(
        (op) =>
          op.value.toLowerCase() === operatorPart.toLowerCase() ||
          op.value.toLowerCase() === normalizedPart ||
          (op.label && op.label.toLowerCase() === operatorPart.toLowerCase())
      );

      if (matchingOperator) {
        // Value-less operators (exists / is null) create the chip immediately.
        if (
          matchingOperator.value === '_has_key' ||
          matchingOperator.value === '_is_null' ||
          matchingOperator.value === 'exists' ||
          matchingOperator.value === '!exists'
        ) {
          const activeBlock = getActiveBlock();
          const newChip = {
            label,
            operator: matchingOperator.value,
            value: '',
            id: chipIdCounter.current++,
          };
          const updatedChips = [...activeBlock.queryItems, newChip];
          updateQueryBlock(activeBlock.id, { queryItems: updatedChips });
          if (onQueryItemsChange && queryBlocks.length === 1) {
            onQueryItemsChange(updatedChips);
          }
          // A lookup queued by later keystrokes would re-arm the step for this label (#41139).
          if (debounceTimerRef.current) clearTimeout(debounceTimerRef.current);
          setInputValue('');
          setPendingChip({ label: '', operator: '', value: '' });
          setCurrentStep('label');
          setSuggestions([]);
          setShowSuggestions(false);
          setSelectedIndex(-1);
          return;
        }

        // Complete operator found, move to value step and fetch values
        setPendingChip({ label, operator: matchingOperator.value, value: '' });
        setCurrentStep('value');

        // Fetch and show value suggestions (capped at MAX_SUGGESTIONS)
        try {
          const labelValues = await fetchValuesForLabel(label);
          const allValueSuggestions = labelValues.map((val) => ({
            type: 'value',
            value: val,
            label: valueLabelsRef.current[label]?.[val] ?? val,
          }));
          setIsSuggestionsCapped(allValueSuggestions.length > MAX_SUGGESTIONS);
          setSuggestions(allValueSuggestions.slice(0, MAX_SUGGESTIONS));
          setShowSuggestions(allValueSuggestions.length > 0);
        } catch {
          setIsSuggestionsCapped(false);
          setSuggestions([]);
          setShowSuggestions(false);
        }
        setSelectedIndex(-1);
        return;
      }

      // Show operator suggestions
      const operatorSuggestions = operatorsForLabel(label).map((op) => ({
        type: 'operator',
        value: op.value,
        label: op.label,
        description: op.description,
      }));
      const filtered = filterSuggestions(operatorSuggestions, operatorPart);
      setIsSuggestionsCapped(false);
      setSuggestions(filtered);
      setShowSuggestions(filtered.length > 0);
      setSelectedIndex(-1);
    } else if (parts.length >= 3) {
      // Three or more parts - label + operator + value
      const [label, operatorPart, ...valueParts] = parts;
      const valueStr = valueParts.join(' ');
      setCurrentStep('value');
      // Normalize the typed operator so pendingChip always carries the backend
      // token, regardless of whether the user typed `=`, `_eq`, or `CONTAINS`.
      const normalizedPart = normalizeLegacyOperator(operatorPart);
      const matchedOp = operatorsForLabel(label).find((op) => op.value === operatorPart || op.value === normalizedPart || op.label === operatorPart);
      setPendingChip({ label, operator: matchedOp?.value ?? operatorPart, value: valueStr });

      // Show filtered value suggestions based on current input (capped at MAX_SUGGESTIONS)
      if (values[label]) {
        const valueSuggestions = values[label].map((val) => ({
          type: 'value',
          value: val,
          label: valueLabelsRef.current[label]?.[val] ?? val,
        }));
        const allFiltered = filterSuggestions(valueSuggestions, valueStr);
        setIsSuggestionsCapped(allFiltered.length > MAX_SUGGESTIONS);
        setSuggestions(allFiltered.slice(0, MAX_SUGGESTIONS));
        setShowSuggestions(allFiltered.length > 0);
        setSelectedIndex(-1);
      }
    }
  };

  const handleInputChange = (e) => {
    const value = e.target.value;

    // Check if user manually deleted everything - reset to label step
    if (!value.trim()) {
      if (debounceTimerRef.current) clearTimeout(debounceTimerRef.current);
      setInputValue('');
      setPendingChip({ label: '', operator: '', value: '' });
      setCurrentStep('label');
      setSuggestions([]);
      setShowSuggestions(false);
      setIsSuggestionsCapped(false);
      setSelectedIndex(-1);
      return;
    }

    // Update input value immediately for responsive typing
    setInputValue(value);

    // Debounce the suggestion filtering
    if (debounceTimerRef.current) clearTimeout(debounceTimerRef.current);
    debounceTimerRef.current = setTimeout(() => {
      processSuggestions(value);
    }, DEBOUNCE_DELAY);
  };

  const handleInputFocus = async () => {
    // Only show label suggestions if the input is
    // completely empty, to start the "guided click" flow.
    if (!inputValue.trim()) {
      const availableLabels = getAvailableLabels();
      const allLabels = availableLabels.slice(0, MAX_SUGGESTIONS).map((label) => ({ type: 'label', value: label, label }));
      setIsSuggestionsCapped(availableLabels.length > MAX_SUGGESTIONS);
      setSuggestions(allLabels);
      setShowSuggestions(allLabels.length > 0);
      setSelectedIndex(-1);
      setCurrentStep('label'); // Ensure we're at the start
    }
    // If the input is NOT empty, do nothing.
    // This allows the user to click into their freely-typed
    // text to edit it without triggering suggestions.
  };

  // Clear input state when switching blocks. `labels` is cleared too — it's one
  // shared array (not scoped per block), so without this the new block's field
  // would flash the previous block's labels until its own fetch resolves.
  // Prop-fed labels are not per block and nothing refetches them, and this also runs
  // on mount — after the effect that loads them — so clearing would leave a builder
  // mounted with labels already in hand with an empty dropdown (#42911).
  useEffect(() => {
    setInputValue('');
    setPendingChip({ label: '', operator: '', value: '' });
    setCurrentStep('label');
    setShowSuggestions(false);
    setSuggestions([]);
    setSelectedIndex(-1);
    if (logProvider != 'service_map' && logProvider != 'knowledge_graph') setLabels([]);
  }, [activeBlockId]);

  // `handleInputFocus` only takes a one-time snapshot of `labels` when the field
  // is focused. If a metric was just selected, `labels` is fetched asynchronously,
  // so focusing the field before the fetch resolves leaves the suggestion
  // dropdown empty with nothing to refresh it. Re-populate suggestions here once
  // labels finish loading, as long as the user is still at the start of the
  // guided flow (empty input, label step, field actually focused) — otherwise
  // labels arriving in the background would pop the dropdown open under a field
  // the user isn't looking at.
  useEffect(() => {
    if (loadingLabels || currentStep !== 'label' || inputValue.trim() || document.activeElement !== inputRef.current) {
      return;
    }
    const availableLabels = getAvailableLabels();
    if (availableLabels.length === 0) {
      return;
    }
    const allLabels = availableLabels.slice(0, MAX_SUGGESTIONS).map((label) => ({ type: 'label', value: label, label }));
    setIsSuggestionsCapped(availableLabels.length > MAX_SUGGESTIONS);
    setSuggestions(allLabels);
    setShowSuggestions(true);
    setSelectedIndex(-1);
  }, [labels, loadingLabels, currentStep, inputValue, getAvailableLabels]);

  // Sync props data to first block (for backward compatibility) - ONLY when single block
  // Once we've entered multi-block mode, stop syncing from props entirely
  // Use deep comparison to prevent unnecessary updates when array references change but content is same
  useEffect(() => {
    if (queryItems && queryBlocks.length === 1 && !hasMultipleBlocks.current) {
      const normalizedIncoming = shouldNormalizeOperators(logProvider) ? queryItems.map(normalizeChip) : queryItems;
      const currentItems = queryBlocks[0].queryItems;
      if (JSON.stringify(currentItems) !== JSON.stringify(normalizedIncoming)) {
        updateQueryBlock(queryBlocks[0].id, { queryItems: normalizedIncoming });
      }
    }
  }, [queryItems, queryBlocks, logProvider]);

  useEffect(() => {
    if (queryOperations?.length && queryBlocks.length === 1 && !hasMultipleBlocks.current) {
      const normalizedIncoming = shouldNormalizeOperators(logProvider) ? queryOperations.map(normalizeOperation) : queryOperations;
      const currentOperations = queryBlocks[0].operations;
      if (JSON.stringify(currentOperations) !== JSON.stringify(normalizedIncoming)) {
        updateQueryBlock(queryBlocks[0].id, { operations: normalizedIncoming });
      }
    }
  }, [queryOperations, queryBlocks, logProvider]);

  // Generate combined query from all blocks
  useEffect(() => {
    const queries = queryBlocks
      .map((block) => {
        const query = generateQuery(
          logProvider,
          block.queryItems,
          block.operations,
          block.selectedMetric,
          block.aggregator,
          block.aggregatorBy,
          providerType,
          logTextField
        );

        // Handle array-based queries
        if (Array.isArray(query)) {
          return query.length > 0 ? { query: query, query_key: block.query_key } : null;
        }

        // Handle string-based queries - ensure we have a valid string
        if (query && typeof query === 'string') {
          const trimmed = query.trim();
          return trimmed.length > 0 ? { query: trimmed, query_key: block.query_key } : null;
        }

        return null;
      })
      .filter((q) => q != null && q.query !== '');

    const { combinedQuery, queryKeys } = resolveCombinedQuery(queries);

    // For ES logs, include the selected index from the active block
    const activeBlock = queryBlocks.find((b) => b.id === activeBlockId) || queryBlocks[0];
    const selectedIndex = activeBlock?.selectedMetric || '';

    // For SolarWinds metrics, build SWO filter expression from chips and pass alongside the query
    let solarwindsRequest;
    if (logProvider === 'solarwinds' && providerType === 'metrics') {
      // Same-label chips become one `label: [a,b]` term, SolarWinds' "either" list;
      // separate terms would have to match both.
      const filterParts = queryBlocks.flatMap((block) =>
        groupSameLabelChips(block.queryItems.filter((chip) => normalizeLegacyOperator(chip.operator) === '_eq' && chip.value)).map(
          (chip) => `${chip.label}: [${Array.isArray(chip.value) ? chip.value.join(',') : chip.value}]`
        )
      );
      if (filterParts.length > 0) {
        solarwindsRequest = { filter: filterParts.join(' ') };
      }
    }

    if (onQueryChange) {
      onQueryChange({ query: combinedQuery, queryKeys: queryKeys, index: selectedIndex, solarwindsRequest });
    }
  }, [JSON.stringify(queryBlocks), logProvider]);

  const handleKeyDown = (e) => {
    // Handle Enter key to create chip from free text input
    if (e.key === 'Enter') {
      e.preventDefault();

      if (!inputValue.trim()) {
        return;
      }

      const parts = inputValue.trim().split(/\s+/);

      if (parts.length >= 3) {
        // Complete query: label operator value
        const [label, operatorPart, ...valueParts] = parts;
        const value = valueParts.join(' ');

        // Accept either the display label (=, contains), the backend token
        // (_eq), or a legacy value (CONTAINS). Store the backend token.
        const normalizedPart = normalizeLegacyOperator(operatorPart);
        const validOperator = operatorsForLabel(label).find(
          (op) => op.value === operatorPart || op.value === normalizedPart || op.label === operatorPart
        );
        if (validOperator) {
          const activeBlock = getActiveBlock();
          const conflict = describeChipConflict(activeBlock.queryItems, label, validOperator.value, logProvider, providerType);
          if (conflict) {
            snackbar.error(conflict);
            return;
          }
          const newChip = { label, operator: validOperator.value, value, id: chipIdCounter.current++ };
          const updatedChips = [...activeBlock.queryItems, newChip];

          updateQueryBlock(activeBlock.id, { queryItems: updatedChips });
          // Only call onQueryItemsChange for backward compatibility when single block
          if (onQueryItemsChange && queryBlocks.length === 1) {
            onQueryItemsChange(updatedChips);
          }
          // Drop the debounced lookup for the text just committed: firing after this
          // reset, it would put the field back on the "value for <label>" step (#41139).
          if (debounceTimerRef.current) clearTimeout(debounceTimerRef.current);
          setInputValue('');
          setPendingChip({ label: '', operator: '', value: '' });
          setCurrentStep('label');
          setShowSuggestions(false);

          setTimeout(() => {
            inputRef.current?.focus();
          }, 0);
          return;
        }
      }

      // If there are suggestions visible, select the first one
      if (showSuggestions && suggestions.length > 0) {
        const suggestionToSelect = selectedIndex >= 0 ? suggestions[selectedIndex] : suggestions[0];
        handleSuggestionSelect(suggestionToSelect);
        return;
      }
    }

    if (!showSuggestions) {
      return;
    }

    if (e.key === 'ArrowDown') {
      e.preventDefault();
      setSelectedIndex((prev) => (prev < suggestions.length - 1 ? prev + 1 : 0));
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      setSelectedIndex((prev) => (prev > 0 ? prev - 1 : suggestions.length - 1));
    } else if (e.key === 'Tab') {
      e.preventDefault();
      if (selectedIndex >= 0) {
        handleSuggestionSelect(suggestions[selectedIndex]);
      }
    } else if (e.key === 'Escape') {
      setShowSuggestions(false);
      setSelectedIndex(-1);
    }
  };

  const handleSuggestionSelect = async (suggestion) => {
    // A pick supersedes the debounced lookup for the text typed before it; left
    // pending, it would overwrite the step this pick sets (#41139).
    if (debounceTimerRef.current) clearTimeout(debounceTimerRef.current);
    setShowSuggestions(false);
    setSelectedIndex(-1);

    if (suggestion.type === 'label') {
      setPendingChip({ label: suggestion.value, operator: '', value: '' });
      setInputValue(suggestion.value + ' ');
      setCurrentStep('operator');

      // Show operator suggestions immediately
      setTimeout(() => {
        const operatorSuggestions = operatorsForLabel(suggestion.value).map((op) => ({
          type: 'operator',
          value: op.value,
          label: op.label,
          description: op.description,
        }));
        setIsSuggestionsCapped(false);
        setSuggestions(operatorSuggestions);
        setShowSuggestions(true);
        setSelectedIndex(-1);
      }, 0);
    } else if (suggestion.type === 'operator') {
      // Value-less operators (exists / is null) create the chip immediately.
      if (suggestion.value === '_has_key' || suggestion.value === '_is_null' || suggestion.value === 'exists' || suggestion.value === '!exists') {
        const activeBlock = getActiveBlock();
        const newChip = {
          label: pendingChip.label,
          operator: suggestion.value,
          value: '',
          id: chipIdCounter.current++,
        };
        const updatedChips = [...activeBlock.queryItems, newChip];
        updateQueryBlock(activeBlock.id, { queryItems: updatedChips });
        if (onQueryItemsChange && queryBlocks.length === 1) {
          onQueryItemsChange(updatedChips);
        }
        setInputValue('');
        setPendingChip({ label: '', operator: '', value: '' });
        setCurrentStep('label');
        setSuggestions([]);
        setShowSuggestions(false);
        setSelectedIndex(-1);
        return;
      }

      // Input shows the friendly label (=, contains, ...) while pendingChip
      // holds the backend token so the eventually-created chip is correct.
      // Enter re-parses the input by splitting on whitespace, so a multi-word label
      // like `= (equals)` would leak `(equals)` into the value — write the operator's
      // token instead whenever the label would not survive that split.
      const operatorDisplay = suggestion.label && !/\s/.test(suggestion.label) ? suggestion.label : suggestion.value ?? suggestion.label;
      const newInputValue = pendingChip.label + ' ' + operatorDisplay + ' ';
      setPendingChip({ ...pendingChip, operator: suggestion.value });
      setInputValue(newInputValue);
      setCurrentStep('value');

      // Fetch and show value suggestions (capped at MAX_SUGGESTIONS)
      try {
        const labelValues = await fetchValuesForLabel(pendingChip.label);
        const allValueSuggestions = labelValues.map((val) => ({
          type: 'value',
          value: val,
          label: valueLabelsRef.current[pendingChip.label]?.[val] ?? val,
        }));
        setIsSuggestionsCapped(allValueSuggestions.length > MAX_SUGGESTIONS);
        setSuggestions(allValueSuggestions.slice(0, MAX_SUGGESTIONS));
        setShowSuggestions(allValueSuggestions.length > 0);
        setSelectedIndex(-1);
      } catch {
        setIsSuggestionsCapped(false);
        setSuggestions([]);
        setShowSuggestions(false);
      }

      // Set cursor to the end of the input
      setTimeout(() => {
        if (inputRef.current) {
          inputRef.current.focus();
          inputRef.current.setSelectionRange(newInputValue.length, newInputValue.length);
        }
      }, 0);
      return;
    } else if (suggestion.type === 'value') {
      // When value is selected, immediately create a chip
      const activeBlock = getActiveBlock();
      const conflict = describeChipConflict(activeBlock.queryItems, pendingChip.label, pendingChip.operator, logProvider, providerType);
      if (conflict) {
        snackbar.error(conflict);
        setInputValue('');
        setPendingChip({ label: '', operator: '', value: '' });
        setCurrentStep('label');
        setSuggestions([]);
        return;
      }
      const newChip = {
        label: pendingChip.label,
        operator: pendingChip.operator,
        value: suggestion.value,
        id: chipIdCounter.current++,
      };
      const updatedChips = [...activeBlock.queryItems, newChip];

      updateQueryBlock(activeBlock.id, { queryItems: updatedChips });
      // Only call onQueryItemsChange for backward compatibility when single block
      if (onQueryItemsChange && queryBlocks.length === 1) {
        onQueryItemsChange(updatedChips);
      }
      setInputValue('');
      setPendingChip({ label: '', operator: '', value: '' });
      setCurrentStep('label');
      setSuggestions([]);
      setShowSuggestions(false);
      setSelectedIndex(-1);
      return;
    }

    setTimeout(() => {
      inputRef.current?.focus();
    }, 0);
  };

  const handleChipDelete = (block, chipId) => {
    deleteDataOnQueryBlockDeletion(block.query_key);
    const updated = block.queryItems.filter((chip) => chip.id !== chipId);
    updateQueryBlock(block.id, { queryItems: updated });
    if (updated.length === 0 && queryBlocks.length === 1) {
      updateQueryBlock(block.id, { operations: [] });
    }
    // Only call onQueryItemsChange for backward compatibility when single block
    if (onQueryItemsChange && queryBlocks.length === 1) {
      onQueryItemsChange(updated);
    }
  };

  const getPlaceholder = () => {
    switch (currentStep) {
      case 'label':
        return isKg ? `Type ${heading.toLowerCase()} name or select` : 'Type label name or select from suggestions.';
      case 'operator':
        return `Type operator for "${pendingChip.label}" or select from suggestions.`;
      case 'value':
        return `Type value for "${pendingChip.label} ${pendingChip.operator}" or select from suggestions.`;
      default:
        return 'Type query (e.g., "service.name = my-api") or use suggestions.';
    }
  };

  const getStepIcon = () => {
    if ((currentStep === 'value' && loadingValues) || (currentStep === 'label' && loadingLabels)) {
      return <CircularProgress size={16} />;
    }

    switch (currentStep) {
      case 'label':
        return <LabelIcon sx={{ fontSize: 'var(--ds-text-heading)' }} color='success' />;
      case 'operator':
        return <FilterIcon sx={{ fontSize: 'var(--ds-text-heading)' }} color='warning' />;
      case 'value':
        return <ValueIcon sx={{ fontSize: 'var(--ds-text-heading)' }} color='success' />;
      default:
        return <SearchIcon sx={{ fontSize: 'var(--ds-text-heading)' }} color='success' />;
    }
  };

  useEffect(() => {
    const handleClickOutside = (event) => {
      const isInsideSuggestions = suggestionsRef.current?.contains(event.target);
      const isInsideInput = inputRef.current?.contains(event.target);

      if (!isInsideSuggestions && !isInsideInput) {
        setShowSuggestions(false);
      }
    };

    document.addEventListener('mousedown', handleClickOutside, true);
    return () => document.removeEventListener('mousedown', handleClickOutside, true);
  }, []);

  const activeBlock = getActiveBlock();

  return (
    <Box sx={{ width: '100%', minHeight: height, display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
      {/* Query Blocks */}
      {queryBlocks.map((block, index) => (
        <Box key={block.id} sx={{ display: 'flex', flexDirection: 'row', gap: ds.space[4], width: '100%' }}>
          {/* Input Field with Info Icon */}
          <Box
            sx={{
              position: 'relative',
              display: 'flex',
              alignItems: 'flex-start',
              flexDirection: 'column',
              width: width,
              gap: 'var(--ds-space-2)',
              marginTop: isKg ? 0 : 'var(--ds-space-1)',
              padding: isKg ? 0 : 'var(--ds-space-3) var(--ds-space-4)',
              border: isKg ? 'none' : '1px solid var(--ds-gray-300)',
              borderRadius: isKg ? 0 : 'var(--ds-radius-md)',
            }}
            onClick={() => setActiveBlockId(block.id)}
          >
            <Box display={'flex'} flexDirection={'row'} gap={ds.space.mul(0, 3)} width={'90%'} alignItems={'center'}>
              {allowMultipleQueries && (
                <Typography variant='caption' sx={{ fontWeight: 'var(--ds-font-weight-semibold)', color: 'var(--ds-gray-700)' }}>
                  Query {allowMultipleQueries ? index + 1 : ''}
                </Typography>
              )}
              {queryBlocks.length > 1 && (
                <Box sx={{ ml: 'auto' }}>
                  <DsButton
                    tone='ghost'
                    size='sm'
                    composition='icon-only'
                    aria-label='Remove query'
                    icon={<CloseIcon />}
                    onClick={(e) => {
                      e.stopPropagation();
                      removeQueryBlock(block.id);
                    }}
                  />
                </Box>
              )}
            </Box>
            <Box display='flex' flexDirection='column' gap='var(--ds-space-2)' width='100%'>
              {/* Top Row */}
              <Box display='flex' flexDirection='row' gap={ds.space.mul(0, 3)} width='100%'>
                {(((logProvider === 'prometheus' ||
                  logProvider === 'datadog' ||
                  logProvider === 'newrelic' ||
                  logProvider === 'dynatrace' ||
                  logProvider === 'solarwinds' ||
                  logProvider === 'openobserve' ||
                  logProvider === 'cubeapm' ||
                  logProvider === 'signoz' ||
                  logProvider === 'sciencelogic') &&
                  providerType === 'metrics') ||
                  logProvider === 'ES') && (
                  <FilterDropdown
                    key={`auto-complete-promql-${block.id}`}
                    label={`Select a ${logProvider === 'ES' ? 'Index' : 'Metric'}`}
                    value={block.selectedMetric || null}
                    options={metricsList ?? []}
                    // ES allows wildcard index patterns server-side (e.g.
                    // `fluentk8s-prod*`). Enable freeSolo for ES so users can
                    // type a pattern that isn't an exact match in the daily
                    // index list and select it as the value.
                    freeSolo={logProvider === 'ES'}
                    searchPlaceholder={logProvider === 'ES' ? 'Search or type pattern (use * for wildcard)...' : undefined}
                    disabled={logProvider !== 'ES' && metricsList?.length === 0}
                    onSelect={(_event, value) => {
                      updateQueryBlock(block.id, { selectedMetric: value, queryItems: [], operations: [] });
                      if (onQueryItemsChange && queryBlocks.length === 1) {
                        onQueryItemsChange([]);
                      }
                      setLabels([]);
                      setValues({});
                      setInputValue('');
                      setSuggestions([]);
                      setShowSuggestions(false);
                      setSelectedIndex(-1);
                      setCurrentStep('label');
                      setPendingChip({ label: '', operator: '', value: '' });
                    }}
                    isOptionsLoading={isMetricsLoading}
                  />
                )}

                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], width: isKg ? '100%' : '90%' }}>
                  <Box sx={{ position: 'relative', flex: 1 }}>
                    <TextField
                      inputRef={activeBlockId === block.id ? inputRef : null}
                      fullWidth
                      title={logProvider === 'prometheus' && !block.selectedMetric ? 'Select a metric to enable label filter' : ''}
                      value={activeBlockId === block.id ? getDisplayValue() : ''}
                      onChange={activeBlockId === block.id ? handleInputChange : undefined}
                      onKeyDown={activeBlockId === block.id ? handleKeyDown : undefined}
                      onFocus={() => {
                        setActiveBlockId(block.id);
                        handleInputFocus();
                      }}
                      placeholder={activeBlockId === block.id ? getPlaceholder() : 'Click to edit'}
                      disabled={
                        loadingValues ||
                        ((logProvider === 'prometheus' ||
                          logProvider == 'datadog' ||
                          logProvider == 'ES' ||
                          // openobserve, cubeapm and signoz are scoped to metrics here on purpose:
                          // all are also logs providers, where there is no metric selector to
                          // satisfy and an unconditional gate would disable the logs builder
                          // outright.
                          ((logProvider == 'dynatrace' ||
                            logProvider == 'solarwinds' ||
                            logProvider == 'openobserve' ||
                            logProvider == 'cubeapm' ||
                            logProvider == 'signoz' ||
                            logProvider == 'sciencelogic') &&
                            providerType === 'metrics')) &&
                          !block.selectedMetric)
                      }
                      variant='outlined'
                      InputProps={{
                        startAdornment: (
                          <InputAdornment position='start'>
                            {isKg ? (
                              activeBlockId === block.id && (loadingLabels || loadingValues) ? (
                                <CircularProgress size={16} />
                              ) : heading === 'Attribute' ? (
                                <FilterIcon sx={{ fontSize: 'var(--ds-text-heading)', color: 'var(--ds-gray-400)' }} />
                              ) : (
                                <LabelIcon sx={{ fontSize: 'var(--ds-text-heading)', color: 'var(--ds-gray-400)' }} />
                              )
                            ) : (
                              <>
                                <Typography
                                  variant='subtitle2'
                                  sx={{
                                    fontSize: 'var(--ds-text-small)',
                                    mr: 'var(--ds-space-1)',
                                    fontWeight: 'medium',
                                    color: 'var(--ds-gray-700)',
                                  }}
                                >
                                  {heading}:
                                </Typography>
                                {activeBlockId === block.id && getStepIcon()}{' '}
                              </>
                            )}
                          </InputAdornment>
                        ),
                        sx: {
                          fontSize: 'var(--ds-text-body)',
                          height: ds.space[6],
                          padding: '0 var(--ds-space-2)',
                        },
                      }}
                      sx={{
                        '& .MuiOutlinedInput-root': {
                          backgroundColor: 'var(--ds-background-100)',
                          borderRadius: 'var(--ds-radius-md)',
                          '& fieldset': {
                            borderColor: 'var(--ds-gray-300)',
                            borderRadius: 'var(--ds-radius-md)',
                          },
                          '&:hover fieldset': {
                            borderColor: 'var(--ds-gray-400)',
                          },
                          '&.Mui-focused fieldset': {
                            borderColor: 'var(--ds-blue-500)',
                            borderWidth: '1px',
                            boxShadow: '0 0 0 3px var(--ds-blue-100)',
                          },
                          '&.Mui-disabled': {
                            backgroundColor: 'var(--ds-background-200)',
                          },
                        },
                        '& .MuiInputBase-input': {
                          fontSize: 'var(--ds-text-body)',
                          color: 'var(--ds-gray-800)',
                          '&::placeholder': {
                            color: 'var(--ds-gray-500)',
                            opacity: 1,
                          },
                        },
                      }}
                    />
                    {/* Suggestions Dropdown - portalled to body to avoid sidebar/parent clipping */}
                    <Popper
                      open={activeBlockId === block.id && showSuggestions && suggestions.length > 0}
                      anchorEl={activeBlockId === block.id ? inputRef.current : null}
                      placement='bottom-start'
                      style={{ zIndex: 1500 }}
                      modifiers={[
                        { name: 'flip', enabled: true },
                        { name: 'preventOverflow', enabled: true, options: { boundary: 'viewport', padding: 8 } },
                      ]}
                    >
                      <Paper
                        ref={suggestionsRef}
                        elevation={8}
                        sx={{
                          maxHeight: ds.space.mul(0, 150),
                          minWidth: inputRef.current ? Math.max(inputRef.current.offsetWidth, suggestionsMinWidth) : suggestionsMinWidth,
                          width: 'max-content',
                          maxWidth: ds.space.mul(0, 240),
                          display: 'flex',
                          flexDirection: 'column',
                          mt: 'var(--ds-overlay-anchor-gap)',
                          backgroundColor: 'var(--ds-overlay-bg)',
                          borderRadius: 'var(--ds-overlay-radius)',
                          border: 'none',
                          boxShadow: 'var(--ds-overlay-shadow)',
                          overflow: 'hidden',
                          animation: 'overlaySurfaceEnter var(--ds-overlay-enter-duration) var(--ds-overlay-enter-easing)',
                          '@keyframes overlaySurfaceEnter': {
                            '0%': { opacity: 0, transform: 'scaleY(0.9) translateY(-8px)' },
                            '100%': { opacity: 1, transform: 'scaleY(1) translateY(0)' },
                          },
                        }}
                      >
                        <List
                          disablePadding
                          sx={{
                            overflowY: 'auto',
                            overflowX: 'hidden',
                            flex: 1,
                            py: 'var(--ds-overlay-padding-y)',
                            '&::-webkit-scrollbar': { width: ds.space[1] },
                            '&::-webkit-scrollbar-track': { backgroundColor: 'transparent' },
                            '&::-webkit-scrollbar-thumb': { backgroundColor: 'var(--ds-gray-300)', borderRadius: 'var(--ds-radius-sm)' },
                          }}
                        >
                          {suggestions.map((suggestion, index) => (
                            <ListItem key={`${suggestion.type}-${suggestion.value}`} disablePadding>
                              <ListItemButton
                                onClick={() => handleSuggestionSelect(suggestion)}
                                onMouseEnter={() => setSelectedIndex(index)}
                                sx={{
                                  padding: 'var(--ds-overlay-item-padding-md)',
                                  margin: '0 var(--ds-overlay-item-margin-x)',
                                  borderRadius: 'var(--ds-overlay-item-radius)',
                                  fontSize: 'var(--ds-text-body)',
                                  color: 'var(--ds-gray-700)',
                                  fontWeight: 'var(--ds-font-weight-regular)',
                                  gap: 'var(--ds-space-2)',
                                  minWidth: 0,
                                  backgroundColor: index === selectedIndex ? 'var(--ds-overlay-item-hover-bg)' : 'transparent',
                                  '&:hover': { backgroundColor: 'var(--ds-overlay-item-hover-bg)' },
                                }}
                              >
                                <Box component='span' sx={{ display: 'inline-flex', alignItems: 'center', color: 'inherit', flexShrink: 0 }}>
                                  {suggestion.type === 'label' && <LabelIcon sx={{ fontSize: 'var(--ds-text-title)' }} color='success' />}
                                  {suggestion.type === 'operator' && <FilterIcon sx={{ fontSize: 'var(--ds-text-title)' }} color='warning' />}
                                  {suggestion.type === 'value' && <ValueIcon sx={{ fontSize: 'var(--ds-text-title)' }} color='success' />}
                                </Box>
                                <ListItemText
                                  primary={
                                    <TruncatedTooltip title={suggestion.label ?? suggestion.value}>
                                      {suggestion.label ?? suggestion.value}
                                    </TruncatedTooltip>
                                  }
                                  secondary={suggestion.description}
                                  primaryTypographyProps={{
                                    fontSize: 'var(--ds-text-body)',
                                    fontWeight: 'inherit',
                                    color: 'inherit',
                                    component: 'div',
                                  }}
                                  secondaryTypographyProps={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', noWrap: true }}
                                  sx={{ overflow: 'hidden' }}
                                />
                              </ListItemButton>
                            </ListItem>
                          ))}
                        </List>
                        {isSuggestionsCapped && (
                          <Box
                            sx={{
                              padding: 'var(--ds-overlay-item-padding-md)',
                              borderTop: '1px solid var(--ds-gray-100)',
                              backgroundColor: 'var(--ds-overlay-bg)',
                            }}
                          >
                            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', textAlign: 'center' }}>
                              Showing first {MAX_SUGGESTIONS} results. Type to narrow down.
                            </Typography>
                          </Box>
                        )}
                      </Paper>
                    </Popper>
                  </Box>

                  {!isKg && activeBlockId === block.id && (
                    <DsTooltip
                      placement='bottom-start'
                      tooltipStyle={{ maxWidth: ds.space.mul(0, 180), padding: 'var(--ds-space-4)' }}
                      title={
                        <Box>
                          <Typography
                            sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-semibold)', color: 'var(--ds-gray-700)', mb: 0 }}
                          >
                            Filter by {heading}
                          </Typography>
                          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mb: ds.space[3] }}>
                            {heading === 'Attribute'
                              ? 'Attributes are resource-level metadata (e.g. cluster, namespace, pod).'
                              : 'Labels classify nodes by type (e.g. service, host, pod).'}
                          </Typography>

                          <Typography
                            sx={{
                              fontSize: 'var(--ds-text-caption)',
                              fontWeight: 'var(--ds-font-weight-semibold)',
                              color: 'var(--ds-gray-600)',
                              mb: ds.space[1],
                              textTransform: 'uppercase',
                              letterSpacing: '0.5px',
                            }}
                          >
                            Guided Flow
                          </Typography>
                          <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[2] }}>
                            {[
                              `Click the selector and pick a ${heading.toLowerCase()} from the dropdown`,
                              'Choose an operator (=, !=, LIKE, etc.)',
                              `Select a value for that ${heading.toLowerCase()}`,
                              'Filter is applied automatically as a chip',
                            ].map((text, i) => (
                              <Box key={text} sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[2] }}>
                                <Typography
                                  sx={{
                                    fontSize: 'var(--ds-text-caption)',
                                    fontWeight: 'var(--ds-font-weight-semibold)',
                                    color: 'var(--ds-blue-600)',
                                    background: 'var(--ds-blue-100)',
                                    padding: 'var(--ds-space-1)',
                                    borderRadius: 'var(--ds-radius-pill)',
                                    width: ds.space[4],
                                    minWidth: ds.space[4],
                                    textAlign: 'center',
                                  }}
                                >
                                  {i + 1}
                                </Typography>
                                <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)' }}>{text}</Typography>
                              </Box>
                            ))}
                          </Box>

                          {/* Free-text shortcut */}
                          <Box
                            sx={{
                              mt: ds.space[3],
                              pt: ds.space[3],
                              borderTop: '1px solid var(--ds-blue-300)',
                            }}
                          >
                            <Typography
                              sx={{
                                fontSize: 'var(--ds-text-caption)',
                                fontWeight: 'var(--ds-font-weight-semibold)',
                                color: 'var(--ds-gray-600)',
                                mb: ds.space[1],
                                textTransform: 'uppercase',
                                letterSpacing: '0.5px',
                              }}
                            >
                              Quick Input
                            </Typography>
                            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)', mb: ds.space[1] }}>
                              Type the full filter directly and press <strong>Enter</strong>:
                            </Typography>
                            <Box
                              sx={{
                                backgroundColor: 'var(--ds-blue-100)',
                                borderRadius: 'var(--ds-radius-sm)',
                                padding: 'var(--ds-space-1) var(--ds-space-2)',
                                fontFamily: ds.font.mono,
                                fontSize: 'var(--ds-text-small)',
                                color: 'var(--ds-gray-700)',
                              }}
                            >
                              service.name = my-api
                            </Box>
                          </Box>

                          {/* Keyboard shortcuts */}
                          <Box
                            sx={{
                              mt: ds.space[3],
                              pt: ds.space[3],
                              borderTop: '1px solid var(--ds-blue-300)',
                            }}
                          >
                            <Typography
                              sx={{
                                fontSize: 'var(--ds-text-caption)',
                                fontWeight: 'var(--ds-font-weight-semibold)',
                                color: 'var(--ds-gray-600)',
                                mb: ds.space[1],
                                textTransform: 'uppercase',
                                letterSpacing: '0.5px',
                              }}
                            >
                              Keyboard Shortcuts
                            </Typography>
                            <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
                              {[
                                { key: '↑ ↓', desc: 'Navigate suggestions' },
                                { key: 'Tab', desc: 'Select highlighted suggestion' },
                                { key: 'Enter', desc: 'Confirm selection or apply filter' },
                                { key: 'Esc', desc: 'Dismiss suggestions' },
                              ].map(({ key, desc }) => (
                                <Box key={key} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                                  <Typography
                                    component='span'
                                    sx={{
                                      fontSize: 'var(--ds-text-caption)',
                                      fontWeight: 'var(--ds-font-weight-semibold)',
                                      fontFamily: ds.font.mono,
                                      color: 'var(--ds-gray-700)',
                                      backgroundColor: 'var(--ds-blue-100)',
                                      border: '1px solid var(--ds-blue-300)',
                                      borderRadius: 'var(--ds-radius-sm)',
                                      padding: 'var(--ds-space-1) var(--ds-space-1)',
                                      minWidth: ds.space[6],
                                      textAlign: 'center',
                                    }}
                                  >
                                    {key}
                                  </Typography>
                                  <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)' }}>{desc}</Typography>
                                </Box>
                              ))}
                            </Box>
                          </Box>

                          {/* Multiple filters tip */}
                          <Box
                            sx={{
                              mt: ds.space[3],
                              pt: ds.space[3],
                              borderTop: '1px solid var(--ds-blue-300)',
                            }}
                          >
                            <Typography
                              sx={{
                                fontSize: 'var(--ds-text-caption)',
                                fontWeight: 'var(--ds-font-weight-semibold)',
                                color: 'var(--ds-gray-600)',
                                mb: ds.space[1],
                                textTransform: 'uppercase',
                                letterSpacing: '0.5px',
                              }}
                            >
                              Tips
                            </Typography>
                            <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
                              <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[2] }}>
                                <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)' }}>
                                  Add multiple filters to narrow results — all filters must match (AND)
                                </Typography>
                              </Box>
                              <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                                <CloseIcon sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)', minWidth: ds.space.mul(0, 7) }} />
                                <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-700)' }}>
                                  Click × on any chip to remove that filter
                                </Typography>
                              </Box>
                            </Box>
                          </Box>
                        </Box>
                      }
                    >
                      <Box component='span' sx={{ display: 'inline-flex', opacity: 0.4 }}>
                        <DsButton tone='ghost' size='xs' composition='icon-only' aria-label='Filter help' icon={<InfoIcon />} />
                      </Box>
                    </DsTooltip>
                  )}
                </Box>
              </Box>
              {logProvider === 'datadog' && (
                <>
                  <FilterDropdown
                    key={`auto-complete-aggregator-${block.id}`}
                    label='Aggregator'
                    value={block.aggregator || null}
                    options={['avg', 'max', 'min', 'sum']}
                    disabled={metricsList?.length === 0}
                    onSelect={(_event, value) => {
                      updateQueryBlock(block.id, { aggregator: value });
                    }}
                  />
                  <FilterDropdown
                    key={`auto-complete-aggregatorby-${block.id}`}
                    label='Aggregator By'
                    value={block.aggregatorBy}
                    multiple
                    options={getAvailableLabels()}
                    disabled={labels?.length === 0}
                    onSelect={(_event, value) => {
                      updateQueryBlock(block.id, { aggregatorBy: value });
                    }}
                  />
                </>
              )}
            </Box>

            {block.queryItems.length > 0 && (
              <Box sx={{ mt: ds.space[2], width: '100%' }}>
                {isKg ? (
                  <Box
                    sx={{
                      display: 'flex',
                      flexDirection: 'row',
                      flexWrap: 'wrap',
                      alignItems: 'flex-start',
                      gap: 'var(--ds-space-1)',
                      maxHeight: ds.space.mul(0, 66),
                      overflowY: 'auto',
                      '&::-webkit-scrollbar': { width: ds.space[1] },
                      '&::-webkit-scrollbar-track': { backgroundColor: 'transparent' },
                      '&::-webkit-scrollbar-thumb': { backgroundColor: 'var(--ds-gray-300)', borderRadius: 'var(--ds-radius-sm)' },
                    }}
                  >
                    {block.queryItems.map((chip) => (
                      <KgSegmentedChip
                        key={chip.id}
                        chipKey={chip.label}
                        operator={getOperatorDisplayLabel(chip.operator, operatorDescriptors)}
                        value={chip.value}
                        onDismiss={() => handleChipDelete(block, chip.id)}
                      />
                    ))}
                  </Box>
                ) : (
                  <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: ds.space[2], alignItems: 'center' }}>
                    {block.queryItems.slice(0, CHIP_LIMIT).map((chip) => (
                      <DsChip
                        key={chip.id}
                        variant='tag'
                        size='md'
                        tone='neutral'
                        displayTooltip
                        tooltipCharLimit={CHIP_CHAR_LIMIT}
                        onDismiss={() => handleChipDelete(block, chip.id)}
                      >
                        {`${chip.label} ${getOperatorDisplayLabel(chip.operator, operatorDescriptors)} ${chip.value}`}
                      </DsChip>
                    ))}
                    {block.queryItems.length > CHIP_LIMIT && (
                      <DsTooltip
                        placement='top'
                        maxWidth={ds.space.mul(0, 180)}
                        tooltipStyle={{ padding: 'var(--ds-space-2)' }}
                        title={
                          <Box
                            sx={{
                              display: 'flex',
                              flexDirection: 'column',
                              alignItems: 'flex-start',
                              gap: 'var(--ds-space-1)',
                              maxHeight: ds.space.mul(0, 140),
                              overflowY: 'auto',
                              '&::-webkit-scrollbar': { width: ds.space[1] },
                              '&::-webkit-scrollbar-track': { background: 'transparent' },
                              '&::-webkit-scrollbar-thumb': { background: 'var(--ds-gray-300)', borderRadius: 'var(--ds-radius-sm)' },
                            }}
                          >
                            {block.queryItems.slice(CHIP_LIMIT).map((chip) => (
                              <DsChip
                                key={chip.id}
                                variant='tag'
                                size='md'
                                tone='neutral'
                                displayTooltip
                                tooltipCharLimit={CHIP_CHAR_LIMIT}
                                onDismiss={() => handleChipDelete(block, chip.id)}
                              >
                                {`${chip.label} ${getOperatorDisplayLabel(chip.operator, operatorDescriptors)} ${chip.value}`}
                              </DsChip>
                            ))}
                          </Box>
                        }
                      >
                        <Box component='span' sx={{ display: 'inline-flex' }}>
                          <DsChip tone='neutral' size='xs' variant='count' shape='rect'>
                            {`+${block.queryItems.length - CHIP_LIMIT}`}
                          </DsChip>
                        </Box>
                      </DsTooltip>
                    )}
                  </Box>
                )}
              </Box>
            )}
          </Box>

          {/* Operations for Loki, ClickHouse logs, New Relic, Dynatrace, and Loggly — logs only.
              Operations are line/log filters; the metrics screen never shows them, regardless of integration. */}
          {hasLineOperations && providerType !== 'metrics' && activeBlockId === block.id && (
            <Box
              sx={{
                width: '50%',
                padding: 'var(--ds-space-3) var(--ds-space-4)',
                border: '1px solid var(--ds-gray-300)',
                borderRadius: 'var(--ds-radius-md)',
                mt: 'var(--ds-space-1)',
              }}
            >
              <Typography variant='subtitle2' sx={{ mb: ds.space[2], fontWeight: 'medium', color: 'var(--ds-gray-700)' }}>
                Operations
              </Typography>
              {block.operations.map((op) => (
                <Box key={op.id} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], mb: ds.space[2] }}>
                  <FilterDropdown
                    options={getLineOperators(operatorDescriptors)}
                    value={getLineOperators(operatorDescriptors).find((o) => (o.value ?? o) === op.op) || null}
                    label='Operation'
                    onSelect={(event) => {
                      updateOperation(op.id, 'op', event.target.value);
                    }}
                  />

                  <Box sx={{ flex: 1 }}>
                    <Input size='sm' placeholder='Enter value' value={op.value} onChange={(next) => updateOperation(op.id, 'value', next)} />
                  </Box>

                  <DsButton
                    tone='ghost'
                    size='sm'
                    composition='icon-only'
                    aria-label='Delete operation'
                    icon={<SafeIcon src={DeleteIconRed} alt='delete' width={14} height={14} />}
                    onClick={() => deleteOperation(op.id)}
                  />
                </Box>
              ))}

              <Box>
                <DsButton
                  tone='secondary'
                  size='sm'
                  onClick={addOperation}
                  disabled={block.queryItems.length === 0 && !(logProvider === 'dynatrace' && providerType === 'logs')}
                >
                  + Add Operation
                </DsButton>
                {block.queryItems.length === 0 && !(logProvider === 'dynatrace' && providerType === 'logs') && (
                  <Box sx={{ display: 'flex', alignItems: 'center', mt: ds.space[2], gap: ds.space[1] }}>
                    <WarningIcon sx={{ fontSize: 16, color: 'warning.main' }} />
                    <Typography variant='caption' sx={{ color: 'var(--ds-gray-700)' }}>
                      Select at least 1 label filter (label and value)
                    </Typography>
                  </Box>
                )}
              </Box>
            </Box>
          )}
        </Box>
      ))}

      {/* Add Query Button */}
      {allowMultipleQueries && logProvider !== 'ES' && (
        <Box
          sx={{ display: 'flex', justifyContent: 'flex-start', mt: ds.space[4], flexDirection: 'column', gap: ds.space[2], alignItems: 'flex-start' }}
        >
          <DsButton
            tone='primary'
            size='md'
            onClick={addQueryBlock}
            icon={<AddIcon />}
            disabled={activeBlock.queryItems.length === 0 || (logProvider === 'prometheus' && !activeBlock.selectedMetric)}
          >
            Add Query
          </DsButton>
          {(activeBlock.queryItems.length === 0 || (logProvider === 'prometheus' && !activeBlock.selectedMetric)) && (
            <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[1] }}>
              <WarningIcon sx={{ fontSize: 16, color: 'warning.main' }} />
              <Typography variant='caption' sx={{ color: 'var(--ds-gray-700)' }}>
                {logProvider === 'prometheus' && !activeBlock.selectedMetric
                  ? 'Select a metric first, then add label filters to enable adding a new query'
                  : 'Add at least 1 label filter to enable adding a new query'}
              </Typography>
            </Box>
          )}
        </Box>
      )}
    </Box>
  );
};

export default LogQueryBuilderAutocomplete;
