import { useEffect, useState, useMemo, memo, useCallback, useRef } from 'react';
import ReactFlow, {
  ReactFlowProvider,
  Controls,
  Background,
  useNodesState,
  useEdgesState,
  MarkerType,
  useReactFlow,
  useStore,
  useStoreApi,
  Handle,
  Position,
  MiniMap,
  BackgroundVariant,
} from 'reactflow';
import { Box, CircularProgress, Typography } from '@mui/material';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import AccountTreeOutlinedIcon from '@mui/icons-material/AccountTreeOutlined';
import WarningAmberRoundedIcon from '@mui/icons-material/WarningAmberRounded';
import AutoAwesomeRoundedIcon from '@mui/icons-material/AutoAwesomeRounded';
import SearchOffRoundedIcon from '@mui/icons-material/SearchOffRounded';
import ErrorOutlineRoundedIcon from '@mui/icons-material/ErrorOutlineRounded';
import ChevronRightIcon from '@mui/icons-material/ChevronRight';
import ChevronLeftIcon from '@mui/icons-material/ChevronLeft';
import FilterListIcon from '@mui/icons-material/FilterList';
import CloseIcon from '@mui/icons-material/Close';
import ExpandMoreIcon from '@mui/icons-material/ExpandMore';
import ExpandLessIcon from '@mui/icons-material/ExpandLess';
import ArrowBackIcon from '@mui/icons-material/ArrowBack';
import ArrowForwardIcon from '@mui/icons-material/ArrowForward';
import FilterCenterFocusIcon from '@mui/icons-material/FilterCenterFocus';
import SettingsOutlinedIcon from '@mui/icons-material/SettingsOutlined';
import FileDownloadOutlinedIcon from '@mui/icons-material/FileDownloadOutlined';
import 'reactflow/dist/style.css';
import { ds } from 'src/utils/colors';
import FilterDropdown from '@ui/FilterDropdown';
import CloudProviderIcon from '@shared/icons/CloudIcon';
import { Card } from '@ui/Card';
import Loader from '@shared/Loader';
import apiKubernetes1 from '@api1/kubernetes1';
import LangTypeIcon from '@shared/icons/LangTypeIcon';
import { toast as snackbar } from '@ui/Toast';
import apiHome from '@api1/home';
import { safeJSONParse, snakeToTitleCase } from 'src/utils/common';
import NodeDetails from '@components/k8s/details/NodeDetails';
import { Modal } from '@ui/Modal';
import ServiceMapLegends from '@components/k8s/details/ServiceMapLegends';
import Tooltip from '@ui/Tooltip';
import { Button } from '@ui/Button';
import { DropdownMenu } from '@ui/DropdownMenu';
import LogQueryBuilderAutocomplete, { PropertyFilterHelp } from '@components/k8s/common/LogQueryBuilderAutocomplete';
import EdgeDetails from '@components/k8s/details/EdgeDetails';
import Datetime from '@shared/format/Datetime';
import KGSettings from './KGSettings';
import { downloadRelationshipsCsv, downloadGraphImage, IMAGE_MAX_NODES } from './kgExport';
import {
  parseUniqueKey,
  formatTypeBadge,
  decodeFilterOptions,
  computeFilterOptionsClientSide,
  buildAccountOptions,
  getNodeTypeLeaves,
  buildNodeTypeOptions,
  TENANT_ACCOUNT_LABEL,
} from './kgFilterCascade';
import { getAutoFitCenter } from './kgViewport';
import { getFocusCenter } from './kgFocusView';
import { humanizeType } from './ManualNodesTable';
import { nodeRoleLabel, nodeRoleState } from './nodeRoleLabels';
import { getCurrentTenant, isTenantAdmin } from '@lib/auth';
import PropTypes from 'prop-types';

const MAX_NODE_LIMIT = 1500;

// kg_get_complete_graph refuses an answer over its server-side node limit with a 413
// whose body carries code kg_node_limit_exceeded and max_nodes (#44642). The gateway
// forwards that body as errors[].extensions.upstream.body. Returns the limit, or 0
// when the response is anything else.
export const graphNodeLimitRefusal = (res) => {
  const body = res?.data?.errors?.find((e) => e?.extensions?.upstream?.body?.code === 'kg_node_limit_exceeded')?.extensions?.upstream?.body;
  return body ? Number(body.max_nodes) || 0 : 0;
};

// Hoisted constant objects — stable references prevent ReactFlow false-change detection
const EDGE_STYLE = { stroke: 'var(--ds-gray-400)', strokeWidth: 1.5, cursor: 'pointer' };
const EDGE_MARKER_END = { type: MarkerType.ArrowClosed, color: 'var(--ds-gray-400)' };
const HANDLE_STYLE_VISIBLE = { background: 'var(--ds-gray-600)' };
const HANDLE_STYLE_HIDDEN = { opacity: 0, width: 1, height: 1 };
const EMPTY_SELECTED_DETAILS = {};
const REACT_FLOW_PRO_OPTIONS = { hideAttribution: true };

// KG Label/Attribute section header — caption + right-aligned ⓘ (matching the
// Account / Node Type rows above), plus the AND rule and a Clear button once
// more than one chip is set. Presentation-only: onClear just resets the draft
// filter state that the existing Apply flow already consumes.
const KgFilterSectionHeader = ({ heading, count, onClear, info }) => (
  <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-2)', minHeight: ds.space[5] }}>
    <Typography sx={{ fontSize: 'var(--ds-text-small)', fontWeight: ds.weight.medium, color: 'var(--ds-gray-600)' }}>{heading} filter</Typography>
    <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
      {count > 1 && (
        <>
          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)' }}>all must match · AND</Typography>
          <Box
            component='button'
            type='button'
            onClick={onClear}
            sx={{
              p: 0,
              border: 'none',
              background: 'transparent',
              cursor: 'pointer',
              fontSize: 'var(--ds-text-caption)',
              color: 'var(--ds-blue-600)',
              '&:hover': { textDecoration: 'underline' },
            }}
          >
            Clear {heading === 'Attribute' ? 'attributes' : 'labels'}
          </Box>
        </>
      )}
      <Tooltip title={info} placement='bottom-end' tooltipStyle={{ maxWidth: ds.space.mul(0, 180), padding: 'var(--ds-space-4)' }}>
        <Box component='span' sx={{ display: 'inline-flex', alignItems: 'center', color: 'var(--ds-gray-400)', cursor: 'help', flexShrink: 0 }}>
          <InfoOutlinedIcon sx={{ fontSize: 18 }} />
        </Box>
      </Tooltip>
    </Box>
  </Box>
);

KgFilterSectionHeader.propTypes = {
  heading: PropTypes.string.isRequired,
  count: PropTypes.number,
  onClear: PropTypes.func,
  info: PropTypes.node,
};

const levelOptions = [
  { label: '1 - Direct neighbors', value: 1 },
  { label: '2 - 2 hops', value: 2 },
  { label: '3 - 3 hops', value: 3 },
];

// ELK layout options for small/medium graphs (layered produces cleaner results)
const getElkOptions = () => {
  return {
    'elk.algorithm': 'layered',
    'elk.direction': 'RIGHT',
    'elk.edgeRouting': 'ORTHOGONAL',
    'elk.layered.spacing.edgeNodeBetweenLayers': '50',
    'elk.spacing.nodeNode': '60',
    'elk.spacing.nodeNodeBetweenLayers': '100',
    'elk.layered.nodePlacement.strategy': 'BRANDES_KOEPF',
    'elk.layered.mergeEdges': 'false',
    'elk.separateConnectedComponents': 'true',
    'elk.spacing.componentComponent': '150',
  };
};

const NODE_WIDTH = 310;
const NODE_HEIGHT = 100;

// Force-directed layout using d3-force for large graphs (d3js.org/d3-force/link style).
// Connected nodes cluster together naturally; unconnected groups drift apart.
// Ticks in batches via setTimeout to keep the main thread responsive.
const forceDirectedLayout = async (nodes, edges) => {
  const d3 = await import('d3');

  const nodeSet = new Set(nodes.map((n) => n.id));
  const validLinks = edges.filter((e) => nodeSet.has(e.source) && nodeSet.has(e.target));

  // Small initial spread so the simulation converges quickly into tight clusters
  const spread = Math.sqrt(nodes.length) * 30;
  const simNodes = nodes.map((n) => ({ id: n.id, x: (Math.random() - 0.5) * spread, y: (Math.random() - 0.5) * spread }));
  const simLinks = validLinks.map((e) => ({ source: e.source, target: e.target }));

  // Scale down forces for very large graphs to reduce computation per tick
  const isLarge = nodes.length > 800;
  const simulation = d3
    .forceSimulation(simNodes)
    .force(
      'link',
      d3
        .forceLink(simLinks)
        .id((d) => d.id)
        .distance(120)
    )
    .force(
      'charge',
      d3
        .forceManyBody()
        .strength(isLarge ? -200 : -300)
        .theta(isLarge ? 1.0 : 0.9)
    )
    .force(
      'collide',
      d3
        .forceCollide()
        .radius(NODE_HEIGHT / 2 + 30)
        .iterations(isLarge ? 1 : 3)
    )
    .force('center', d3.forceCenter(0, 0))
    .stop();

  // Tick in batches, yielding to the browser between batches so the UI stays responsive
  const totalIterations = isLarge ? 80 : Math.min(200, Math.ceil(Math.log(simNodes.length) * 35));
  const BATCH_SIZE = 25;
  await new Promise((resolve) => {
    let i = 0;
    const tickBatch = () => {
      const end = Math.min(i + BATCH_SIZE, totalIterations);
      while (i < end) {
        simulation.tick();
        i++;
      }
      if (i < totalIterations) {
        setTimeout(tickBatch, 0);
      } else {
        resolve();
      }
    };
    tickBatch();
  });

  const posMap = new Map(simNodes.map((n) => [n.id, { x: n.x, y: n.y }]));

  // Release d3 internal state (quadtrees, force caches)
  simulation.stop();
  simulation.force('link', null);
  simulation.force('charge', null);
  simulation.force('collide', null);
  simulation.force('center', null);

  return {
    nodes: nodes.map((node) => ({
      ...node,
      targetPosition: 'left',
      sourcePosition: 'right',
      width: NODE_WIDTH,
      height: NODE_HEIGHT,
      position: posMap.get(node.id) || { x: 0, y: 0 },
    })),
    edges,
  };
};

// Compute graph layout: d3-force for large graphs, ELK layered for smaller ones.
// ELK runs on the main thread via its built-in FakeWorker (elk.bundled.js).
// A real Web Worker wrapper was removed because elkjs cannot create nested
// Workers inside a Turbopack/Next.js dev worker (elk-worker.min.js detects the
// Web Worker context and skips exporting its FakeWorker class).
const getLayoutedElements = (nodes, edges) => {
  if (nodes.length > 300) {
    return forceDirectedLayout(nodes, edges).catch((error) => {
      console.error('Force layout failed, falling back to ELK:', error);
      return fallbackLayout(nodes, edges, getElkOptions());
    });
  }

  return fallbackLayout(nodes, edges, getElkOptions());
};

// ELK layout on main thread (elk.bundled.js uses an in-process FakeWorker)
const fallbackLayout = async (nodes, edges, options) => {
  const ELK = (await import('elkjs/lib/elk.bundled.js')).default;
  const elk = new ELK();
  const isHorizontal = options['elk.direction'] === 'RIGHT';
  const graph = {
    id: 'root',
    layoutOptions: options,
    children: nodes.map((node) => ({
      ...node,
      targetPosition: isHorizontal ? 'left' : 'top',
      sourcePosition: isHorizontal ? 'right' : 'bottom',
      width: NODE_WIDTH,
      height: NODE_HEIGHT,
    })),
    edges,
  };
  try {
    const layoutedGraph = await elk.layout(graph);
    return {
      nodes: layoutedGraph?.children?.map((node) => ({
        ...node,
        position: { x: node.x, y: node.y },
      })),
      edges: layoutedGraph?.edges,
    };
  } catch (err) {
    console.error('ELK Layout Error:', err);
    return { nodes, edges };
  }
};

const LOD_ZOOM_THRESHOLD = 0.35;

// fitView() is never allowed to auto-zoom out past this. Below LOD_ZOOM_THRESHOLD
// nodes already collapse to 12px dots; once the canvas transform scales those down
// further too, a small-but-real result set renders as imperceptible specks (looks
// identical to "no results"). Capped comfortably above the LOD threshold so an
// auto-fit lands somewhere legible even if it means panning to see the rest.
const FIT_VIEW_MIN_ZOOM = 0.4;

// --- 2. CUSTOM NODE COMPONENT (Adaptive LOD via useStore) ---
// Selector returns boolean — node only re-renders when crossing the zoom threshold, not on every zoom tick
const zoomSelector = (state) => state.transform[2] < LOD_ZOOM_THRESHOLD;

const AdaptiveServiceNode = memo(
  ({ data, isConnectable }) => {
    const isZoomedOut = useStore(zoomSelector);
    const borderColor = data.type === 'Workload' ? 'var(--ds-blue-500)' : 'var(--ds-green-400)';
    // Where the node lives, in the same order as the Node dropdown's context chip:
    // account/cluster first, then the K8s namespace (blank for cluster-scoped and non-K8s
    // nodes). Carried in `title` too since .node-sub ellipsis-truncates at the card width.
    const contextLine = [data.accountName, data.namespace].filter(Boolean).join(' · ');

    return (
      <div className={`service-node-wrapper ${isZoomedOut ? 'lod-dot' : 'lod-full'}`}>
        {/* Dot view (zoomed out) */}
        <div className='simple-dot-node' style={{ backgroundColor: borderColor }} title={data.name}>
          <Handle type='target' position={Position.Left} isConnectable={isConnectable} style={HANDLE_STYLE_HIDDEN} />
          <span className='simple-dot-label'>{data.name}</span>
          <Handle type='source' position={Position.Right} isConnectable={isConnectable} style={HANDLE_STYLE_HIDDEN} />
        </div>
        {/* Full view (zoomed in) */}
        <div className='service-node' style={{ borderColor }}>
          <Handle type='target' position={Position.Left} isConnectable={isConnectable} style={HANDLE_STYLE_VISIBLE} />
          <div style={{ width: 24, height: 24 }}>
            <LangTypeIcon appLang={data.subType} />
          </div>
          <div className='node-content'>
            <div className='node-title'>{data.name}</div>
            <span className='node-sub'>{[data.subtitle, data.login, nodeRoleLabel(data.role), data.location].filter(Boolean).join(' · ')}</span>
            {contextLine && (
              <span className='node-sub' title={contextLine}>
                {contextLine}
              </span>
            )}
          </div>
          <Tooltip title='View node details' placement='top'>
            <button
              className='info-btn'
              aria-label='View node details'
              onClick={(e) => {
                e.stopPropagation();
                if (data.onInfoClick) {
                  data.onInfoClick(data.properties);
                }
              }}
            >
              <InfoOutlinedIcon style={{ fontSize: 18 }} />
            </button>
          </Tooltip>
          <Button
            className='focus-btn'
            icon={<FilterCenterFocusIcon style={{ fontSize: ds.text.bodyLg }} />}
            tone='secondary'
            size='xs'
            tooltip='Focus on this node'
            tooltipPlacement='top'
            onClick={(e) => {
              e.stopPropagation();
              if (data.onFocusClick) {
                data.onFocusClick(data.id);
              }
            }}
          />
          <Handle type='source' position={Position.Right} isConnectable={isConnectable} style={HANDLE_STYLE_VISIBLE} />
        </div>
      </div>
    );
  },
  (prev, next) =>
    prev.data.name === next.data.name &&
    prev.data.subtitle === next.data.subtitle &&
    prev.data.accountName === next.data.accountName &&
    prev.data.namespace === next.data.namespace &&
    prev.data.login === next.data.login &&
    prev.data.location === next.data.location &&
    prev.data.role === next.data.role &&
    prev.data.subType === next.data.subType
);
AdaptiveServiceNode.displayName = 'AdaptiveServiceNode';
AdaptiveServiceNode.propTypes = {
  data: PropTypes.shape({
    id: PropTypes.string,
    name: PropTypes.string,
    subtitle: PropTypes.string,
    login: PropTypes.string,
    accountName: PropTypes.string,
    namespace: PropTypes.string,
    type: PropTypes.string,
    subType: PropTypes.string,
    role: PropTypes.string,
    location: PropTypes.string,
    properties: PropTypes.object,
    onInfoClick: PropTypes.func,
    onFocusClick: PropTypes.func,
  }),
  isConnectable: PropTypes.bool,
};

// Stable reference — ReactFlow never unmounts/remounts nodes due to nodeTypes change
const STABLE_NODE_TYPES = { serviceNode: AdaptiveServiceNode };

// --- BREADCRUMB COMPONENT ---
const NodeBreadcrumbs = memo(({ fullPath, onNavigateToNode, onRemoveNode }) => {
  const [isExpanded, setIsExpanded] = useState(false);

  if (!fullPath?.length) return null;

  // Check if there are any edges to show
  const hasEdges = fullPath.some((node) => node.edgeFromPrev);

  return (
    <Box sx={{ borderBottom: '1px solid var(--ds-gray-200)', backgroundColor: 'var(--ds-background-200)' }}>
      {/* Main breadcrumb bar */}
      <Box
        sx={{
          display: 'flex',
          alignItems: 'center',
          gap: 'var(--ds-space-1)',
          padding: 'var(--ds-space-2) var(--ds-space-3)',
          flexWrap: 'wrap',
          minHeight: ds.space.mul(0, 18),
        }}
      >
        <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', marginRight: 'var(--ds-space-1)' }}>Path:</Typography>
        {fullPath.map((node, index) => (
          <Box key={`${node.value}-${index}`} sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
            {index > 0 && <ChevronRightIcon sx={{ fontSize: ds.text.title, color: 'var(--ds-gray-400)' }} />}
            <Tooltip
              title={<BreadcrumbTooltipContent node={node} />}
              placement='bottom'
              tooltipStyle={{
                backgroundColor: 'rgba(50, 50, 50, 0.95)',
                padding: 'var(--ds-space-2) var(--ds-space-3)',
                maxWidth: ds.space.mul(0, 225),
              }}
            >
              <Box
                onClick={() => onNavigateToNode(node.value)}
                sx={{
                  display: 'flex',
                  alignItems: 'center',
                  gap: 'var(--ds-space-1)',
                  padding: 'var(--ds-space-1) var(--ds-space-2)',
                  borderRadius: 'var(--ds-radius-sm)',
                  backgroundColor: node.isUserSelected
                    ? index === fullPath.length - 1
                      ? 'var(--ds-blue-100)'
                      : 'var(--ds-background-300)'
                    : 'transparent',
                  border: node.isUserSelected ? 'none' : '1px dashed var(--ds-gray-300)',
                  cursor: 'pointer',
                  opacity: node.isUserSelected ? 1 : 0.7,
                  '&:hover': { backgroundColor: 'var(--ds-gray-200)', opacity: 1 },
                }}
              >
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-small)',
                    color: 'var(--ds-gray-700)',
                    maxWidth: ds.space.mul(0, 100),
                    whiteSpace: 'nowrap',
                    overflow: 'hidden',
                    textOverflow: 'ellipsis',
                  }}
                >
                  {node.displayLabel || node.label}
                </Typography>
                {node.isUserSelected && (
                  <CloseIcon
                    onClick={(e) => {
                      e.stopPropagation();
                      onRemoveNode(node.value);
                    }}
                    sx={{ fontSize: ds.text.bodyLg, color: 'var(--ds-gray-600)', cursor: 'pointer', '&:hover': { color: 'var(--ds-gray-700)' } }}
                  />
                )}
              </Box>
            </Tooltip>
          </Box>
        ))}
        {/* Expand/collapse button for edge details */}
        {hasEdges && fullPath.length > 1 && (
          <Box
            onClick={() => setIsExpanded(!isExpanded)}
            sx={{
              display: 'flex',
              alignItems: 'center',
              marginLeft: 'auto',
              padding: 'var(--ds-space-1) var(--ds-space-2)',
              borderRadius: 'var(--ds-radius-sm)',
              cursor: 'pointer',
              color: 'var(--ds-gray-600)',
              '&:hover': { backgroundColor: 'var(--ds-gray-200)' },
            }}
          >
            <InfoOutlinedIcon sx={{ fontSize: ds.text.title, marginRight: 'var(--ds-space-1)' }} />
            <Typography sx={{ fontSize: 'var(--ds-text-caption)' }}>Details</Typography>
            {isExpanded ? <ExpandLessIcon sx={{ fontSize: ds.text.title }} /> : <ExpandMoreIcon sx={{ fontSize: ds.text.title }} />}
          </Box>
        )}
      </Box>

      {/* Expanded details section with edge types */}
      {isExpanded && hasEdges && (
        <Box
          sx={{
            padding: 'var(--ds-space-2) var(--ds-space-3)',
            backgroundColor: 'var(--ds-background-300)',
            borderTop: '1px solid var(--ds-gray-200)',
          }}
        >
          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)', marginBottom: 'var(--ds-space-1)' }}>
            Full path with relationships:
          </Typography>
          <Box sx={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
            {fullPath.map((node, index) => (
              <Box key={`detail-${node.value}-${index}`} sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
                {index > 0 && node.edgeFromPrev && (
                  <Box
                    sx={{
                      display: 'flex',
                      alignItems: 'center',
                      gap: 'var(--ds-space-1)',
                      padding: 'var(--ds-space-1) var(--ds-space-2)',
                      backgroundColor: 'var(--ds-background-100)',
                      border: '1px solid var(--ds-gray-300)',
                      borderRadius: 'var(--ds-radius-sm)',
                    }}
                  >
                    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)' }}>—[</Typography>
                    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-blue-600)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                      {node.edgeFromPrev}
                    </Typography>
                    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)' }}>]→</Typography>
                  </Box>
                )}
                {index > 0 && !node.edgeFromPrev && <ChevronRightIcon sx={{ fontSize: ds.text.bodyLg, color: 'var(--ds-gray-400)' }} />}
                <Tooltip title={<BreadcrumbTooltipContent node={node} />} placement='bottom'>
                  <Box
                    sx={{
                      padding: 'var(--ds-space-1) var(--ds-space-2)',
                      borderRadius: 'var(--ds-radius-sm)',
                      backgroundColor: node.isUserSelected ? 'var(--ds-blue-100)' : 'var(--ds-background-100)',
                      border: node.isUserSelected ? '1px solid var(--ds-blue-300)' : '1px dashed var(--ds-gray-300)',
                      cursor: 'pointer',
                      '&:hover': { backgroundColor: 'var(--ds-gray-200)' },
                    }}
                  >
                    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-700)' }}>
                      {node.displayLabel || node.label}
                    </Typography>
                  </Box>
                </Tooltip>
              </Box>
            ))}
          </Box>
        </Box>
      )}
    </Box>
  );
});
NodeBreadcrumbs.displayName = 'NodeBreadcrumbs';

// --- BREADCRUMB TOOLTIP CONTENT ---
const BreadcrumbTooltipContent = memo(({ node }) => {
  if (!node) return null;

  return (
    <Box
      sx={{
        display: 'flex',
        flexDirection: 'column',
        gap: 'var(--ds-space-1)',
        padding: 'var(--ds-space-1)',
        minWidth: ds.space.mul(0, 100),
        maxWidth: ds.space.mul(0, 200),
      }}
    >
      {node.accountName && (
        <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)' }}>
          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-400)', minWidth: ds.space.mul(0, 35) }}>Account:</Typography>
          <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-background-100)', wordBreak: 'break-word' }}>
            {node.accountName}
          </Typography>
        </Box>
      )}
      <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)' }}>
        <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-400)', minWidth: ds.space.mul(0, 35) }}>Name:</Typography>
        <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-background-100)', wordBreak: 'break-word' }}>
          {node.name || '-'}
        </Typography>
      </Box>
      <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)' }}>
        <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-400)', minWidth: ds.space.mul(0, 35) }}>Type:</Typography>
        <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-background-100)' }}>{humanizeType(node.nodeType)}</Typography>
      </Box>
      <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)', alignItems: 'flex-start' }}>
        <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-400)', minWidth: ds.space.mul(0, 35) }}>Unique Key:</Typography>
        <Typography
          sx={{
            fontSize: 'var(--ds-text-caption)',
            color: 'var(--ds-gray-300)',
            wordBreak: 'break-all',
            fontFamily: ds.font.mono,
          }}
        >
          {node.uniqueKey || node.label}
        </Typography>
      </Box>
    </Box>
  );
});
BreadcrumbTooltipContent.displayName = 'BreadcrumbTooltipContent';
BreadcrumbTooltipContent.propTypes = {
  node: PropTypes.shape({
    accountName: PropTypes.string,
    name: PropTypes.string,
    nodeType: PropTypes.string,
    uniqueKey: PropTypes.string,
    label: PropTypes.string,
  }),
};

// --- BFS PATH FINDING UTILITY (parent-map approach for O(V) memory) ---
const findShortestPath = (adjacencyMap, startId, endId) => {
  if (startId === endId) return [startId];
  if (!adjacencyMap.has(startId) || !adjacencyMap.has(endId)) return null;

  const parent = new Map();
  parent.set(startId, null);
  const queue = [startId];
  let head = 0;

  while (head < queue.length) {
    const current = queue[head++];

    for (const neighbor of adjacencyMap.get(current) || []) {
      if (!parent.has(neighbor)) {
        parent.set(neighbor, current);
        if (neighbor === endId) {
          const path = [];
          let node = endId;
          while (node !== null) {
            path.unshift(node);
            node = parent.get(node);
          }
          return path;
        }
        queue.push(neighbor);
      }
    }
  }
  return null;
};

// Selected nodes arrive in different shapes: a Node-filter option carries the
// unique key as displayLabel and no name/type/account, and breadcrumb
// navigation keeps only { label, value }. Take what the chip and its tooltip
// read from the graph's own record so every chip renders alike. label/value
// stay as given — they feed back into the Node filter's draft state.
const withGraphNodeFields = (node, nodesById) => {
  const record = nodesById.get(node.value);
  if (!record) return node;
  const { displayLabel, name, nodeType, uniqueKey, accountName, accountId } = record;
  return { ...node, displayLabel, name, nodeType, uniqueKey, accountName, accountId };
};

// Full breadcrumb path: the user-selected nodes plus the intermediate nodes and
// edge types on the shortest path between each consecutive pair.
export const buildBreadcrumbPath = (selectedNodes, adjacencyMap, nodesById, edgeTypeLookup) => {
  const fullPath = [];
  for (let i = 0; i < selectedNodes.length; i++) {
    const currNode = withGraphNodeFields(selectedNodes[i], nodesById);
    if (i === 0) {
      fullPath.push({ ...currNode, isUserSelected: true, edgeFromPrev: null });
      continue;
    }
    const prevNode = selectedNodes[i - 1];
    const pathBetween = findShortestPath(adjacencyMap, prevNode.value, currNode.value);

    if (!pathBetween) {
      // Disconnected subgraphs — no path exists, mark as disconnected
      fullPath.push({ ...currNode, isUserSelected: true, edgeFromPrev: null, isDisconnected: true });
    } else if (pathBetween.length > 2) {
      // Add intermediate nodes (skip first as it's already in path)
      for (let j = 1; j < pathBetween.length - 1; j++) {
        const intermediateId = pathBetween[j];
        const prevId = pathBetween[j - 1];
        const nodeData = nodesById.get(intermediateId);
        if (nodeData) {
          const edgeType = edgeTypeLookup.get(`${prevId}->${intermediateId}`) || null;
          fullPath.push({ ...nodeData, isUserSelected: false, edgeFromPrev: edgeType });
        }
      }
      // Edge from last intermediate to current node
      const lastIntermediateId = pathBetween[pathBetween.length - 2];
      const edgeToFinal = edgeTypeLookup.get(`${lastIntermediateId}->${currNode.value}`) || null;
      fullPath.push({ ...currNode, isUserSelected: true, edgeFromPrev: edgeToFinal });
    } else {
      // Direct connection (no intermediate nodes)
      const edgeType = edgeTypeLookup.get(`${prevNode.value}->${currNode.value}`) || null;
      fullPath.push({ ...currNode, isUserSelected: true, edgeFromPrev: edgeType });
    }
  }
  return fullPath;
};

// --- 3. SHARED ACCOUNT LOOKUP HOOK ---
const useAccountLookup = (accounts) => {
  return useMemo(() => {
    const map = new Map();
    if (accounts) {
      accounts.forEach((acc) => {
        const name = acc.label || acc.account_name;
        if (acc.value) map.set(acc.value, name);
        if (acc.id) map.set(acc.id, name);
      });
    }
    return map;
  }, [accounts]);
};

// --- 4. CUSTOM HOOK: DATA PROCESSING ---
const useGraphBuilder = (rawData, onInfoClick, accMap, onFocusClick) => {
  return useMemo(() => {
    if (!rawData?.nodes) {
      return { initialNodes: [], initialEdges: [] };
    }

    // Nodes declared outside any connected account are partitioned under the
    // tenant id, which accMap never resolves; name the partition, not the UUID.
    const tenantId = getCurrentTenant()?.id;

    // 1. Create Nodes (slim response: n.kind, n.name, n.account_id, n.logo_id, n.specific_type — no n.properties)
    const initialNodes = rawData.nodes.map((n) => {
      // Identity nodes — UserAccount (PagerDuty/GitHub/GitLab/Nudgebee-internal user)
      // and UserGroup (GitHub/GitLab/PagerDuty team, or a Nudgebee user_groups row) —
      // are tenant-scoped, not cloud-account-scoped: their account_id is the tenant id
      // itself, which accMap never resolves and which is meaningless to show per-node
      // in a view already scoped to one tenant. Suppress it there instead of falling
      // back to the raw UUID; show the specific source system (e.g. "PagerDuty User",
      // "Nudgebee Group") in place of the generic "UserAccount"/"UserGroup" subtitle instead.
      const isIdentityNode = n.kind === 'UserAccount' || n.kind === 'UserGroup';
      const tenantScopedName = tenantId && n.account_id === tenantId ? 'Not in a connected account' : n.account_id;
      const accName = isIdentityNode ? '' : accMap.get(n.account_id) || tenantScopedName;
      // A kind of the tenant's own (NetworkSwitch, declared outside any account) shows by its name, not its category.
      const isCustomKind = tenantId && n.account_id === tenantId && n.specific_type && n.specific_type !== n.kind;
      const subtitle = humanizeType((isIdentityNode || isCustomKind) && n.specific_type ? n.specific_type : n.kind);
      // A UserAccount's key segment is the login / external user id (see
      // buildNodeOption), and n.name is the display name, which two different
      // accounts can share — so show the login beside the source to tell one
      // person's two accounts apart. Read off the key the payload already carries;
      // no extra field is needed for it.
      const login = n.kind === 'UserAccount' ? parseUniqueKey(n.unique_key)?.name || '' : '';
      return {
        id: n.id,
        type: 'serviceNode',
        data: {
          name: n.name,
          type: n.kind,
          subtitle,
          login,
          borderColor: n.kind === 'Workload' ? 'var(--ds-blue-500)' : 'var(--ds-green-400)',
          subType: n.logo_id,
          role: n.role, // what the node acts as: a built-in or a user-typed role (the server fills it only for a role)
          location: n.location, // region/zone/AZ for cloud resources; disambiguates same-named nodes (e.g. "default" subnets)
          namespace: n.namespace, // K8s namespace; the k8s analogue of location, which k8s nodes leave blank
          id: n.id,
          properties: { node_id: n.id },
          accountId: n.account_id,
          accountName: accName,
          onInfoClick: onInfoClick,
          onFocusClick: onFocusClick,
        },
        position: { x: 0, y: 0 },
      };
    });

    const validNodeIds = new Set(initialNodes.map((n) => n.id));

    // 2. Create Edges
    const nodeCount = initialNodes.length;
    const isLargeGraph = nodeCount > 500;

    const initialEdges = (rawData.edges || [])
      .filter((e) => validNodeIds.has(e.source_node_id) && validNodeIds.has(e.dest_node_id))
      .map((e) => ({
        id: e.id,
        source: e.source_node_id,
        target: e.dest_node_id,
        type: isLargeGraph ? 'default' : 'smoothstep',
        animated: false,
        style: EDGE_STYLE,
        markerEnd: EDGE_MARKER_END,
        data: {
          ...e,
          relationshipLabel: e.relationship_type ? snakeToTitleCase(e.relationship_type.toLowerCase()) : '',
        },
      }));
    return { initialNodes, initialEdges };
  }, [rawData, onInfoClick, accMap]);
};

// Renders the cloud-provider icon shown in each Account filter group header.
const renderAccountGroupIcon = (provider) => <CloudProviderIcon cloud_provider={provider} width='14px' height='14px' />;

// getNodeTypeLeaves and buildNodeTypeOptions are imported from ./kgFilterCascade (shared
// with the Manual Dependency dialog's KG node picker).

// Translates the flat set of selected Node Type filter leaf values (specific_types, or a bare
// node_type when it has no breakdown) back into the two independent backend filter arrays.
// A group with every leaf selected collapses to its broad node_type (matches pre-nesting
// behavior and tolerates nodes whose specific_type hasn't been backfilled yet); a group with
// only some leaves selected is sent as specific_types instead. The backend ORs the two arrays
// (a node matches if it is in either), so a full group mixed with a leaf of another is safe.
// `nodeTypes` must be the same full node_type list `buildNodeTypeOptions` was called with, so
// every group a leaf could belong to (even ones absent from `specificTypesByNodeType`) is
// accounted for — otherwise a selected leaf whose node_type has no map entry would vanish from
// both output arrays, silently turning a scoped selection into "no filter at all".
// A selected leaf can still be missing from every group: picking an account rebuilds the list
// from that account's types, and the dropdown keeps showing a chosen type the account lacks
// (#41503). Such a leaf matches nothing, so next to a leaf that is still listed it changes no
// result and is left out — sending it would AND it with the other array and empty the graph.
// When every selected leaf is missing, they are sent as specific_types so the backend matches
// nothing instead of everything.
export function splitNodeTypeSelection(selectedValues, nodeTypes, specificTypesByNodeType) {
  const selectedSet = new Set(selectedValues || []);
  const resultNodeTypes = [];
  const resultSpecificTypes = [];
  (nodeTypes || []).forEach((nodeType) => {
    const groupLeaves = getNodeTypeLeaves(nodeType, specificTypesByNodeType);
    const selectedInGroup = groupLeaves.filter((leaf) => selectedSet.has(leaf));
    if (selectedInGroup.length === 0) return;
    if (selectedInGroup.length === groupLeaves.length) {
      resultNodeTypes.push(nodeType);
    } else {
      resultSpecificTypes.push(...selectedInGroup);
    }
  });
  if (selectedSet.size > 0 && resultNodeTypes.length === 0 && resultSpecificTypes.length === 0) {
    return { nodeTypes: [], specificTypes: [...selectedSet] };
  }
  return { nodeTypes: resultNodeTypes, specificTypes: resultSpecificTypes };
}

// Cloud/identity providers we render a real logo for. `external` (Nudgebee's own
// tenant-scoped identity nodes) and anything else deliberately gets no icon —
// CloudProviderIcon falls back to the AWS logo for unknown providers, which
// would be misleading on an ExternalService/identity row with no real source.
const KNOWN_CLOUD_PROVIDERS = new Set(['aws', 'k8s', 'gcp', 'azure', 'github', 'gitlab', 'pagerduty', 'selfhosted']);

// parseUniqueKey and formatTypeBadge are imported from ./kgFilterCascade (shared with the
// client-side cascade).

// Build a Node-dropdown option from a unique key + node id. Shapes the row as
// [provider icon] [NodeType badge] <name>  <cluster · location · hierarchy chip>
// — see FilterDropdown OptionItem (icon / badge / label / type slots). The node
// type rides on the left `badge`; the right `type` chip holds the
// cluster/location/namespace context (region · vpc for cloud, cluster ·
// namespace for k8s). Showing all of these lets an operator disambiguate
// same-named nodes across accounts/clusters as well as types and namespaces —
// e.g. two unrelated clusters both having a "nudgebee" namespace. clusterMap
// (unique_key -> k8s cluster name, from FilterOptions.NodeClusterMap) supplies
// the cluster name since it isn't part of the unique key for namespace-scoped
// k8s resources. specificTypeMap (unique_key -> specific_type, from
// FilterOptions.NodeSpecificTypeMap) lets the badge show the concrete source
// (e.g. "PagerDuty User") instead of the generic NodeType (e.g. "User Account")
// when one identity's rows across GitHub/PagerDuty/Nudgebee would otherwise be
// indistinguishable. formatTypeBadge then drops that brand prefix on rows that
// render the provider's icon — the icon carries the source, so the badge spends
// its width on the resource kind ("Config Map", not "Kubernetes Config …").
// displayNameMap (unique_key -> human name, from FilterOptions.DisplayNames)
// supplies the label for identity nodes, whose key segment is a login or an
// opaque provider id rather than a readable name — without it a PagerDuty user
// reads as "PA1B2C3". The login then moves into the context chip, which is empty
// for identity rows (no cluster, location or hierarchy), so one person's two
// accounts are still tellable apart: "Mangglesh Dagar   mangglesh1653".
// The full key plus cluster name are kept in `searchText` so search still
// matches namespace/region/cluster — the display name joins it so an identity
// row matches its human name too — and `displayLabel` mirrors the legacy value
// for any consumer that reads it. The key only carries the broad node type
// (Workload, ComputeInstance), so the specific type and the badge text join too:
// "daemonset", "Daemon Set" and "EC2" then find the rows whose badge reads that (#41140).
export const buildNodeOption = (uniqueKey, id, clusterMap, specificTypeMap, displayNameMap) => {
  const parsed = parseUniqueKey(uniqueKey);
  const cluster = clusterMap?.[uniqueKey];
  if (!parsed) {
    return { label: uniqueKey, displayLabel: uniqueKey, value: id, searchText: uniqueKey };
  }
  const { provider, location, nodeType, hierarchy, name } = parsed;
  const specificType = specificTypeMap?.[uniqueKey];
  const displayName = displayNameMap?.[uniqueKey];
  const contextChip = [displayName ? name : '', cluster, location, hierarchy].filter(Boolean).join(' · ');
  const hasIcon = KNOWN_CLOUD_PROVIDERS.has(provider);
  const badge = formatTypeBadge(specificType || nodeType, provider, hasIcon);
  const option = {
    label: displayName || name || uniqueKey,
    displayLabel: uniqueKey,
    value: id,
    badge,
    type: contextChip,
    // cluster/location/hierarchy are case-sensitive identifiers (k8s cluster,
    // namespace, region, vpc/resource-group id) — keep casing verbatim, don't title-case.
    typeTextTransform: 'none',
    // The humanized full type keeps the brand prefix the badge may drop, so
    // "kubernetes config map" finds the row as well as "config map".
    searchText: [uniqueKey, cluster, displayName, specificType, badge, humanizeType(specificType || nodeType)].filter(Boolean).join(' '),
  };
  if (hasIcon) {
    // The icon is the only thing naming the provider now that the badge doesn't
    // repeat it, so it needs an accessible name. That has to ride on a wrapper
    // rather than SafeIcon's `alt`: SafeIcon returns a JSX `src` verbatim, so
    // `alt` never reaches an element icon.
    option.icon = (
      <Box component='span' role='img' aria-label={provider} sx={{ display: 'inline-flex' }}>
        <CloudProviderIcon cloud_provider={provider} width='16px' height='16px' />
      </Box>
    );
  }
  return option;
};

// Rich tooltip body for a filter's ⓘ: a bold title, a short explanation, and
// optional extra children (e.g. the Node row legend).
const InfoTip = ({ title, children }) => (
  <Box sx={{ maxWidth: 280, py: 'var(--ds-space-1)' }}>
    <Typography
      sx={{ fontSize: 'var(--ds-text-small)', fontWeight: 'var(--ds-font-weight-semibold)', color: 'var(--ds-foreground)', mb: 'var(--ds-space-1)' }}
    >
      {title}
    </Typography>
    <Box sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', lineHeight: 1.5 }}>{children}</Box>
  </Box>
);
InfoTip.propTypes = { title: PropTypes.string.isRequired, children: PropTypes.node.isRequired };

// Wraps a sidebar filter control with a right-aligned ⓘ whose tooltip explains
// what the filter does — matching the info affordance the Label/Attribute
// query-builder filters already render to the right of their input. The
// `& > button` rule stretches the dropdown's (inline-flex) trigger to fill the
// row so the ⓘ sits right beside it, not far off to the right.
const FilterWithInfo = ({ info, children }) => (
  <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', '& > button': { flex: 1, minWidth: 0 } }}>
    {children}
    <Tooltip title={info} placement='top'>
      <Box component='span' sx={{ display: 'inline-flex', alignItems: 'center', color: 'var(--ds-gray-400)', cursor: 'help', flexShrink: 0 }}>
        <InfoOutlinedIcon sx={{ fontSize: 18 }} />
      </Box>
    </Tooltip>
  </Box>
);
FilterWithInfo.propTypes = {
  info: PropTypes.node.isRequired,
  children: PropTypes.node.isRequired,
};

const ServiceMapContent = ({ cardElevation, height }) => {
  const [nodes, setNodes, onNodesChange] = useNodesState([]);
  const [edges, setEdges, onEdgesChange] = useEdgesState([]);
  const { fitView, getNodes, getEdges, setCenter, getViewport, setViewport } = useReactFlow();
  const reactFlowStore = useStoreApi();

  const [isFilterLoading, setIsFilterLoading] = useState(true);
  const [isGraphLoading, setIsGraphLoading] = useState(true);
  // The last graph request failed — the canvas says so instead of showing an
  // empty result, and Apply stays enabled to retry the same filters (#41498).
  const [graphLoadError, setGraphLoadError] = useState(false);
  // The server refused the selection as over its node limit: the value is that
  // limit. Nothing was loaded, so there is nothing to draw or download.
  const [serverNodeLimit, setServerNodeLimit] = useState(0);
  const [rawData, setRawData] = useState({ nodes: [], edges: [] });
  const [selectedAccountIds, setSelectedAccountIds] = useState([]);
  const [accounts, setAccounts] = useState([]);
  const [selectedNodes, setSelectedNodes] = useState([]);
  const [selectedNodeDetails, setSelectedNodeDetails] = useState({});
  const [selectedEdgeDetails, setSelectedEdgeDetails] = useState(null);
  const [isNodeDetailsLoading, setIsNodeDetailsLoading] = useState(false);
  const [isEdgeDetailsLoading, setIsEdgeDetailsLoading] = useState(false);
  const [edgeDetailsUnavailable, setEdgeDetailsUnavailable] = useState(false);
  const [selectedNodeTypes, setSelectedNodeTypes] = useState([]);
  const [selectedLevel, setSelectedLevel] = useState(1);
  const [queryItems, setQueryItems] = useState([]);
  const [queryItemsLabel, setQueryItemsLabel] = useState([]);
  // queryItems/queryItemsLabel are the live (draft) chips; these hold the chips of the
  // applied filters, so Back/Forward snapshots restore the chips that produced each graph.
  const [appliedQueryItems, setAppliedQueryItems] = useState([]);
  const [appliedQueryItemsLabel, setAppliedQueryItemsLabel] = useState([]);
  const [labelFilters, setLabelFilters] = useState('');
  const [attributeFilters, setAttributeFilters] = useState('');
  const [kgFilterOptions, setKgFilterOptions] = useState({});
  const [kgFiltersReady, setKgFiltersReady] = useState(false);
  const [isFilterOptionsRefreshing, setIsFilterOptionsRefreshing] = useState(false);
  const initialKgFilterOptionsRef = useRef(null);
  // Latest node_type -> specific_type breakdown, kept in a ref (not state) so the debounced
  // filter-options request below can read it without retriggering its own effect.
  const nodeTypeGroupingRef = useRef({ nodeTypeList: [], specificTypesByNodeType: {} });
  const kgFiltersInitialized = useRef(false);
  const filterOptionsDebounceRef = useRef(null);
  const prevAccountIdsRef = useRef([]);
  const edgeTooltipRef = useRef(null);

  // Draft filter state — holds pending sidebar changes before Apply is clicked
  const [draftAccountIds, setDraftAccountIds] = useState([]);
  const [draftNodes, setDraftNodes] = useState([]);
  const [draftNodeTypes, setDraftNodeTypes] = useState([]);
  const [draftLevel, setDraftLevel] = useState(1);
  const [draftLabelFilters, setDraftLabelFilters] = useState('');
  const [draftAttributeFilters, setDraftAttributeFilters] = useState('');
  const [filterHistory, setFilterHistory] = useState([]);
  const [filterFuture, setFilterFuture] = useState([]);
  // Bumped to remount a property filter: text typed but not yet a chip lives inside
  // LogQueryBuilderAutocomplete, so clearing the chips alone leaves it in the field (#42911).
  const [labelFilterResetKey, setLabelFilterResetKey] = useState(0);
  const [attributeFilterResetKey, setAttributeFilterResetKey] = useState(0);

  // Pin / search / focus mode state
  const [pinnedNodeId, setPinnedNodeId] = useState(null);
  const [searchResetKey, setSearchResetKey] = useState(0);
  // Text in the "Search nodes…" box; every node whose name or type contains it is highlighted.
  const [nodeSearchQuery, setNodeSearchQuery] = useState('');
  const [focusedNodeId, setFocusedNodeId] = useState(null);
  const [settingsOpen, setSettingsOpen] = useState(false);
  // True while the PNG export runs: ReactFlow renders every node (not just the
  // on-screen ones) so the capture includes the whole visible graph.
  const [isExportingImage, setIsExportingImage] = useState(false);
  // Collapse the left filter sidebar to give the graph canvas more room.
  const [isFilterCollapsed, setIsFilterCollapsed] = useState(false);
  // Width of the absolutely-positioned top-right toolbar (search, Relationships,
  // Download, Settings). The Back / Forward / path row reserves this much room
  // on its right so the path wraps instead of sliding under the toolbar.
  const toolbarRef = useRef(null);
  const [toolbarWidth, setToolbarWidth] = useState(0);

  const graphWrapperRef = useRef(null);
  const edgesByNodeRef = useRef(new Map());
  const pinnedElementsRef = useRef({ nodes: [], edges: [] });
  const nodeDataMapRef = useRef(new Map());
  const nodeSearchDebounceRef = useRef(null);
  const adjacencyMapRef = useRef(new Map());
  const layoutIdRef = useRef(0);
  const originalPositionsRef = useRef(null);
  const preFocusViewportRef = useRef(null);
  const focusLayoutIdRef = useRef(0);
  const nodeDetailRequestRef = useRef(0);
  const edgeDetailRequestRef = useRef(0);
  const isMountedRef = useRef(true);
  const graphAbortRef = useRef(null);
  const skipNextGraphEffectRef = useRef(false);

  // Track mount/unmount (must set true on mount for React strict mode remount)
  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
      clearTimeout(nodeSearchDebounceRef.current);
    };
  }, []);

  // The toolbar's width changes with the Settings button (admins only) and the
  // Download button's loading state, so track it rather than hardcoding it.
  useEffect(() => {
    const toolbar = toolbarRef.current;
    if (!toolbar) return undefined;
    if (typeof ResizeObserver === 'undefined') return undefined;
    const observer = new ResizeObserver(() => setToolbarWidth(toolbar.offsetWidth));
    observer.observe(toolbar);
    return () => observer.disconnect();
  }, []);

  // Refs for path computation in handleInfoClick (these get updated after useMemos are computed)
  const pathComputationRef = useRef({
    adjacencyMap: new Map(),
    edgeTypeLookup: new Map(),
    uniqueServiceKeysMap: new Map(),
    selectedNodes: [],
  });

  const hasUserFilters =
    selectedAccountIds?.length > 0 || selectedNodes?.length > 0 || selectedNodeTypes?.length > 0 || !!labelFilters || !!attributeFilters;

  const kgNodeCount = kgFilterOptions?.nodeCount || 0;
  const isLimitExceeded = serverNodeLimit > 0 || (hasUserFilters ? (rawData?.nodes?.length || 0) > MAX_NODE_LIMIT : kgNodeCount > MAX_NODE_LIMIT);
  // Tenant-level emptiness: filter-options API returned zero nodes AND the user
  // hasn't applied any filters. Indicates KG ingestion hasn't populated yet
  // (vs. "filters returned nothing", which is a different empty state).
  const isTenantEmpty = !hasUserFilters && kgNodeCount === 0;
  // Filters applied but the query matched nothing — without this, the canvas
  // just renders blank with no explanation, indistinguishable from "still loading".
  const isFilteredEmpty = hasUserFilters && !isGraphLoading && (rawData?.nodes?.length || 0) === 0;

  const handleInfoClick = useCallback(async (properties) => {
    const { adjacencyMap, edgeTypeLookup, uniqueServiceKeysMap, selectedNodes } = pathComputationRef.current;
    const nodeId = properties?.node_id;
    let pathToNode = [];

    // Compute path synchronously using local graph data
    if (selectedNodes.length > 0 && nodeId && adjacencyMap.size > 0) {
      const startNode = selectedNodes[0];
      const pathIds = findShortestPath(adjacencyMap, startNode.value, nodeId);

      if (pathIds) {
        pathToNode = pathIds.map((id, index) => {
          const nodeData = uniqueServiceKeysMap.get(id);
          const edgeFromPrev = index > 0 ? edgeTypeLookup.get(`${pathIds[index - 1]}->${id}`) : null;
          return {
            id,
            label: nodeData?.displayLabel || nodeData?.label || id,
            uniqueKey: nodeData?.uniqueKey || nodeData?.label || id,
            name: nodeData?.name || '',
            nodeType: nodeData?.nodeType || '',
            accountName: nodeData?.accountName || '',
            edgeFromPrev,
          };
        });
      }
    }

    // Open modal immediately, then fetch full node details
    const requestId = ++nodeDetailRequestRef.current;
    setIsNodeDetailsLoading(true);
    setSelectedNodeDetails({ node_id: nodeId, pathToNode });

    try {
      const response = await apiKubernetes1.knowledgeGraphGetNode(nodeId);
      if (requestId !== nodeDetailRequestRef.current || !isMountedRef.current) return;
      const fullNode = response?.data?.data?.kg_get_node?.data;
      if (fullNode) {
        setSelectedNodeDetails({ ...fullNode, pathToNode });
      }
    } catch (err) {
      console.error('Failed to fetch node details:', err);
    } finally {
      if (requestId === nodeDetailRequestRef.current && isMountedRef.current) {
        setIsNodeDetailsLoading(false);
      }
    }
  }, []);

  // A role was set or removed from the node details: show the refreshed node
  // there, and update its card and those of the linked instances that took the
  // same change. The drawn cards are patched in place: replacing the graph
  // data would re-lay it out and clear search, focus and highlights.
  const handleRoleChange = useCallback(
    (result) => {
      const updated = result?.node;
      if (!updated?.id) return;
      setSelectedNodeDetails((prev) => ({ ...updated, pathToNode: prev?.pathToNode }));
      const patchCard = (node) =>
        setNodes((nds) =>
          nds.map((n) =>
            n.id === node.id ? { ...n, data: { ...n.data, role: nodeRoleState(node.properties).role, subType: node.logo_id ?? n.data?.subType } } : n
          )
        );
      patchCard(updated);
      // A linked instance's role after the change (its own detected role on a
      // removal) is only known to the server, so its card is read back.
      (result.applied || []).forEach((id) => {
        apiKubernetes1
          .knowledgeGraphGetNode(id)
          .then((res) => {
            const twin = res?.data?.data?.kg_get_node?.data;
            if (twin?.id && isMountedRef.current) patchCard(twin);
          })
          .catch((err) => console.error('Failed to refresh a linked node:', err));
      });
    },
    [setNodes]
  );

  const nodeLookup = useMemo(() => {
    const map = {};
    if (rawData?.nodes) {
      rawData.nodes.forEach((n) => {
        map[n.id] = n.name || n.unique_key || n.id;
      });
    }
    return map;
  }, [rawData]);

  const accountLookup = useAccountLookup(accounts);

  const handleEdgeClick = useCallback(
    async (_event, edge) => {
      if (!edge.data) {
        return;
      }

      const rawEdge = edge.data;
      const sourceName = nodeLookup[rawEdge.source_node_id] || rawEdge.source_node_id;
      const destName = nodeLookup[rawEdge.dest_node_id] || rawEdge.dest_node_id;

      // Open modal immediately with basic info, then fetch full edge details
      const requestId = ++edgeDetailRequestRef.current;
      setIsEdgeDetailsLoading(true);
      setEdgeDetailsUnavailable(false);
      setSelectedEdgeDetails({ ...rawEdge, source_name: sourceName, destination_name: destName });

      try {
        const response = await apiKubernetes1.knowledgeGraphGetEdge(rawEdge.id, rawEdge.source_node_id, rawEdge.dest_node_id);
        if (requestId !== edgeDetailRequestRef.current || !isMountedRef.current) return;
        const fullEdge = response?.data?.data?.kg_get_edge?.data;
        if (fullEdge) {
          setSelectedEdgeDetails({ ...fullEdge, source_name: sourceName, destination_name: destName });
        } else {
          // The graph edge only carries id/endpoints/type, so without the lookup
          // the dialog has nothing to show. Say so rather than render it blank.
          setEdgeDetailsUnavailable(true);
        }
      } catch (err) {
        console.error('Failed to fetch edge details:', err);
        if (requestId === edgeDetailRequestRef.current && isMountedRef.current) {
          setEdgeDetailsUnavailable(true);
        }
      } finally {
        if (requestId === edgeDetailRequestRef.current && isMountedRef.current) {
          setIsEdgeDetailsLoading(false);
        }
      }
    },
    [nodeLookup]
  );

  const handleEdgeMouseEnter = useCallback((_event, edge) => {
    const tooltip = edgeTooltipRef.current;
    if (!tooltip) return;
    const label = edge.data?.relationshipLabel;
    if (label) {
      tooltip.textContent = label;
      tooltip.style.left = `${_event.clientX + 12}px`;
      tooltip.style.top = `${_event.clientY - 8}px`;
      tooltip.style.display = 'block';
    }
  }, []);

  const handleEdgeMouseLeave = useCallback(() => {
    const tooltip = edgeTooltipRef.current;
    if (tooltip) {
      tooltip.style.display = 'none';
    }
  }, []);

  useEffect(() => {
    apiHome
      .getCloudAccounts()
      .then(setAccounts)
      .catch((err) => {
        console.error('Failed to fetch cloud accounts:', err);
        snackbar.error('Failed to load cloud accounts.');
      });
  }, []);

  const fetchFilterOptions = useCallback(() => {
    setIsFilterLoading(true);
    setGraphLoadError(false);
    setServerNodeLimit(0);
    setIsGraphLoading(true);
    apiKubernetes1
      .knowledgeGraphFilterOptions()
      .then((res) => {
        const payload = res?.data?.data?.kg_get_filter_options?.data;
        const errorMessage = res?.data?.errors?.[0]?.message;
        if (errorMessage || !payload) {
          console.error('Failed to fetch knowledge graph filter options:', errorMessage || `status ${res?.status ?? 'unknown'}`);
          snackbar.error('Failed to load filter options.');
          setGraphLoadError(true);
          setIsFilterLoading(false);
          setIsGraphLoading(false);
          return;
        }
        // The payload is columnar (v2); decode it back into the maps the UI consumes.
        // The ref also carries the label/attr key tuple coverage used by the offline
        // label/attribute cascade (kept on the ref only, not rendered).
        const decoded = decodeFilterOptions(payload);
        const filterOptions = {
          ...decoded,
          nodeTypes: buildNodeTypeOptions(decoded.nodeTypeList, decoded.specificTypesByNodeType),
          labelMap: decoded.labelKeys.map((l) => ({ label: l })),
          attributeMap: decoded.attributeKeys.map((l) => ({ label: l })),
        };
        nodeTypeGroupingRef.current = {
          nodeTypeList: decoded.nodeTypeList,
          specificTypesByNodeType: decoded.specificTypesByNodeType,
        };
        initialKgFilterOptionsRef.current = filterOptions;
        setKgFilterOptions(filterOptions);
        setKgFiltersReady(true);
        kgFiltersInitialized.current = true;
        setIsFilterLoading(false);
      })
      .catch((err) => {
        console.error('Failed to fetch knowledge graph filter options:', err);
        snackbar.error('Failed to load filter options.');
        setGraphLoadError(true);
        setIsFilterLoading(false);
        setIsGraphLoading(false);
      });
  }, []);

  useEffect(() => {
    fetchFilterOptions();
  }, [fetchFilterOptions]);

  // Cascading filter effect: re-fetch filter options live as draft account/node type selections change
  // (only refreshes dropdown options, does not rebuild the graph)
  useEffect(() => {
    if (!kgFiltersInitialized.current) return;

    const hasAccountFilter = draftAccountIds?.length > 0;
    const hasNodeTypeFilter = draftNodeTypes?.length > 0;

    // No active draft filters — restore initial options without a network call.
    if (!hasAccountFilter && !hasNodeTypeFilter) {
      setIsFilterOptionsRefreshing(false);
      if (initialKgFilterOptionsRef.current) {
        setKgFilterOptions((prev) => ({
          ...prev,
          nodeTypes: initialKgFilterOptionsRef.current.nodeTypes,
          nodeTypeList: initialKgFilterOptionsRef.current.nodeTypeList,
          specificTypesByNodeType: initialKgFilterOptionsRef.current.specificTypesByNodeType,
          labelMap: initialKgFilterOptionsRef.current.labelMap,
          attributeMap: initialKgFilterOptionsRef.current.attributeMap,
          nodeIdMap: initialKgFilterOptionsRef.current.nodeIdMap,
          nodeClusterMap: initialKgFilterOptionsRef.current.nodeClusterMap,
          nodeSpecificTypeMap: initialKgFilterOptionsRef.current.nodeSpecificTypeMap,
          nodeDisplayNameMap: initialKgFilterOptionsRef.current.nodeDisplayNameMap,
        }));
        nodeTypeGroupingRef.current = {
          nodeTypeList: initialKgFilterOptionsRef.current.nodeTypeList || [],
          specificTypesByNodeType: initialKgFilterOptionsRef.current.specificTypesByNodeType || {},
        };
      }
      return;
    }

    let cancelled = false;

    // Detect whether the draft account selection changed since the last run.
    const currentAccountValues = (draftAccountIds || []).map((e) => e.value).sort((a, b) => String(a).localeCompare(String(b)));
    const prevAccountValues = prevAccountIdsRef.current;
    const accountChanged =
      currentAccountValues.length !== prevAccountValues.length || currentAccountValues.some((v, i) => v !== prevAccountValues[i]);
    prevAccountIdsRef.current = currentAccountValues;

    const suppressNodeTypesUpdate = draftNodeTypes?.length > 0 && !accountChanged;

    // Apply the client-computed dropdown scoping. Mirrors the previous network
    // onFilterOptionsSuccess shape: still gates the Node-Type update behind
    // suppressNodeTypesUpdate, always refreshes the Node maps, and scopes the
    // label/attribute key lists (Option-B tuple coverage) to the current selection.
    const applyComputedOptions = (computed) => {
      if (cancelled) return;
      const { nodeTypeList, specificTypesByNodeType } = computed;
      const updates = {
        ...(!suppressNodeTypesUpdate && {
          nodeTypes: buildNodeTypeOptions(nodeTypeList, specificTypesByNodeType),
          nodeTypeList,
          specificTypesByNodeType,
        }),
        labelMap: computed.labelMap,
        attributeMap: computed.attributeMap,
        nodeIdMap: computed.nodeIdMap,
        nodeClusterMap: computed.nodeClusterMap,
        nodeSpecificTypeMap: computed.nodeSpecificTypeMap,
        nodeDisplayNameMap: computed.nodeDisplayNameMap,
      };
      if (!suppressNodeTypesUpdate) {
        nodeTypeGroupingRef.current = { nodeTypeList, specificTypesByNodeType };
      }
      setKgFilterOptions((prev) => ({ ...prev, ...updates }));
      setIsFilterOptionsRefreshing(false);
    };

    clearTimeout(filterOptionsDebounceRef.current);
    filterOptionsDebounceRef.current = setTimeout(() => {
      // Baseline is guaranteed loaded here (the effect early-returns until
      // kgFiltersInitialized flips, which happens after the ref is set), but guard
      // defensively so a future refactor can't scope the dropdowns to empty maps.
      const baseline = initialKgFilterOptionsRef.current;
      if (cancelled || !baseline) return;
      setIsFilterOptionsRefreshing(true);
      const { nodeTypes: draftBroadNodeTypes, specificTypes: draftSpecificTypes } = splitNodeTypeSelection(
        draftNodeTypes?.map((e) => e.value),
        nodeTypeGroupingRef.current.nodeTypeList,
        nodeTypeGroupingRef.current.specificTypesByNodeType
      );
      // Scope the dropdowns entirely client-side from the unfiltered baseline — no backend round-trip.
      const computed = computeFilterOptionsClientSide(baseline, {
        accountIds: draftAccountIds?.map((e) => e.value),
        broadNodeTypes: draftBroadNodeTypes,
        specificTypes: draftSpecificTypes,
      });
      applyComputedOptions(computed);
    }, 150);

    return () => {
      cancelled = true;
      clearTimeout(filterOptionsDebounceRef.current);
    };
  }, [draftAccountIds, draftNodeTypes]);

  const fetchGraph = useCallback(
    ({ accountIds, nodeIds, nodeTypes, level, labelFiltersVal, attributeFiltersVal } = {}) => {
      const acIds = accountIds ?? selectedAccountIds;
      const nIds = nodeIds ?? selectedNodes;
      const nTypes = nodeTypes ?? selectedNodeTypes;
      const lvl = level ?? selectedLevel;
      const lblFilters = labelFiltersVal ?? labelFilters;
      const attrFilters = attributeFiltersVal ?? attributeFilters;

      const userFilters = acIds?.length > 0 || nIds?.length > 0 || nTypes?.length > 0 || !!lblFilters || !!attrFilters;

      // The unfiltered view is chosen from the filter options' node count (too
      // large to render, still building, or the whole graph). Without loaded
      // options there is no count, and an unfiltered request shows a populated
      // tenant as "Building your Knowledge Graph" (#43880). So every unfiltered
      // load (Retry, Apply, Clear, history, Settings save) loads the options
      // instead; once they arrive, the graph effect fetches. The skip flag is
      // cleared so that effect fetch is not swallowed.
      if (!userFilters && !kgFiltersReady) {
        skipNextGraphEffectRef.current = false;
        fetchFilterOptions();
        return;
      }

      setGraphLoadError(false);
      setServerNodeLimit(0);

      if (!userFilters && (kgNodeCount || 0) > MAX_NODE_LIMIT) {
        setRawData({ nodes: [], edges: [] });
        setIsGraphLoading(false);
        return;
      }

      // Abort any in-flight graph request
      if (graphAbortRef.current) graphAbortRef.current.abort();
      const abortController = new AbortController();
      graphAbortRef.current = abortController;

      setIsGraphLoading(true);

      let labelFilter = {};
      if (lblFilters) {
        const parsedJson = safeJSONParse(lblFilters);
        if (parsedJson) labelFilter = parsedJson;
      }
      let attributeFilter = {};
      if (attrFilters) {
        const parsedJson = safeJSONParse(attrFilters);
        if (parsedJson) attributeFilter = parsedJson;
      }

      const { nodeTypes: broadNodeTypes, specificTypes } = splitNodeTypeSelection(
        nTypes?.map((e) => e.value),
        nodeTypeGroupingRef.current.nodeTypeList,
        nodeTypeGroupingRef.current.specificTypesByNodeType
      );

      apiKubernetes1
        .knowledgeGraph(
          {
            accountIds: acIds?.map((e) => e.value),
            nodeIds: nIds?.map((e) => e.value),
            nodeTypes: broadNodeTypes,
            specificTypes,
            ...(nIds?.length > 0 ? { levels: lvl } : {}),
            ...(labelFilter?.length ? { labels: Object.fromEntries(labelFilter.map((x) => [x.key, x.value])) } : {}),
            ...(attributeFilter?.length ? { attributes: Object.fromEntries(attributeFilter.map((x) => [x.key, x.value])) } : {}),
          },
          abortController.signal
        )
        .then((res) => {
          // A failed request still resolves here: queryGraphQL's catch returns
          // the error response rather than throwing on a 502, and the gateway
          // reports upstream/parse/permission failures as an `errors` array on
          // a 200. Both used to fall through to the empty graph below and
          // render as "No nodes match your filters" with no error shown
          // (#40696). Treat an errors array — or a missing payload with no
          // errors (e.g. a network failure that resolves to a bare XHR) — as a
          // failure, and keep the empty-but-valid graph as a real empty state.
          // Over the server's node limit is a refusal, not a failure: show the
          // "too large" state with the limit instead of the error and Retry.
          const refusedOver = graphNodeLimitRefusal(res);
          if (refusedOver) {
            setRawData({ nodes: [], edges: [] });
            setServerNodeLimit(refusedOver);
            setIsGraphLoading(false);
            return;
          }
          const payload = res?.data?.data?.kg_get_complete_graph?.data;
          const errorMessage = res?.data?.errors?.[0]?.message;
          if (errorMessage || !payload) {
            console.error('Failed to fetch knowledge graph:', errorMessage || `status ${res?.status ?? 'unknown'}`);
            snackbar.error('Failed to load knowledge graph data.');
            setRawData({ nodes: [], edges: [] });
            setGraphLoadError(true);
            setIsGraphLoading(false);
            return;
          }
          setRawData(payload);
          if (!payload.nodes?.length) {
            setIsGraphLoading(false);
          }
        })
        .catch((error) => {
          if (abortController.signal.aborted) return;
          console.error('Failed to fetch knowledge graph:', error);
          snackbar.error('Failed to load knowledge graph data.');
          // Same as the error paths above: drop the previous filters' graph so
          // it can't be shown or downloaded as this request's result.
          setRawData({ nodes: [], edges: [] });
          setGraphLoadError(true);
          setIsGraphLoading(false);
        });
    },
    [
      selectedAccountIds,
      selectedNodes,
      selectedNodeTypes,
      selectedLevel,
      labelFilters,
      attributeFilters,
      kgNodeCount,
      kgFiltersReady,
      fetchFilterOptions,
    ]
  );

  // Snapshot the current applied state onto the history stack (max 20 entries)
  const pushToHistory = useCallback(() => {
    const snapshot = {
      selectedAccountIds,
      selectedNodes,
      selectedNodeTypes,
      selectedLevel,
      labelFilters,
      attributeFilters,
      queryItems: appliedQueryItems,
      queryItemsLabel: appliedQueryItemsLabel,
    };
    setFilterHistory((prev) => [...prev.slice(-19), snapshot]);
    setFilterFuture([]); // new action invalidates forward history
  }, [
    selectedAccountIds,
    selectedNodes,
    selectedNodeTypes,
    selectedLevel,
    labelFilters,
    attributeFilters,
    appliedQueryItems,
    appliedQueryItemsLabel,
  ]);

  // Pop last snapshot and restore all state + re-fetch the graph
  const handleBack = useCallback(() => {
    if (filterHistory.length === 0) return;
    const snapshot = filterHistory[filterHistory.length - 1];
    setFilterHistory((prev) => prev.slice(0, -1));

    // Save current state to future stack so Forward can return here
    setFilterFuture((prev) => [
      ...prev,
      {
        selectedAccountIds,
        selectedNodes,
        selectedNodeTypes,
        selectedLevel,
        labelFilters,
        attributeFilters,
        queryItems: appliedQueryItems,
        queryItemsLabel: appliedQueryItemsLabel,
      },
    ]);

    // Restore applied state
    setSelectedAccountIds(snapshot.selectedAccountIds);
    setSelectedNodes(snapshot.selectedNodes);
    setSelectedNodeTypes(snapshot.selectedNodeTypes);
    setSelectedLevel(snapshot.selectedLevel);
    setLabelFilters(snapshot.labelFilters);
    setAttributeFilters(snapshot.attributeFilters);

    // Sync draft state so sidebar reflects the restored values
    setDraftAccountIds(snapshot.selectedAccountIds);
    setDraftNodes(snapshot.selectedNodes);
    setDraftNodeTypes(snapshot.selectedNodeTypes);
    setDraftLevel(snapshot.selectedLevel);
    setDraftLabelFilters(snapshot.labelFilters);
    setDraftAttributeFilters(snapshot.attributeFilters);

    // Restore filter builder chip UI state
    setQueryItems(snapshot.queryItems);
    setQueryItemsLabel(snapshot.queryItemsLabel);
    setAppliedQueryItems(snapshot.queryItems);
    setAppliedQueryItemsLabel(snapshot.queryItemsLabel);

    // Fire fetch immediately; skip the useEffect duplicate trigger
    skipNextGraphEffectRef.current = true;
    fetchGraph({
      accountIds: snapshot.selectedAccountIds,
      nodeIds: snapshot.selectedNodes,
      nodeTypes: snapshot.selectedNodeTypes,
      level: snapshot.selectedLevel,
      labelFiltersVal: snapshot.labelFilters,
      attributeFiltersVal: snapshot.attributeFilters,
    });
  }, [
    filterHistory,
    selectedAccountIds,
    selectedNodes,
    selectedNodeTypes,
    selectedLevel,
    labelFilters,
    attributeFilters,
    appliedQueryItems,
    appliedQueryItemsLabel,
    fetchGraph,
    setSelectedAccountIds,
    setSelectedNodes,
    setSelectedNodeTypes,
    setSelectedLevel,
    setLabelFilters,
    setAttributeFilters,
    setDraftAccountIds,
    setDraftNodes,
    setDraftNodeTypes,
    setDraftLevel,
    setDraftLabelFilters,
    setDraftAttributeFilters,
    setQueryItems,
    setQueryItemsLabel,
  ]);

  // Pop from future stack and restore — mirror of handleBack
  const handleForward = useCallback(() => {
    if (filterFuture.length === 0) return;
    const snapshot = filterFuture[filterFuture.length - 1];
    setFilterFuture((prev) => prev.slice(0, -1));

    // Save current state to history stack so Back can return here
    setFilterHistory((prev) => [
      ...prev.slice(-19),
      {
        selectedAccountIds,
        selectedNodes,
        selectedNodeTypes,
        selectedLevel,
        labelFilters,
        attributeFilters,
        queryItems: appliedQueryItems,
        queryItemsLabel: appliedQueryItemsLabel,
      },
    ]);

    // Restore applied state
    setSelectedAccountIds(snapshot.selectedAccountIds);
    setSelectedNodes(snapshot.selectedNodes);
    setSelectedNodeTypes(snapshot.selectedNodeTypes);
    setSelectedLevel(snapshot.selectedLevel);
    setLabelFilters(snapshot.labelFilters);
    setAttributeFilters(snapshot.attributeFilters);

    // Sync draft state so sidebar reflects the restored values
    setDraftAccountIds(snapshot.selectedAccountIds);
    setDraftNodes(snapshot.selectedNodes);
    setDraftNodeTypes(snapshot.selectedNodeTypes);
    setDraftLevel(snapshot.selectedLevel);
    setDraftLabelFilters(snapshot.labelFilters);
    setDraftAttributeFilters(snapshot.attributeFilters);

    // Restore filter builder chip UI state
    setQueryItems(snapshot.queryItems);
    setQueryItemsLabel(snapshot.queryItemsLabel);
    setAppliedQueryItems(snapshot.queryItems);
    setAppliedQueryItemsLabel(snapshot.queryItemsLabel);

    // Fire fetch immediately; skip the useEffect duplicate trigger
    skipNextGraphEffectRef.current = true;
    fetchGraph({
      accountIds: snapshot.selectedAccountIds,
      nodeIds: snapshot.selectedNodes,
      nodeTypes: snapshot.selectedNodeTypes,
      level: snapshot.selectedLevel,
      labelFiltersVal: snapshot.labelFilters,
      attributeFiltersVal: snapshot.attributeFilters,
    });
  }, [
    filterFuture,
    selectedAccountIds,
    selectedNodes,
    selectedNodeTypes,
    selectedLevel,
    labelFilters,
    attributeFilters,
    appliedQueryItems,
    appliedQueryItemsLabel,
    fetchGraph,
    setSelectedAccountIds,
    setSelectedNodes,
    setSelectedNodeTypes,
    setSelectedLevel,
    setLabelFilters,
    setAttributeFilters,
    setDraftAccountIds,
    setDraftNodes,
    setDraftNodeTypes,
    setDraftLevel,
    setDraftLabelFilters,
    setDraftAttributeFilters,
    setQueryItems,
    setQueryItemsLabel,
  ]);

  useEffect(() => {
    if (!kgFiltersReady) return;
    // Skip if handleApply/handleClear already fired the fetch synchronously
    if (skipNextGraphEffectRef.current) {
      skipNextGraphEffectRef.current = false;
      return;
    }
    fetchGraph();
    return () => {
      // Don't abort when handleApply/handleClear already fired the fetch —
      // skipNextGraphEffectRef is true only in that window.
      if (!skipNextGraphEffectRef.current && graphAbortRef.current) graphAbortRef.current.abort();
    };
  }, [
    kgFiltersReady,
    kgNodeCount,
    hasUserFilters,
    selectedAccountIds,
    selectedNodes,
    selectedNodeTypes,
    labelFilters,
    attributeFilters,
    selectedLevel,
  ]);

  // Stable focus mode callback ref — allows passing a stable fn to useGraphBuilder
  // while enterFocusMode itself can be defined later (after adjacency map is available)
  const enterFocusModeRef = useRef(null);
  const stableEnterFocusMode = useCallback((nodeId) => {
    enterFocusModeRef.current?.(nodeId);
  }, []);

  const { initialNodes, initialEdges } = useGraphBuilder(rawData, handleInfoClick, accountLookup, stableEnterFocusMode);

  // Download: CSV only needs the graph response, so it stays available when the
  // filtered result is over the render limit (nothing drawn). The image needs the
  // drawn canvas. Without filters on a tenant over the limit the graph is never
  // fetched, so there is nothing to export — the tooltip says why.
  const isGraphRendered = !isLimitExceeded && nodes.length > 0;
  let downloadDisabledReason = '';
  if (isGraphLoading) downloadDisabledReason = 'Loading the graph…';
  else if (graphLoadError) downloadDisabledReason = 'The graph failed to load.';
  else if (serverNodeLimit)
    downloadDisabledReason = `More than ${serverNodeLimit.toLocaleString()} nodes match, too many to load. Narrow the filters to download.`;
  else if (!hasUserFilters && isLimitExceeded)
    downloadDisabledReason = `The whole graph has ${kgNodeCount.toLocaleString()} nodes, too many to load. Apply a filter to download.`;
  else if (!initialNodes.length) downloadDisabledReason = hasUserFilters ? 'No nodes match your filters.' : 'The knowledge graph is empty.';

  const adjacencyMap = useMemo(() => {
    const map = new Map();
    initialEdges.forEach((edge) => {
      if (!map.has(edge.source)) {
        map.set(edge.source, new Set());
      }
      if (!map.has(edge.target)) {
        map.set(edge.target, new Set());
      }
      map.get(edge.source).add(edge.target);
      map.get(edge.target).add(edge.source);
    });
    return map;
  }, [initialEdges]);

  // Edge type lookup: Maps "sourceId->targetId" to relationship label
  const edgeTypeLookup = useMemo(() => {
    const map = new Map();
    initialEdges.forEach((edge) => {
      const label = edge.data?.relationshipLabel || edge.label;
      map.set(`${edge.source}->${edge.target}`, label);
      map.set(`${edge.target}->${edge.source}`, label);
    });
    return map;
  }, [initialEdges]);

  // DOM-based hover: Directly toggle CSS classes on DOM elements instead of
  // calling setNodes/setEdges which triggers O(n) React re-renders for all nodes/edges.
  const hoveredElementsRef = useRef({ nodes: [], edges: [] });

  // Keep adjacencyMapRef in sync so stable pin/focus callbacks always read the latest map
  useEffect(() => {
    adjacencyMapRef.current = adjacencyMap;
  }, [adjacencyMap]);

  // clearPinHighlight: removes DOM pin classes only (no React state mutation)
  const clearPinHighlight = useCallback(() => {
    const wrapper = graphWrapperRef.current;
    if (wrapper) wrapper.classList.remove('kg-pin-active');
    const { nodes: pNodes, edges: pEdges } = pinnedElementsRef.current;
    pNodes.forEach((el) => el.classList.remove('kg-node-pin-highlighted'));
    pEdges.forEach((el) => el.classList.remove('kg-edge-pin-highlighted'));
    pinnedElementsRef.current = { nodes: [], edges: [] };
  }, []);

  // applyPinHighlight: highlights nodeId + its direct neighbors persistently via CSS classes
  const applyPinHighlight = useCallback(
    (nodeId) => {
      const wrapper = graphWrapperRef.current;
      if (!wrapper || !nodeId) return;

      clearPinHighlight();

      const neighbors = adjacencyMapRef.current.get(nodeId) || new Set();
      wrapper.classList.add('kg-pin-active');

      const touchedNodes = [];
      for (const id of [nodeId, ...neighbors]) {
        const el = wrapper.querySelector(`.react-flow__node[data-id="${id}"]`);
        if (el) {
          el.classList.add('kg-node-pin-highlighted');
          touchedNodes.push(el);
        }
      }

      // If the pinned node isn't known in the graph data, clear and bail.
      // (touchedNodes may be empty simply because the node is off-screen and
      // not rendered in the DOM yet, so we check the data map instead.)
      if (!nodeDataMapRef.current.has(nodeId)) {
        wrapper.classList.remove('kg-pin-active');
        setPinnedNodeId(null);
        return;
      }

      const touchedEdges = [];
      const connectedEdgeIds = edgesByNodeRef.current.get(nodeId);
      if (connectedEdgeIds) {
        for (const edgeId of connectedEdgeIds) {
          const el = wrapper.querySelector(`.react-flow__edge[data-testid="rf__edge-${edgeId}"]`);
          if (el) {
            el.classList.add('kg-edge-pin-highlighted');
            touchedEdges.push(el);
          }
        }
      }

      pinnedElementsRef.current = { nodes: touchedNodes, edges: touchedEdges };
    },
    [clearPinHighlight]
  );

  const handleNodeMouseEnter = useCallback(
    (_, node) => {
      const wrapper = graphWrapperRef.current;
      if (!wrapper) return;

      const hoveredId = node.id;
      const neighbors = adjacencyMap.get(hoveredId) || new Set();

      // Mark the wrapper as having a hovered state (enables global dimming via CSS)
      wrapper.classList.add('kg-hover-active');

      // Targeted node highlighting: O(neighbors) instead of O(allNodes)
      const touchedNodes = [];
      const highlightIds = [hoveredId, ...neighbors];
      for (const nodeId of highlightIds) {
        const el = wrapper.querySelector(`.react-flow__node[data-id="${nodeId}"]`);
        if (el) {
          el.classList.add('kg-node-highlighted');
          touchedNodes.push(el);
        }
      }

      // Targeted edge highlighting using precomputed index: O(connectedEdges) instead of O(allEdges^2)
      const touchedEdges = [];
      const connectedEdgeIds = edgesByNodeRef.current.get(hoveredId);
      if (connectedEdgeIds) {
        for (const edgeId of connectedEdgeIds) {
          const el = wrapper.querySelector(`.react-flow__edge[data-testid="rf__edge-${edgeId}"]`);
          if (el) {
            el.classList.add('kg-edge-highlighted');
            touchedEdges.push(el);
          }
        }
      }

      hoveredElementsRef.current = { nodes: touchedNodes, edges: touchedEdges };
    },
    [adjacencyMap]
  );

  const handleNodeMouseLeave = useCallback(() => {
    const wrapper = graphWrapperRef.current;
    if (!wrapper) return;

    wrapper.classList.remove('kg-hover-active');

    // Remove classes from previously highlighted elements
    const { nodes: prevNodes, edges: prevEdges } = hoveredElementsRef.current;
    prevNodes.forEach((el) => el.classList.remove('kg-node-highlighted'));
    prevEdges.forEach((el) => el.classList.remove('kg-edge-highlighted'));
    hoveredElementsRef.current = { nodes: [], edges: [] };

    // Restore pin highlight if one is active (hover temporarily overrides pin)
    if (pinnedNodeId) {
      applyPinHighlight(pinnedNodeId);
    }
  }, [pinnedNodeId, applyPinHighlight]); // eslint-disable-line react-hooks/exhaustive-deps

  // Keep nodeDataMapRef in sync for search DOM manipulation (nodeId -> node.data)
  useEffect(() => {
    const map = new Map();
    nodes.forEach((n) => map.set(n.id, n.data));
    nodeDataMapRef.current = map;
  }, [nodes]);

  // Autocomplete suggestions derived from current graph nodes.
  // Two-pass: detect cross-account name collisions first, then build disambiguated labels.
  // Dedup key is (name, accountId) so nodes with the same name in different accounts both appear.
  const searchSuggestions = useMemo(() => {
    // Pass 1: find names that appear in more than one account
    const nameAccounts = new Map();
    for (const node of nodes) {
      const name = node.data?.name || '';
      if (!name) continue;
      if (!nameAccounts.has(name)) nameAccounts.set(name, new Set());
      nameAccounts.get(name).add(node.data?.accountId || '');
    }

    // Pass 2: build suggestions deduped by (name, accountId)
    const seen = new Set();
    const result = [];
    for (const node of nodes) {
      const name = node.data?.name || '';
      if (!name) continue;
      const accountId = node.data?.accountId || '';
      const key = `${name}::${accountId}`;
      if (seen.has(key)) continue;
      seen.add(key);
      const isAmbiguous = (nameAccounts.get(name)?.size || 0) > 1;
      const label = isAmbiguous ? `${name} · ${node.data?.accountName || accountId}` : name;
      result.push({ label, type: node.data?.type || '', id: node.id });
    }
    return result.sort((a, b) => a.label.localeCompare(b.label));
  }, [nodes]);

  // handleNodeSearch: uses ReactFlow className prop so off-screen nodes are correctly
  // styled when they scroll into the viewport (DOM-only approach misses them with
  // onlyRenderVisibleElements={true}).
  const handleNodeSearch = useCallback(
    (query) => {
      if (!query.trim()) {
        setNodes((nds) => nds.map((n) => ({ ...n, className: undefined })));
        return;
      }

      const lq = query.toLowerCase();
      const matchingNodeIds = new Set();

      for (const [nodeId, nodeData] of nodeDataMapRef.current.entries()) {
        const name = (nodeData?.name || '').toLowerCase();
        const type = (nodeData?.type || '').toLowerCase();
        if (name.includes(lq) || type.includes(lq)) {
          matchingNodeIds.add(nodeId);
        }
      }

      // Apply via ReactFlow className prop — works for visible and off-screen nodes
      setNodes((nds) => nds.map((n) => ({ ...n, className: matchingNodeIds.has(n.id) ? 'kg-node-search-match' : undefined })));
    },
    [setNodes]
  );

  // Reset transient view state (search spotlight, focus mode, click-to-pin highlight) whenever the
  // graph re-fetches. The pin highlight dims the whole graph except the pinned node + its neighbors
  // via the `kg-pin-active` class on the (stable) graph wrapper. If it survives a re-fetch, the new
  // graph stays dimmed — and after navigating back the pinned node is just one node in a much larger
  // graph, so almost everything renders faded (issue #31886). Clearing it here keeps the visual state
  // consistent before and after navigation, the same way search/focus already reset.
  useEffect(() => {
    setSearchResetKey((k) => k + 1);
    setNodeSearchQuery('');
    clearTimeout(nodeSearchDebounceRef.current);
    setFocusedNodeId(null);
    originalPositionsRef.current = null;
    clearPinHighlight();
    setPinnedNodeId(null);
    // Node/edge classNames reset automatically when setNodes/setEdges replaces state with new rawData
  }, [rawData]); // eslint-disable-line react-hooks/exhaustive-deps

  // Focus mode: hide all nodes except the focused node and its direct neighbors, and
  // re-run layout on the subgraph so visible nodes cluster tightly instead of inheriting
  // their scattered positions from the full-graph layout.
  const enterFocusMode = useCallback(
    async (nodeId) => {
      const currentNodes = getNodes();
      const currentEdges = getEdges();

      if (!originalPositionsRef.current) {
        originalPositionsRef.current = new Map(currentNodes.map((n) => [n.id, n.position]));
        preFocusViewportRef.current = getViewport();
      }

      const connectedIds = new Set([nodeId, ...(adjacencyMapRef.current.get(nodeId) || [])]);
      const subNodes = currentNodes.filter((n) => connectedIds.has(n.id)).map((n) => ({ ...n, position: { x: 0, y: 0 } }));
      const subEdges = currentEdges.filter((e) => connectedIds.has(e.source) && connectedIds.has(e.target));

      setFocusedNodeId(nodeId);
      clearPinHighlight();
      setPinnedNodeId(null);
      setSearchResetKey((k) => k + 1);
      setNodeSearchQuery('');
      clearTimeout(nodeSearchDebounceRef.current);
      // Drop the search highlight now, not only after the focus layout resolves: that layout
      // can be superseded (e.g. focus exited mid-layout) and would leave stale highlights.
      handleNodeSearch('');

      const currentLayoutId = ++focusLayoutIdRef.current;
      const layouted = await getLayoutedElements(subNodes, subEdges);
      if (currentLayoutId !== focusLayoutIdRef.current) return;

      const newPosById = new Map((layouted.nodes || []).map((n) => [n.id, n.position]));

      setNodes((nds) =>
        nds.map((n) => {
          if (connectedIds.has(n.id)) {
            return {
              ...n,
              hidden: false,
              position: newPosById.get(n.id) || n.position,
              className: undefined,
            };
          }
          return { ...n, hidden: true, className: undefined };
        })
      );
      setEdges((eds) => eds.map((e) => ({ ...e, hidden: !connectedIds.has(e.source) || !connectedIds.has(e.target) })));

      setTimeout(() => {
        // Focus was left (exitFocusMode bumps the id) or moved to another node meanwhile.
        if (currentLayoutId !== focusLayoutIdRef.current) return;
        // Too many neighbours to fit at the min zoom: centre on the focused node instead of the
        // subgraph's bounds, which would leave the focused node off screen (#41141).
        const { width, height } = reactFlowStore.getState();
        const center = getFocusCenter(
          getNodes().filter((n) => !n.hidden),
          nodeId,
          width,
          height,
          FIT_VIEW_MIN_ZOOM,
          0.2
        );
        if (center) setCenter(center.x, center.y, { zoom: FIT_VIEW_MIN_ZOOM, duration: 300 });
        else fitView({ duration: 300, padding: 0.2, minZoom: FIT_VIEW_MIN_ZOOM });
      }, 100);
    },
    [getNodes, getEdges, setNodes, setEdges, fitView, setCenter, getViewport, reactFlowStore, clearPinHighlight, handleNodeSearch]
  );

  const exitFocusMode = useCallback(() => {
    const snapshot = originalPositionsRef.current;
    const viewport = preFocusViewportRef.current;
    setNodes((nds) =>
      nds.map((n) => ({
        ...n,
        hidden: false,
        position: snapshot?.get(n.id) || n.position,
      }))
    );
    setEdges((eds) => eds.map((e) => ({ ...e, hidden: false })));
    originalPositionsRef.current = null;
    preFocusViewportRef.current = null;
    focusLayoutIdRef.current++;
    setFocusedNodeId(null);
    // Return to the pan/zoom the user had before focusing, not a fresh fit of the whole graph.
    setTimeout(() => (viewport ? setViewport(viewport, { duration: 300 }) : fitView({ duration: 300, minZoom: FIT_VIEW_MIN_ZOOM })), 50);
  }, [setNodes, setEdges, fitView, setViewport]);

  // Keep the stable ref pointer up to date whenever enterFocusMode changes (adjacency map update)
  useEffect(() => {
    enterFocusModeRef.current = enterFocusMode;
  }, [enterFocusMode]);

  useEffect(() => {
    const currentLayoutId = ++layoutIdRef.current;

    if (isLimitExceeded) {
      setNodes([]);
      setEdges([]);
      setIsGraphLoading(false);
      return;
    }

    if (!initialNodes.length) {
      setNodes([]);
      setEdges([]);
      return;
    }
    const runLayout = async () => {
      try {
        const layouted = await getLayoutedElements(initialNodes, initialEdges);
        if (currentLayoutId !== layoutIdRef.current) return;
        setNodes(layouted.nodes);
        setEdges(layouted.edges);
        // A graph too big to fit at FIT_VIEW_MIN_ZOOM would be centred on its bounding box,
        // which can be empty space (#41135); centre on the node nearest it instead.
        setTimeout(
          () =>
            window.requestAnimationFrame(() => {
              if (currentLayoutId !== layoutIdRef.current) return;
              const { width, height } = reactFlowStore.getState();
              const center = getAutoFitCenter(layouted.nodes, width, height, FIT_VIEW_MIN_ZOOM);
              if (center) setCenter(center.x, center.y, { zoom: FIT_VIEW_MIN_ZOOM });
              else fitView({ minZoom: FIT_VIEW_MIN_ZOOM });
            }),
          50
        );
      } finally {
        if (currentLayoutId === layoutIdRef.current) {
          setIsGraphLoading(false);
        }
      }
    };
    runLayout();
  }, [initialNodes, initialEdges, fitView, setCenter, reactFlowStore, setNodes, setEdges, isLimitExceeded]);

  // PNG export: isExportingImage turned off onlyRenderVisibleElements; wait two
  // frames for the off-screen nodes to reach the DOM, then capture.
  useEffect(() => {
    if (!isExportingImage) return;
    // The menu closes over the canvas, so the pointer usually rests on a node and its
    // hover dimming would be baked into the image. Drop it (hover is re-armed after
    // export; a pinned node keeps its highlight).
    graphWrapperRef.current?.classList.remove('kg-hover-active');
    let cancelled = false;
    let innerFrame;
    const outerFrame = window.requestAnimationFrame(() => {
      innerFrame = window.requestAnimationFrame(async () => {
        try {
          const viewportEl = graphWrapperRef.current?.querySelector('.react-flow__viewport');
          await downloadGraphImage(viewportEl, getNodes());
        } catch (error) {
          console.error('Error generating knowledge graph image:', error);
          snackbar.error('Failed to generate the graph image.');
        } finally {
          if (!cancelled) setIsExportingImage(false);
        }
      });
    });
    return () => {
      cancelled = true;
      window.cancelAnimationFrame(outerFrame);
      window.cancelAnimationFrame(innerFrame);
    };
  }, [isExportingImage, getNodes]);

  // Precompute edge index: nodeId -> Set of edge IDs connected to that node (for O(1) hover lookup)
  useEffect(() => {
    const map = new Map();
    edges.forEach((e) => {
      if (!map.has(e.source)) map.set(e.source, new Set());
      if (!map.has(e.target)) map.set(e.target, new Set());
      map.get(e.source).add(e.id);
      map.get(e.target).add(e.id);
    });
    edgesByNodeRef.current = map;
  }, [edges]);

  const uniqueServiceKeys = useMemo(() => {
    return (
      rawData?.nodes?.map((f) => {
        // slim response: f.kind, f.name, f.account_id, f.unique_key
        const accountName = accountLookup.get(f.account_id) || f.account_id || '';
        const displayName = f.name || f.unique_key;
        const simplifiedLabel = f.name ? `${f.name} (${humanizeType(f.kind)})` : f.unique_key;

        return {
          label: f.unique_key,
          displayLabel: simplifiedLabel,
          value: f.id,
          name: displayName,
          nodeType: f.kind,
          uniqueKey: f.unique_key,
          accountName: accountName,
          accountId: f.account_id,
        };
      }) || []
    );
  }, [rawData, accountLookup]);

  // O(1) lookup map for uniqueServiceKeys by node ID (replaces multiple .find() calls)
  const uniqueServiceKeysMap = useMemo(() => {
    const map = new Map();
    uniqueServiceKeys.forEach((item) => map.set(item.value, item));
    return map;
  }, [uniqueServiceKeys]);

  // Node dropdown options.
  // When nodes are selected and the graph has loaded, show only neighbors of the selected
  // nodes (cascading). Falls back to the full Stage-1 API list when no nodes are selected
  // or the graph hasn't loaded yet.
  const filterNodeOptions = useMemo(() => {
    const clusterMap = kgFilterOptions?.nodeClusterMap;
    const specificTypeMap = kgFilterOptions?.nodeSpecificTypeMap;
    const displayNameMap = kgFilterOptions?.nodeDisplayNameMap;
    if (draftNodes.length > 0 && adjacencyMap.size > 0) {
      const selectedIds = new Set(draftNodes.map((n) => n.value));
      const neighborIds = new Set();
      draftNodes.forEach((node) => {
        const neighbors = adjacencyMap.get(node.value);
        if (neighbors) {
          neighbors.forEach((id) => {
            if (!selectedIds.has(id)) neighborIds.add(id);
          });
        }
      });
      const neighborOptions = [];
      neighborIds.forEach((id) => {
        const node = uniqueServiceKeysMap.get(id);
        if (node) {
          // node.uniqueKey / node.label both hold the canonical unique key.
          neighborOptions.push(buildNodeOption(node.uniqueKey || node.label, node.value, clusterMap, specificTypeMap, displayNameMap));
        }
      });
      return [...neighborOptions, ...draftNodes];
    }

    // Default: full list from Stage-1 filter data.
    // Always include currently drafted nodes even if not returned by the filtered API response.
    const map = kgFilterOptions?.nodeIdMap || {};
    const options = Object.entries(map).map(([uniqueKey, id]) => buildNodeOption(uniqueKey, id, clusterMap, specificTypeMap, displayNameMap));
    const optionValues = new Set(Object.values(map));
    const selectedNotInMap = (draftNodes || []).filter((sel) => !optionValues.has(sel.value));
    return [...options, ...selectedNotInMap];
  }, [
    kgFilterOptions?.nodeIdMap,
    kgFilterOptions?.nodeClusterMap,
    kgFilterOptions?.nodeSpecificTypeMap,
    kgFilterOptions?.nodeDisplayNameMap,
    draftNodes,
    adjacencyMap,
    uniqueServiceKeysMap,
  ]);

  // Node type options merged with any currently drafted types not returned by the API.
  const mergedNodeTypeOptions = useMemo(() => {
    const options = kgFilterOptions?.nodeTypes || [];
    const optionValues = new Set(options.map((o) => o.value));
    const selectedNotInOptions = (draftNodeTypes || []).filter((sel) => !optionValues.has(sel.value));
    return [...options, ...selectedNotInOptions];
  }, [kgFilterOptions?.nodeTypes, draftNodeTypes]);

  // Filters passed to the label/attribute value dropdowns so the value list is
  // scoped to the user's currently-composed (draft) selections. The backend
  // strips the key being edited from its matching type, so we can safely send
  // both label and attribute chips here. Mirrors the chip parse in fetchGraph.
  // Node selection is intentionally NOT included: the value dropdown mirrors the
  // key dropdown (which ignores the Node picker), and a node selection scopes
  // values to seeds only — inconsistent with the seeds+neighbors the graph shows.
  const kgFilters = useMemo(() => {
    const labelArr = safeJSONParse(draftLabelFilters) || [];
    const attrArr = safeJSONParse(draftAttributeFilters) || [];
    const { nodeTypes, specificTypes } = splitNodeTypeSelection(
      (draftNodeTypes || []).map((e) => e.value),
      kgFilterOptions?.nodeTypeList,
      kgFilterOptions?.specificTypesByNodeType
    );
    return {
      accountIds: (draftAccountIds || []).map((e) => e.value),
      nodeTypes,
      specificTypes,
      labels: Array.isArray(labelArr) ? Object.fromEntries(labelArr.map((x) => [x.key, x.value])) : {},
      attributes: Array.isArray(attrArr) ? Object.fromEntries(attrArr.map((x) => [x.key, x.value])) : {},
    };
  }, [
    draftAccountIds,
    draftNodeTypes,
    draftLabelFilters,
    draftAttributeFilters,
    kgFilterOptions?.nodeTypeList,
    kgFilterOptions?.specificTypesByNodeType,
  ]);

  // Update refs for path computation in handleInfoClick
  useEffect(() => {
    pathComputationRef.current = {
      adjacencyMap,
      edgeTypeLookup,
      uniqueServiceKeysMap,
      selectedNodes,
    };
  }, [adjacencyMap, edgeTypeLookup, uniqueServiceKeysMap, selectedNodes]);

  // True when sidebar draft differs from the currently applied graph state.
  // Uses a Set for order-independent multi-select comparison (deselect+reselect same item
  // changes array index but not effective filter value).
  const hasChanges = useMemo(() => {
    const setsEqual = (a, b) => {
      if (a.length !== b.length) {
        return false;
      }
      const bVals = new Set(b.map((v) => v.value));
      return a.every((v) => bVals.has(v.value));
    };
    // Level only matters when nodes are selected (API ignores it otherwise)
    const levelChanged = draftNodes.length > 0 && draftLevel !== selectedLevel;
    return (
      !setsEqual(draftAccountIds, selectedAccountIds) ||
      !setsEqual(draftNodes, selectedNodes) ||
      !setsEqual(draftNodeTypes, selectedNodeTypes) ||
      levelChanged ||
      draftLabelFilters !== labelFilters ||
      draftAttributeFilters !== attributeFilters
    );
  }, [
    draftAccountIds,
    selectedAccountIds,
    draftNodes,
    selectedNodes,
    draftNodeTypes,
    selectedNodeTypes,
    draftLevel,
    selectedLevel,
    draftLabelFilters,
    labelFilters,
    draftAttributeFilters,
    attributeFilters,
  ]);

  const handleApply = useCallback(() => {
    // Nothing changed: Apply is only enabled to retry a failed load. Refetch the
    // applied filters — no history step, and no skip flag, since no applied
    // state changes to consume it.
    if (!hasChanges) {
      fetchGraph();
      return;
    }
    pushToHistory();
    // Fire the API call immediately with draft values — don't wait for the
    // React render cycle (unmounting a large ReactFlow graph is slow and
    // delays the useEffect that would otherwise trigger the fetch).
    skipNextGraphEffectRef.current = true;
    fetchGraph({
      accountIds: draftAccountIds,
      nodeIds: draftNodes,
      nodeTypes: draftNodeTypes,
      level: draftLevel,
      labelFiltersVal: draftLabelFilters,
      attributeFiltersVal: draftAttributeFilters,
    });
    setSelectedAccountIds(draftAccountIds);
    setSelectedNodes(draftNodes);
    setSelectedNodeTypes(draftNodeTypes);
    setSelectedLevel(draftLevel);
    setLabelFilters(draftLabelFilters);
    setAttributeFilters(draftAttributeFilters);
    setAppliedQueryItems(queryItems);
    setAppliedQueryItemsLabel(queryItemsLabel);
  }, [
    draftAccountIds,
    draftNodes,
    draftNodeTypes,
    draftLevel,
    draftLabelFilters,
    draftAttributeFilters,
    queryItems,
    queryItemsLabel,
    fetchGraph,
    pushToHistory,
    hasChanges,
  ]);

  const handleClear = useCallback(() => {
    pushToHistory();
    const appliedStateWillChange =
      selectedAccountIds.length > 0 ||
      selectedNodes.length > 0 ||
      selectedNodeTypes.length > 0 ||
      selectedLevel !== 1 ||
      !!labelFilters ||
      !!attributeFilters;

    setDraftAccountIds([]);
    setDraftNodes([]);
    setDraftNodeTypes([]);
    setDraftLevel(1);
    setDraftLabelFilters('');
    setDraftAttributeFilters('');
    setQueryItems([]);
    setQueryItemsLabel([]);
    setLabelFilterResetKey((k) => k + 1);
    setAttributeFilterResetKey((k) => k + 1);
    setAppliedQueryItems([]);
    setAppliedQueryItemsLabel([]);
    setSelectedAccountIds([]);
    setSelectedNodes([]);
    setSelectedNodeTypes([]);
    setSelectedLevel(1);
    setLabelFilters('');
    setAttributeFilters('');
    if (appliedStateWillChange) {
      skipNextGraphEffectRef.current = true;
      fetchGraph({ accountIds: [], nodeIds: [], nodeTypes: [], level: 1, labelFiltersVal: '', attributeFiltersVal: '' });
    }
  }, [selectedAccountIds, selectedNodes, selectedNodeTypes, selectedLevel, labelFilters, attributeFilters, fetchGraph, pushToHistory]);

  // Compute full breadcrumb path including intermediate nodes and edge types
  const fullBreadcrumbPath = useMemo(
    () => buildBreadcrumbPath(selectedNodes, adjacencyMap, uniqueServiceKeysMap, edgeTypeLookup),
    [selectedNodes, adjacencyMap, uniqueServiceKeysMap, edgeTypeLookup]
  );

  // Breadcrumb handlers - truncate to clicked node (for both user-selected and intermediate)
  const handleBreadcrumbNavigate = useCallback(
    (nodeId) => {
      const pathIndex = fullBreadcrumbPath.findIndex((n) => n.value === nodeId);

      if (pathIndex >= 0) {
        const newSelectedNodes = [];
        for (let i = 0; i <= pathIndex; i++) {
          const pathNode = fullBreadcrumbPath[i];
          if (pathNode.isUserSelected) {
            newSelectedNodes.push({ label: pathNode.label, value: pathNode.value });
          }
        }
        if (!fullBreadcrumbPath[pathIndex].isUserSelected) {
          const nodeData = uniqueServiceKeysMap.get(nodeId);
          if (nodeData) {
            newSelectedNodes.push(nodeData);
          }
        }
        // Sync both applied and draft state so sidebar stays consistent with graph navigation
        setSelectedNodes(newSelectedNodes);
        setDraftNodes(newSelectedNodes);
      }
    },
    [uniqueServiceKeysMap, fullBreadcrumbPath]
  );

  const handleBreadcrumbRemove = useCallback((nodeId) => {
    setSelectedNodes((prev) => prev.filter((n) => n.value !== nodeId));
    setDraftNodes((prev) => prev.filter((n) => n.value !== nodeId));
  }, []);

  // Handle node click with truncate-if-exists behavior
  // Graph node clicks are immediate navigation — sync both applied and draft state
  const handleNodeClick = useCallback(
    (nodeId) => {
      const nodeOption = uniqueServiceKeysMap.get(nodeId);
      if (!nodeOption) return;

      pushToHistory();

      // Clear other filters so all neighbors of selected nodes are visible
      setSelectedAccountIds([]);
      setDraftAccountIds([]);
      setSelectedNodeTypes([]);
      setDraftNodeTypes([]);
      setLabelFilters('');
      setDraftLabelFilters('');
      setAttributeFilters('');
      setDraftAttributeFilters('');
      setQueryItems([]);
      setQueryItemsLabel([]);
      setLabelFilterResetKey((k) => k + 1);
      setAttributeFilterResetKey((k) => k + 1);
      setAppliedQueryItems([]);
      setAppliedQueryItemsLabel([]);

      const existingIndex = fullBreadcrumbPath.findIndex((n) => n.value === nodeId);

      if (existingIndex >= 0) {
        const newSelectedNodes = [];
        for (let i = 0; i <= existingIndex; i++) {
          const pathNode = fullBreadcrumbPath[i];
          if (pathNode.isUserSelected) {
            newSelectedNodes.push({ label: pathNode.label, value: pathNode.value });
          }
        }
        if (!fullBreadcrumbPath[existingIndex].isUserSelected) {
          newSelectedNodes.push(nodeOption);
        }
        setSelectedNodes(newSelectedNodes);
        setDraftNodes(newSelectedNodes);
      } else {
        setSelectedNodes((prev) => {
          if (prev.some((item) => item.value === nodeId)) return prev;
          return [...prev, nodeOption];
        });
        setDraftNodes((prev) => {
          if (prev.some((item) => item.value === nodeId)) return prev;
          return [...prev, nodeOption];
        });
      }
    },
    [
      uniqueServiceKeysMap,
      fullBreadcrumbPath,
      pushToHistory,
      setSelectedAccountIds,
      setDraftAccountIds,
      setSelectedNodeTypes,
      setDraftNodeTypes,
      setLabelFilters,
      setDraftLabelFilters,
      setAttributeFilters,
      setDraftAttributeFilters,
      setQueryItems,
      setQueryItemsLabel,
    ]
  );

  const handleNodeClickWrapper = useCallback(
    (_, n) => {
      const nodeId = n.id;
      if (pinnedNodeId === nodeId) {
        // Clicking the already-pinned node clears the pin
        clearPinHighlight();
        setPinnedNodeId(null);
      } else {
        // Pin the clicked node and run existing breadcrumb/filter logic
        setPinnedNodeId(nodeId);
        handleNodeClick(nodeId);
      }
    },
    [handleNodeClick, pinnedNodeId, clearPinHighlight, applyPinHighlight]
  );

  const handlePaneClick = useCallback(() => {
    clearPinHighlight();
    setPinnedNodeId(null);
  }, [clearPinHighlight]);

  const currentTenantId = getCurrentTenant()?.id;
  const accountOptions = useMemo(
    () => buildAccountOptions(accounts, kgFilterOptions?.accountIds, kgFilterOptions?.accountSources, currentTenantId),
    [accounts, kgFilterOptions?.accountIds, kgFilterOptions?.accountSources, currentTenantId]
  );

  return (
    <>
      <Modal
        width='lg'
        open={Object.keys(selectedNodeDetails).length > 0}
        handleClose={() => setSelectedNodeDetails(EMPTY_SELECTED_DETAILS)}
        title={`Node Details: ${selectedNodeDetails?.properties?.name || selectedNodeDetails?.unique_key || selectedNodeDetails?.name || ''}`}
        contentStyles={{ padding: 0, height: ds.space.mul(0, 300) }}
        disableEnforceFocus
      >
        {isNodeDetailsLoading ? (
          <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', height: '100%' }}>
            <CircularProgress size={40} />
          </Box>
        ) : (
          <NodeDetails node={selectedNodeDetails} onRoleChange={handleRoleChange} />
        )}
      </Modal>

      <Modal
        width='md'
        open={!!selectedEdgeDetails}
        handleClose={() => setSelectedEdgeDetails(null)}
        title='Edge Details'
        contentStyles={{ padding: 'var(--ds-space-4)' }}
      >
        {isEdgeDetailsLoading ? (
          <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', height: ds.space.mul(0, 75) }}>
            <CircularProgress size={40} />
          </Box>
        ) : (
          <EdgeDetails edge={selectedEdgeDetails} detailsUnavailable={edgeDetailsUnavailable} />
        )}
      </Modal>

      <Box
        display='grid'
        gridTemplateColumns={`${isFilterCollapsed ? ds.space.mul(0, 20) : ds.space.mul(0, 185)} 1fr`}
        gap='var(--ds-space-2)'
        sx={{ height, boxSizing: 'border-box', overflow: 'hidden', padding: 'var(--ds-space-2) 0px', isolation: 'isolate' }}
      >
        {/* Collapsed rail — a slim strip with an expand control so the canvas can be broadened */}
        {isFilterCollapsed && (
          <Card
            elevation={cardElevation}
            sx={{
              p: 'var(--ds-space-2)',
              display: 'flex',
              flexDirection: 'column',
              alignItems: 'center',
              gap: 'var(--ds-space-2)',
            }}
          >
            <Tooltip title='Show filters'>
              <Button
                data-testid='kg-expand-filters-btn'
                tone='ghost'
                size='sm'
                composition='icon-only'
                aria-label='Show filters'
                icon={<ChevronRightIcon sx={{ width: '18px' }} />}
                onClick={() => setIsFilterCollapsed(false)}
              />
            </Tooltip>
            <FilterListIcon sx={{ width: '18px', color: 'var(--ds-gray-400)' }} />
            <Typography
              sx={{
                fontSize: 'var(--ds-text-caption)',
                fontFamily: ds.font.display,
                color: 'var(--ds-gray-500)',
                writingMode: 'vertical-rl',
                transform: 'rotate(180deg)',
                letterSpacing: '0.04em',
              }}
            >
              Filters
            </Typography>
          </Card>
        )}

        {/* Left Sidebar - Filters */}
        {!isFilterCollapsed && (
          <Card
            id='kg-filter-panel'
            elevation={cardElevation}
            sx={{
              p: 'var(--ds-space-4)',
              display: 'flex',
              flexDirection: 'column',
              gap: 'var(--ds-space-4)',
              overflowY: 'auto',
              minHeight: 0,
            }}
          >
            <Box
              sx={{
                padding: '0px var(--ds-space-1)',
                display: 'flex',
                flexDirection: 'column',
              }}
            >
              <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 'var(--ds-space-1)' }}>
                <Typography variant='subtitle1' sx={{ fontSize: 'var(--ds-text-title)', fontFamily: ds.font.display, color: ds.gray[700] }}>
                  Filters
                </Typography>
                <Tooltip title='Hide filters'>
                  <Button
                    data-testid='kg-collapse-filters-btn'
                    tone='ghost'
                    size='sm'
                    composition='icon-only'
                    aria-label='Hide filters'
                    icon={<ChevronLeftIcon sx={{ width: '18px' }} />}
                    onClick={() => setIsFilterCollapsed(true)}
                  />
                </Tooltip>
              </Box>

              {kgFilterOptions?.lastSyncTime && (
                <Datetime
                  value={kgFilterOptions.lastSyncTime}
                  prefix='Last synced: '
                  sxPrefix={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-400)', fontFamily: ds.font.display, mr: 'var(--ds-space-1)' }}
                  sxPrefixSecondary={false}
                  sx={{
                    fontSize: 'var(--ds-text-caption)',
                    fontWeight: 'var(--ds-font-weight-semibold)',
                    color: 'var(--ds-gray-500)',
                    fontFamily: ds.font.display,
                  }}
                  sxSuffix={{
                    fontSize: 'var(--ds-text-caption)',
                    fontWeight: 'var(--ds-font-weight-semibold)',
                    color: 'var(--ds-gray-500)',
                    fontFamily: ds.font.display,
                  }}
                  sxSecondary={false}
                  sxSuffixSecondary={false}
                />
              )}
            </Box>

            <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)' }}>
              <FilterWithInfo
                info={
                  <InfoTip title='Account'>
                    Scope the graph to specific accounts: AWS, GCP, Azure and Kubernetes accounts, and GitHub, GitLab and PagerDuty integrations.
                    Users, groups and nodes declared outside any account are under {TENANT_ACCOUNT_LABEL}. Only nodes owned by the selected account(s)
                    are shown. Leave empty to include every account.
                  </InfoTip>
                }
              >
                <FilterDropdown
                  id='kg-filter-account'
                  label='Account'
                  options={accountOptions}
                  value={draftAccountIds}
                  onSelect={(e) => setDraftAccountIds(e.target.value)}
                  multiple
                  grouped
                  groupIcon={renderAccountGroupIcon}
                  width='100%'
                />
              </FilterWithInfo>
              <FilterWithInfo
                info={
                  <InfoTip title='Node Type'>
                    Restrict the graph to specific resource kinds — e.g. Workload, Service, EC2 Instance, Route Table, VPC. Expand a type to pick
                    specific sub-types (e.g. only EC2 Instance within Cloud Resource). Select one or more, and combine with Account to focus on a
                    slice of your infrastructure.
                  </InfoTip>
                }
              >
                <FilterDropdown
                  id='kg-filter-node-type'
                  label='Node Type'
                  options={mergedNodeTypeOptions}
                  value={draftNodeTypes}
                  onSelect={(e) => setDraftNodeTypes(e.target.value)}
                  multiple
                  grouped
                  isOptionsLoading={isFilterLoading || isFilterOptionsRefreshing}
                  width='100%'
                />
              </FilterWithInfo>
              <FilterWithInfo
                info={
                  <InfoTip title='Node'>
                    Center the graph on one or more specific nodes. Selecting a node clears the other filters and expands outward from it by the
                    chosen Level.
                    <Box
                      component='ul'
                      sx={{ m: 'var(--ds-space-2) 0 0', pl: 'var(--ds-space-4)', display: 'flex', flexDirection: 'column', gap: ds.space[0] }}
                    >
                      <li>
                        <b>Leading icon</b> — the source it came from (AWS / GCP / Azure / K8s / GitHub / …)
                      </li>
                      <li>
                        <b>Left blue badge</b> — the node&apos;s type (e.g. Route Table, Config Map)
                      </li>
                      <li>
                        <b>Middle</b> — the node&apos;s name
                      </li>
                      <li>
                        <b>Right grey chip</b> — its location: cluster · namespace for Kubernetes, region · VPC for cloud
                      </li>
                    </Box>
                    <Box sx={{ mt: 'var(--ds-space-2)' }}>Type-ahead matches name, cluster, namespace, region and type.</Box>
                  </InfoTip>
                }
              >
                <FilterDropdown
                  id='kg-filter-node'
                  label='Node'
                  options={filterNodeOptions}
                  value={draftNodes}
                  onSelect={(e) => {
                    setDraftNodes(e.target.value);
                    if (e.target.value.length > 0) {
                      setDraftAccountIds([]);
                      setDraftNodeTypes([]);
                      setDraftLabelFilters('');
                      setDraftAttributeFilters('');
                      setQueryItems([]);
                      setQueryItemsLabel([]);
                      setLabelFilterResetKey((k) => k + 1);
                      setAttributeFilterResetKey((k) => k + 1);
                    }
                  }}
                  multiple
                  isOptionsLoading={isFilterLoading || isFilterOptionsRefreshing}
                  width='100%'
                  // Rows pack a left type badge + name + right location/vpc chip;
                  // the narrow sidebar trigger width crushes the name to a few
                  // chars. Widen the menu (it left-anchors and extends over the
                  // canvas) so same-named nodes stay distinguishable by the tail
                  // of their name — mirrors KgNodePicker.
                  popoverWidth='640px'
                />
              </FilterWithInfo>
              <FilterWithInfo
                info={
                  <InfoTip title='Level'>
                    Traversal depth — how many relationship hops to expand out from the matched nodes. Level 1 shows only direct neighbours; higher
                    levels reveal more of the graph but make it denser.
                  </InfoTip>
                }
              >
                <FilterDropdown
                  id='kg-filter-level'
                  label='Level'
                  options={levelOptions}
                  value={draftLevel}
                  onSelect={(e) => setDraftLevel(Number(e.target.value))}
                  width='100%'
                />
              </FilterWithInfo>
            </Box>

            {/* Divider separating the node-scoping dropdowns above from the
                property (label / attribute) filters below. */}
            <Box sx={{ borderTop: '1px solid var(--ds-gray-200)', my: 'var(--ds-space-1)' }} />

            {/* id anchors the guided tour's label/attribute step; LogQueryBuilderAutocomplete
                takes no id of its own, so the pair is spotlit via this wrapper. */}
            <Box id='kg-filter-label-attribute' sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)' }}>
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
                <KgFilterSectionHeader
                  heading='Label'
                  count={queryItemsLabel?.length ?? 0}
                  onClear={() => {
                    setQueryItemsLabel([]);
                    setDraftLabelFilters('');
                    setLabelFilterResetKey((k) => k + 1);
                  }}
                  info={<PropertyFilterHelp heading='Label' />}
                />
                <LogQueryBuilderAutocomplete
                  key={labelFilterResetKey}
                  logProvider='knowledge_graph'
                  accountId={''}
                  onQueryChange={(e) => setDraftLabelFilters(e?.query ?? '')}
                  queryItems={queryItemsLabel}
                  onQueryItemsChange={setQueryItemsLabel}
                  getLabelsFromProps={kgFilterOptions.labelMap}
                  allowMultipleQueries={false}
                  height='auto'
                  width='100%'
                  kgFilters={kgFilters}
                />
              </Box>
              <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
                <KgFilterSectionHeader
                  heading='Attribute'
                  count={queryItems?.length ?? 0}
                  onClear={() => {
                    setQueryItems([]);
                    setDraftAttributeFilters('');
                    setAttributeFilterResetKey((k) => k + 1);
                  }}
                  info={<PropertyFilterHelp heading='Attribute' />}
                />
                <LogQueryBuilderAutocomplete
                  key={attributeFilterResetKey}
                  logProvider='knowledge_graph'
                  accountId={''}
                  onQueryChange={(e) => setDraftAttributeFilters(e?.query ?? '')}
                  queryItems={queryItems}
                  onQueryItemsChange={setQueryItems}
                  getLabelsFromProps={kgFilterOptions.attributeMap}
                  allowMultipleQueries={false}
                  heading={'Attribute'}
                  height='auto'
                  width='100%'
                  kgFilters={kgFilters}
                />
              </Box>
            </Box>

            <Box sx={{ display: 'flex', gap: 'var(--ds-space-2)', pt: 'var(--ds-space-1)' }}>
              <Button
                data-testid='kg-apply-filters-btn'
                tone='primary'
                size='sm'
                onClick={handleApply}
                disabled={!hasChanges && !graphLoadError}
                fullWidth
              >
                Apply Filters
              </Button>
              <Button data-testid='kg-clear-filters-btn' tone='secondary' size='sm' onClick={handleClear} fullWidth>
                Clear All
              </Button>
            </Box>
          </Card>
        )}

        {/* Right Side - Graph */}
        <Box
          sx={{
            bgcolor: 'var(--ds-background-100)',
            borderRadius: 'var(--ds-radius-xl)',
            boxShadow: '0px 4px 4px 0px var(--ds-gray-alpha-200)',
            border: '1px solid var(--ds-gray-200)',
            position: 'relative',
            height: '97%',
            padding: 'var(--ds-space-2)',
            display: 'flex',
            flexDirection: 'column',
          }}
        >
          {(filterHistory.length > 0 || filterFuture.length > 0 || selectedNodes.length > 0) && (
            <Box
              data-testid='kg-path-row'
              sx={{
                display: 'flex',
                alignItems: 'center',
                gap: ds.space[2],
                mb: ds.space[2],
                // The toolbar sits ds.space[3] in from the card edge; the card's own
                // ds.space[2] padding already covers the rest, so this leaves a ds.space[2] gap.
                pr: toolbarWidth ? `calc(${toolbarWidth}px + ${ds.space[3]})` : undefined,
              }}
            >
              {filterHistory.length > 0 && (
                <Button data-testid='kg-back-btn' tone='secondary' size='sm' icon={<ArrowBackIcon sx={{ width: '14px' }} />} onClick={handleBack}>
                  Back
                </Button>
              )}
              {filterFuture.length > 0 && (
                <Button
                  data-testid='kg-forward-btn'
                  tone='secondary'
                  size='sm'
                  icon={<ArrowForwardIcon sx={{ width: '14px' }} />}
                  iconPlacement='end'
                  onClick={handleForward}
                >
                  Forward
                </Button>
              )}
              {selectedNodes.length > 0 && (
                <NodeBreadcrumbs fullPath={fullBreadcrumbPath} onNavigateToNode={handleBreadcrumbNavigate} onRemoveNode={handleBreadcrumbRemove} />
              )}
            </Box>
          )}

          {/* Top-right toolbar: search + relationships */}
          <Box
            ref={toolbarRef}
            sx={{ position: 'absolute', top: ds.space[3], right: ds.space[3], zIndex: 200, display: 'flex', alignItems: 'center', gap: ds.space[2] }}
          >
            {/* Node search spotlight */}
            <FilterDropdown
              key={searchResetKey}
              id='kg-node-search'
              label='Search nodes…'
              options={searchSuggestions}
              width={ds.space.mul(0, 110)}
              popoverWidth={ds.space.mul(0, 210)}
              popoverAlign='center'
              size='sm'
              searchValue={nodeSearchQuery}
              onSearchChange={(q) => {
                setNodeSearchQuery(q);
                clearTimeout(nodeSearchDebounceRef.current);
                nodeSearchDebounceRef.current = setTimeout(() => handleNodeSearch(q), 200);
              }}
              onSelect={(event) => {
                const val = event.target.value;
                if (!val) {
                  handleNodeSearch('');
                  if (focusedNodeId) exitFocusMode();
                  return;
                }
                if (typeof val === 'object' && val.id) {
                  clearTimeout(nodeSearchDebounceRef.current);
                  enterFocusMode(val.id);
                  return;
                }
                const str = typeof val === 'string' ? val : val?.label || '';
                clearTimeout(nodeSearchDebounceRef.current);
                handleNodeSearch(str);
              }}
            />

            {/* Relationships legend */}
            <Tooltip
              title={<ServiceMapLegends mode='knowledge_graph' />}
              placement='bottom-end'
              tooltipStyle={{ maxWidth: ds.space.mul(0, 200), padding: 'var(--ds-space-4)' }}
            >
              <span>
                <Button id='relationship-types-btn' tone='secondary' size='sm' icon={<AccountTreeOutlinedIcon sx={{ width: '16px' }} />}>
                  Relationships
                </Button>
              </span>
            </Tooltip>

            <Tooltip title={downloadDisabledReason} placement='bottom-end'>
              <span>
                <DropdownMenu
                  align='end'
                  size='sm'
                  items={[
                    {
                      id: 'kg-download-csv',
                      label: 'CSV',
                      // Over the render limit nothing is drawn, so there is no "on screen":
                      // export the whole response the filters returned instead.
                      description: isGraphRendered
                        ? 'Relationships on screen'
                        : `All ${initialNodes.length.toLocaleString()} nodes matching your filters`,
                      onSelect: () =>
                        isGraphRendered ? downloadRelationshipsCsv(getNodes(), getEdges()) : downloadRelationshipsCsv(initialNodes, initialEdges),
                    },
                    {
                      id: 'kg-download-image',
                      label: 'Image (PNG)',
                      ...(!isGraphRendered
                        ? { description: 'Graph too large to draw — use CSV', disabled: true }
                        : nodes.filter((n) => !n.hidden).length > IMAGE_MAX_NODES
                        ? { description: `Up to ${IMAGE_MAX_NODES} nodes — filter further, or use CSV`, disabled: true }
                        : { description: 'Graph on screen' }),
                      onSelect: () => setIsExportingImage(true),
                    },
                  ]}
                  trigger={
                    <Button
                      id='kg-download-btn'
                      tone='secondary'
                      size='sm'
                      icon={<FileDownloadOutlinedIcon sx={{ width: '16px' }} />}
                      disabled={!!downloadDisabledReason}
                      loading={isExportingImage}
                    >
                      Download
                    </Button>
                  }
                />
              </span>
            </Tooltip>

            {isTenantAdmin() && (
              <Button
                id='kg-settings-btn'
                tone='secondary'
                size='sm'
                icon={<SettingsOutlinedIcon sx={{ width: '16px' }} />}
                onClick={() => setSettingsOpen(true)}
              >
                Settings
              </Button>
            )}
          </Box>

          {settingsOpen && (
            <KGSettings
              open={settingsOpen}
              onClose={() => setSettingsOpen(false)}
              onSaved={() => {
                setSettingsOpen(false);
                fetchGraph();
              }}
            />
          )}

          <Box id='kg-canvas' ref={graphWrapperRef} sx={{ flex: 1, position: 'relative' }}>
            {/* Focus mode banner */}
            {focusedNodeId && (
              <Box
                data-testid='kg-focus-banner'
                sx={{
                  position: 'absolute',
                  top: ds.space.mul(0, 5),
                  left: '50%',
                  transform: 'translateX(-50%)',
                  zIndex: 100,
                  bgcolor: 'var(--ds-blue-700)',
                  color: 'var(--ds-background-100)',
                  borderRadius: 'var(--ds-radius-pill)',
                  px: ds.space[3],
                  py: ds.space[1],
                  display: 'flex',
                  alignItems: 'center',
                  gap: ds.space.mul(0, 3),
                  boxShadow: `0 ${ds.space[0]} ${ds.space[2]} rgba(0,0,0,0.2)`,
                  cursor: 'default',
                  userSelect: 'none',
                }}
              >
                <FilterCenterFocusIcon sx={{ fontSize: ds.text.bodyLg }} />
                <Typography
                  variant='caption'
                  sx={{ color: 'var(--ds-background-100)', fontWeight: 'var(--ds-font-weight-medium)', fontSize: 'var(--ds-text-small)' }}
                >
                  Focus: {nodeDataMapRef.current.get(focusedNodeId)?.name || focusedNodeId}
                </Typography>
                <CloseIcon
                  data-testid='kg-focus-exit'
                  sx={{ fontSize: ds.text.bodyLg, cursor: 'pointer', ml: ds.space[0], opacity: 0.85, '&:hover': { opacity: 1 } }}
                  onClick={exitFocusMode}
                />
              </Box>
            )}
            {isGraphLoading ? (
              <Loader style={{ position: 'static', width: '100%', height: '100%' }} />
            ) : graphLoadError ? (
              <Box
                data-testid='kg-load-error'
                display='flex'
                flexDirection='column'
                alignItems='center'
                justifyContent='center'
                height='100%'
                width='100%'
                p={ds.space[6]}
              >
                <Box
                  sx={{
                    maxWidth: ds.space.mul(0, 240),
                    width: '100%',
                    textAlign: 'center',
                    display: 'flex',
                    flexDirection: 'column',
                    alignItems: 'center',
                    gap: 'var(--ds-space-5)',
                  }}
                >
                  <Box
                    sx={{
                      width: ds.space.mul(0, 32),
                      height: ds.space.mul(0, 32),
                      borderRadius: 'var(--ds-radius-pill)',
                      background: 'linear-gradient(135deg, var(--ds-red-100) 0%, var(--ds-red-200) 100%)',
                      display: 'flex',
                      alignItems: 'center',
                      justifyContent: 'center',
                    }}
                  >
                    <ErrorOutlineRoundedIcon sx={{ fontSize: 32, color: 'var(--ds-red-500)' }} />
                  </Box>

                  <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-heading)',
                        fontWeight: 'var(--ds-font-weight-semibold)',
                        fontFamily: ds.font.display,
                        color: ds.gray[700],
                      }}
                    >
                      The knowledge graph could not be loaded
                    </Typography>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-body)',
                        fontWeight: 'var(--ds-font-weight-regular)',
                        color: ds.gray[600],
                        lineHeight: 1.6,
                      }}
                    >
                      The request failed, so this is not an empty result. Try again with the same filters.
                    </Typography>
                  </Box>
                  <Button data-testid='kg-load-error-retry-btn' tone='secondary' size='sm' onClick={() => fetchGraph()}>
                    Retry
                  </Button>
                </Box>
              </Box>
            ) : isLimitExceeded ? (
              <Box display='flex' flexDirection='column' alignItems='center' justifyContent='center' height='100%' width='100%' p={ds.space[6]}>
                <Box
                  sx={{
                    maxWidth: ds.space.mul(0, 240),
                    width: '100%',
                    textAlign: 'center',
                    display: 'flex',
                    flexDirection: 'column',
                    alignItems: 'center',
                    gap: 'var(--ds-space-5)',
                  }}
                >
                  {/* Icon */}
                  <Box
                    sx={{
                      width: ds.space.mul(0, 32),
                      height: ds.space.mul(0, 32),
                      borderRadius: 'var(--ds-radius-pill)',
                      background: 'linear-gradient(135deg, var(--ds-amber-100) 0%, var(--ds-amber-200) 100%)',
                      display: 'flex',
                      alignItems: 'center',
                      justifyContent: 'center',
                    }}
                  >
                    <WarningAmberRoundedIcon sx={{ fontSize: 32, color: 'var(--ds-amber-500)' }} />
                  </Box>

                  {/* Title & Description */}
                  <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-heading)',
                        fontWeight: 'var(--ds-font-weight-semibold)',
                        fontFamily: ds.font.display,
                        color: ds.gray[700],
                      }}
                    >
                      Graph Too Large to Render
                    </Typography>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-body)',
                        fontWeight: 'var(--ds-font-weight-regular)',
                        color: ds.gray[600],
                        lineHeight: 1.6,
                      }}
                    >
                      The current selection contains{' '}
                      <Typography
                        component='span'
                        sx={{ fontWeight: 'var(--ds-font-weight-semibold)', color: ds.gray[700], fontSize: 'var(--ds-text-body)' }}
                      >
                        {serverNodeLimit
                          ? `more than ${serverNodeLimit.toLocaleString()}`
                          : (hasUserFilters ? rawData.nodes.length : kgNodeCount).toLocaleString()}{' '}
                        nodes
                      </Typography>
                      , <br />
                      {serverNodeLimit ? 'too many to load.' : `which exceeds the limit of ${MAX_NODE_LIMIT.toLocaleString()}.`}
                    </Typography>
                    {/* Hint */}
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-body)',
                        fontWeight: 'var(--ds-font-weight-regular)',
                        color: ds.gray[600],
                        lineHeight: 1.5,
                      }}
                    >
                      <strong>Use the filters</strong> on the left to narrow down the graph.
                    </Typography>
                  </Box>
                </Box>
              </Box>
            ) : isTenantEmpty ? (
              <Box
                data-testid='kg-empty-populating'
                display='flex'
                flexDirection='column'
                alignItems='center'
                justifyContent='center'
                height='100%'
                width='100%'
                p={ds.space[6]}
              >
                <Box
                  sx={{
                    maxWidth: ds.space.mul(0, 240),
                    width: '100%',
                    textAlign: 'center',
                    display: 'flex',
                    flexDirection: 'column',
                    alignItems: 'center',
                    gap: 'var(--ds-space-5)',
                  }}
                >
                  <Box
                    sx={{
                      width: ds.space.mul(0, 32),
                      height: ds.space.mul(0, 32),
                      borderRadius: 'var(--ds-radius-pill)',
                      background: 'linear-gradient(135deg, var(--ds-blue-100) 0%, var(--ds-blue-200) 100%)',
                      display: 'flex',
                      alignItems: 'center',
                      justifyContent: 'center',
                      '@keyframes kgEmptyPulse': {
                        '0%, 100%': { transform: 'scale(1)', opacity: 1 },
                        '50%': { transform: 'scale(1.06)', opacity: 0.85 },
                      },
                      animation: 'kgEmptyPulse 2.4s ease-in-out infinite',
                    }}
                  >
                    <AutoAwesomeRoundedIcon sx={{ fontSize: 32, color: 'var(--ds-blue-500)' }} />
                  </Box>

                  <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-heading)',
                        fontWeight: 'var(--ds-font-weight-semibold)',
                        fontFamily: ds.font.display,
                        color: ds.gray[700],
                      }}
                    >
                      Building your Knowledge Graph
                    </Typography>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-body)',
                        fontWeight: 'var(--ds-font-weight-regular)',
                        color: ds.gray[600],
                        lineHeight: 1.6,
                      }}
                    >
                      We&apos;re discovering services, dependencies and infrastructure across your environment. This usually takes a few minutes after
                      your first connection.
                    </Typography>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-body)',
                        fontWeight: 'var(--ds-font-weight-regular)',
                        color: ds.gray[600],
                        lineHeight: 1.6,
                      }}
                    >
                      Check back shortly — the graph will appear here automatically once data starts flowing in.
                    </Typography>
                  </Box>
                </Box>
              </Box>
            ) : isFilteredEmpty ? (
              <Box
                data-testid='kg-empty-filtered'
                display='flex'
                flexDirection='column'
                alignItems='center'
                justifyContent='center'
                height='100%'
                width='100%'
                p={ds.space[6]}
              >
                <Box
                  sx={{
                    maxWidth: ds.space.mul(0, 240),
                    width: '100%',
                    textAlign: 'center',
                    display: 'flex',
                    flexDirection: 'column',
                    alignItems: 'center',
                    gap: 'var(--ds-space-5)',
                  }}
                >
                  <Box
                    sx={{
                      width: ds.space.mul(0, 32),
                      height: ds.space.mul(0, 32),
                      borderRadius: 'var(--ds-radius-pill)',
                      background: 'linear-gradient(135deg, var(--ds-gray-100) 0%, var(--ds-gray-200) 100%)',
                      display: 'flex',
                      alignItems: 'center',
                      justifyContent: 'center',
                    }}
                  >
                    <SearchOffRoundedIcon sx={{ fontSize: 32, color: 'var(--ds-gray-500)' }} />
                  </Box>

                  <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-2)' }}>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-heading)',
                        fontWeight: 'var(--ds-font-weight-semibold)',
                        fontFamily: ds.font.display,
                        color: ds.gray[700],
                      }}
                    >
                      No nodes match your filters
                    </Typography>
                    <Typography
                      sx={{
                        fontSize: 'var(--ds-text-body)',
                        fontWeight: 'var(--ds-font-weight-regular)',
                        color: ds.gray[600],
                        lineHeight: 1.6,
                      }}
                    >
                      Try a broader level, a different node, or clearing filters entirely.
                    </Typography>
                  </Box>
                  <Button data-testid='kg-empty-filtered-clear-btn' tone='secondary' size='sm' onClick={handleClear}>
                    Clear Filters
                  </Button>
                </Box>
              </Box>
            ) : (
              <>
                <ReactFlow
                  nodes={nodes}
                  edges={edges}
                  onNodesChange={onNodesChange}
                  onEdgesChange={onEdgesChange}
                  onNodeClick={handleNodeClickWrapper}
                  onEdgeClick={handleEdgeClick}
                  onEdgeMouseEnter={handleEdgeMouseEnter}
                  onEdgeMouseLeave={handleEdgeMouseLeave}
                  onPaneClick={handlePaneClick}
                  onlyRenderVisibleElements={!isExportingImage}
                  nodeTypes={STABLE_NODE_TYPES}
                  onNodeMouseEnter={isExportingImage ? undefined : handleNodeMouseEnter}
                  onNodeMouseLeave={handleNodeMouseLeave}
                  fitView
                  fitViewOptions={{ minZoom: FIT_VIEW_MIN_ZOOM }}
                  minZoom={0.1}
                  maxZoom={2}
                  proOptions={REACT_FLOW_PRO_OPTIONS}
                  nodesDraggable={true}
                  nodesConnectable={false}
                  elementsSelectable={true}
                >
                  <Background
                    id='background-1'
                    gap={30}
                    color={ds.background[200]}
                    variant={nodes.length > 500 ? BackgroundVariant.Dots : BackgroundVariant.Lines}
                    size={1}
                  />
                  <Controls position='top-left' />
                  {(rawData?.nodes?.length || 0) <= 1000 && <MiniMap nodeStrokeWidth={0} nodeBorderRadius={0} />}
                </ReactFlow>
                <div
                  ref={edgeTooltipRef}
                  className='kg-edge-tooltip'
                  style={{
                    position: 'fixed',
                    display: 'none',
                    pointerEvents: 'none',
                    background: 'rgba(50, 50, 50, 0.9)',
                    color: 'var(--ds-background-100)',
                    padding: 'var(--ds-space-1) var(--ds-space-2)',
                    borderRadius: 'var(--ds-radius-sm)',
                    fontSize: 'var(--ds-text-small)',
                    zIndex: 1000,
                    whiteSpace: 'nowrap',
                  }}
                />
              </>
            )}
          </Box>
        </Box>
      </Box>
    </>
  );
};

export default function KnowledgeGraphServiceMapWrapper({ cardElevation = 'raised', height = 'calc(100vh - 132px)' }) {
  return (
    <ReactFlowProvider>
      <ServiceMapContent cardElevation={cardElevation} height={height} />
    </ReactFlowProvider>
  );
}

KnowledgeGraphServiceMapWrapper.propTypes = {
  // Card elevation for the filter panel: 'flat' when mounted inside a modal (b-Cortex),
  // where a raised shadow would stack on the modal surface; 'raised' on a page (Troubleshoot).
  cardElevation: PropTypes.oneOf(['raised', 'flat']),
  // Outer (border-box) height of the filters + canvas grid. The default sizes it
  // to the viewport for the Troubleshoot page — the same box as the old
  // content-box calc(100vh - 148px) plus its 2 × 8px vertical padding. A host
  // with its own bounded box (the b-Cortex modal) passes '100%' so the canvas
  // fills that box instead of running past it (#41509).
  height: PropTypes.string,
};
