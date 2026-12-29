import React from 'react';
import PropTypes from 'prop-types';
import apiAskNudgebee from '@api1/ask-nudgebee';
import OwnerTypeBadge from './common/OwnerTypeBadge';
import apiKnowledgeBase, { KB_AGENT_WILDCARD } from '@api1/knowledge-base';
import ListingLayout from '@ui/ListingLayout';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import DownloadButton from '@shared/buttons/DownloadButton';
import RefreshButton from '@shared/buttons/RefreshButton';
import { Button } from '@ui/Button';
import { Banner } from '@ui/Banner';
import CustomTable from '@shared/tables/CustomTable';
import { Label } from '@ui/Label';
import { Modal } from '@ui/Modal';
import CreateAgentNew from './CreateAgentNew';
import { AgentKnowledgeList, alwaysLoadDisabledReason, useAgentKnowledgePriorities } from './AgentKnowledgePriorities';
import CreateAgentExtension from './CreateAgentExtension';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import Text from '@shared/format/Text';
import { ds } from 'src/utils/colors';
import { toast as snackbar } from '@ui/Toast';
import { hasWriteAccess, isTenantAdmin } from '@lib/auth';
import { useTenantBranding } from '@hooks/useTenantBranding';
import { Avatar, Box, Typography } from '@mui/material';
import PeopleOutlineIcon from '@mui/icons-material/PeopleOutline';
import KnowledgeBaseSharingModal from '@components/llm/KnowledgeBaseSharingModal';
import OrgAccountSwitch from '@components/llm/OrgAccountSwitch';
import { getScopeOptions, isOrgItem, ORG_SCOPE_DESCRIPTIONS } from '@components/llm/OrgScopeField';
import { PlusIcon, EditIcon, DeleteIconRed as deleteIcon, DataBaseDark, PlusIconSecondary, infoIcon } from '@assets';
import { getIcon } from '@components/llm/common/AgentIcon';
import SafeIcon from '@shared/icons/SafeIcon';
import { HybridScopeChips } from '@components/llm/ScopeChip';
import Tooltip from '@ui/Tooltip';
import { getAgentUsageGuidance } from '@components/llm/common/agentUsageGuidance';
import { parseHttpResponseBodyMessage } from 'src/utils/common';

export { alwaysLoadDisabledReason };

// "Usage" column cell — hover surface for the static when-to-use guidance in
// agentUsageGuidance.ts. Agents with no catalog entry (and every user-created
// agent) render an em dash instead of the icon, so the column never claims
// guidance it does not have.
const USAGE_COLUMN_INFO = 'Hover the info icon on a row to see when to use that agent, an example question, why it helps, and its advantages';

const AgentUsageCell = ({ agentName }) => {
  const guidance = getAgentUsageGuidance(agentName);

  if (!guidance) {
    return <Typography sx={{ fontSize: ds.text.small, color: ds.gray[500] }}>—</Typography>;
  }

  const section = (heading, body) => (
    <Box sx={{ mb: ds.space[2] }}>
      <Typography
        sx={{
          fontSize: ds.text.caption,
          fontWeight: ds.weight.semibold,
          color: ds.gray[500],
          textTransform: 'uppercase',
          letterSpacing: '0.5px',
        }}
      >
        {heading}
      </Typography>
      <Box sx={{ fontSize: ds.text.small, color: ds.gray[700], lineHeight: 1.5 }}>{body}</Box>
    </Box>
  );

  return (
    <Tooltip
      placement='left'
      tooltipStyle={{ maxWidth: '420px' }}
      title={
        <Box sx={{ textAlign: 'left' }}>
          {guidance.brief && (
            <Typography sx={{ fontSize: ds.text.small, color: ds.gray[700], fontWeight: ds.weight.medium, mb: ds.space[2], lineHeight: 1.5 }}>
              {guidance.brief}
            </Typography>
          )}
          {guidance.whenToUse && section('When to use', guidance.whenToUse)}
          {guidance.why && section('Why', guidance.why)}
          {guidance.notFor && section('Not for', guidance.notFor)}
          {guidance.example && section('Example', <Box sx={{ fontStyle: 'italic' }}>{guidance.example}</Box>)}
          {guidance.advantages && (
            <Box>
              <Typography
                sx={{
                  fontSize: ds.text.caption,
                  fontWeight: ds.weight.semibold,
                  color: ds.gray[500],
                  textTransform: 'uppercase',
                  letterSpacing: '0.5px',
                }}
              >
                Advantages
              </Typography>
              <Box component='ul' sx={{ m: 0, pl: ds.space[4], fontSize: ds.text.small, color: ds.gray[700], lineHeight: 1.5 }}>
                {guidance.advantages.map((advantage) => (
                  <li key={advantage}>{advantage}</li>
                ))}
              </Box>
            </Box>
          )}
        </Box>
      }
    >
      <Box component='span' sx={{ display: 'inline-flex', opacity: '60%' }}>
        <SafeIcon src={infoIcon} alt={`When to use ${agentName}`} width={14} height={16} />
      </Box>
    </Tooltip>
  );
};

AgentUsageCell.propTypes = {
  agentName: PropTypes.string,
};

// Description cell — clamps to two lines and reveals the rest behind a
// "Show more" / "Show less" toggle. The toggle only renders when the text
// actually overflows two lines, so short descriptions have no dangling
// control. Each row owns its own expand state.
const AgentDescriptionCell = ({ text }) => {
  const [expanded, setExpanded] = React.useState(false);
  const [needsToggle, setNeedsToggle] = React.useState(false);
  const textRef = React.useRef(null);

  React.useEffect(() => {
    const el = textRef.current;
    if (!el || expanded) {
      return;
    }
    // While clamped, scrollHeight exceeds clientHeight only when the text
    // spills past the two visible lines. Re-check on resize too, since a
    // column-width change can start/stop the overflow with no text change.
    const checkOverflow = () => setNeedsToggle(el.scrollHeight - el.clientHeight > 1);
    checkOverflow();
    if (typeof ResizeObserver === 'undefined') {
      return;
    }
    const observer = new ResizeObserver(checkOverflow);
    observer.observe(el);
    return () => observer.disconnect();
  }, [text, expanded]);

  if (!text) {
    return <Text value='-' />;
  }

  return (
    <Box sx={{ minWidth: 0 }}>
      <Box
        ref={textRef}
        sx={{
          fontSize: ds.text.small,
          color: ds.gray[700],
          lineHeight: 1.5,
          overflow: 'hidden',
          ...(expanded
            ? {}
            : {
                display: '-webkit-box',
                WebkitLineClamp: 2,
                WebkitBoxOrient: 'vertical',
              }),
        }}
      >
        {text}
      </Box>
      {(needsToggle || expanded) && (
        <Box
          component='button'
          type='button'
          data-testid='agent-description-toggle'
          onClick={(e) => {
            e.stopPropagation();
            setExpanded((prev) => !prev);
          }}
          sx={{
            mt: ds.space[1],
            p: 0,
            border: 'none',
            background: 'none',
            cursor: 'pointer',
            fontFamily: 'inherit',
            fontSize: ds.text.caption,
            fontWeight: ds.weight.semibold,
            color: ds.blue[600],
            '&:hover': { textDecoration: 'underline' },
          }}
        >
          {expanded ? 'Show less' : 'Show more'}
        </Box>
      )}
    </Box>
  );
};

AgentDescriptionCell.propTypes = {
  text: PropTypes.string,
};

const ListAgents = ({ accountId, refreshAgentListing, allAgents, loadingAgents, stickyTable = false }) => {
  const { baseTitle } = useTenantBranding();
  // Tenant-wide read-only mode: when the Settings modal is opened from the
  // global sidebar (no current account in scope), the backend's
  // agentListAgent routes empty account_id to ListAgentsForTenant — the
  // system catalog + every custom agent the caller can read across the
  // tenant. Writes all require account context, so the UI hides Create,
  // the KB-count column and every system-agent action (override / extend),
  // and renders an Account column so cross-account custom agents are
  // distinguishable. Custom agents keep their Action menu: each row carries
  // the account it belongs to (account_id), which the actions run against.
  const isTenantWide = !accountId;
  const tenantAdmin = isTenantAdmin();
  // Organisation agents (#41073) belong to the tenant: no account_id, and
  // visibility says which accounts see them. Writes to one go through its owner
  // (empty account_id) and need a tenant admin; in an account's view its switch
  // is that account's own on/off (switched_off), not the agent's status.
  const isOrgAgent = (agent) => agent?.type === 'custom' && isOrgItem(agent);
  const agentAccountId = (agent) => {
    if (isOrgAgent(agent)) return '';
    return isTenantWide ? agent?.account_id || '' : accountId;
  };
  // Knowledge priorities are per account: an organisation agent's are kept in
  // the account viewing it.
  const agentKbAccountId = (agent) => (isOrgAgent(agent) ? accountId || '' : agentAccountId(agent));
  // #44015: say why a row has no actions instead of leaving the column blank.
  // Every system-agent action (override, add tools, prioritize knowledge) is
  // per account, so the tenant-wide view gives those rows no menu; and an
  // organisation agent is edited or deleted by tenant admins only.
  const orgAgentNote = !tenantAdmin && (allAgents ?? []).some(isOrgAgent) ? 'Only tenant admins can edit or delete organisation agents.' : '';
  const actionsNotice = isTenantWide
    ? ['System agents can only be changed with an account selected (override the prompt, add tools, prioritize knowledge).', orgAgentNote]
        .filter(Boolean)
        .join(' ')
    : hasWriteAccess(accountId)
    ? orgAgentNote
    : '';
  const [data, setData] = React.useState([]);
  const [originalData, setOriginalData] = React.useState([]);
  const [createAgentModal, setCreateAgentModal] = React.useState(false);
  const [allAgentNames, setAllAgentNames] = React.useState([]);
  const [searchAgentByName, setSearchAgentByName] = React.useState('');
  const [selectedAgent, setSelectedAgent] = React.useState(null);
  const [editMode, setEditMode] = React.useState(false);
  const [customizeMode, setCustomizeMode] = React.useState(false);
  const [extensionMode, setExtensionMode] = React.useState(false);
  const [deleteModal, setDeleteModal] = React.useState(false);
  const [isDeleting, setIsDeleting] = React.useState(false);
  const [agentToDelete, setAgentToDelete] = React.useState(null);
  const [agentTypeFilter, setAgentTypeFilter] = React.useState('all');
  // "Who can use it" dialog target (tenant admins).
  const [sharingAgent, setSharingAgent] = React.useState(null);
  // Stable target for the dialog, which reloads whenever its item changes.
  const sharingItem = React.useMemo(
    () => (sharingAgent ? { id: sharingAgent.id, name: sharingAgent.aliases?.[0] || sharingAgent.name, visibility: sharingAgent.visibility } : null),
    [sharingAgent]
  );

  // State for KB counts - { agentName: count }
  const [kbCountsMap, setKbCountsMap] = React.useState({});

  // State for Agent Extensions
  const [extensionsMap, setExtensionsMap] = React.useState({}); // { agentId: extension[] }

  const [isKbSelectionModalOpen, setIsKbSelectionModalOpen] = React.useState(false);
  const kbPriorities = useAgentKnowledgePriorities();
  const [wildcardKbCount, setWildcardKbCount] = React.useState(0);

  const [triggerSubmit, setTriggerSubmit] = React.useState(false);
  // Drives the loading state on the modal's Create/Update button while the
  // child form (CreateAgentNew / CreateAgentExtension) runs its async submit.
  const [isSubmitting, setIsSubmitting] = React.useState(false);

  const fetchKBCounts = async () => {
    try {
      const response = await apiKnowledgeBase.getAgentsWithKbCounts(accountId);
      if (response?.errors?.length > 0) {
        console.error('Error fetching KB counts:', response.errors);
        return;
      }

      const rows = response.data || [];
      const counts = rows.reduce((acc, item) => {
        if (item.agent_id === KB_AGENT_WILDCARD) return acc;
        acc[item.agent_id] = item.kb_count || 0;
        return acc;
      }, {});

      setKbCountsMap(counts);
      setWildcardKbCount(rows.find((item) => item.agent_id === KB_AGENT_WILDCARD)?.kb_count || 0);
    } catch (error) {
      console.error('Failed to fetch KB counts:', error);
    }
  };

  const handleOpenKbSelectionModal = (agent) => {
    setSelectedAgent(agent);
    setIsKbSelectionModalOpen(true);
    kbPriorities.load(agentKbAccountId(agent), agent.name);
  };

  const handleCloseKbSelectionModal = () => {
    setIsKbSelectionModalOpen(false);
    setSelectedAgent(null);
    kbPriorities.reset();
  };

  const handleSaveKbChanges = async () => {
    if (!selectedAgent) {
      return;
    }
    if (!(await kbPriorities.save(agentKbAccountId(selectedAgent), selectedAgent.name))) {
      return;
    }
    handleCloseKbSelectionModal();
    // KB counts are per-account and not shown in tenant-wide mode.
    if (!isTenantWide) {
      fetchKBCounts();
    }
  };

  const fetchAgentExtensions = async () => {
    try {
      const response = await apiAskNudgebee.listAgentExtensions(accountId);
      if (response?.errors?.length > 0) {
        snackbar.error('Failed to fetch agent extensions');
        return;
      }
      // Create a map for quick lookup
      const extensionsMap = (response.data || []).reduce((acc, extension) => {
        if (!acc[extension.agent_id]) {
          acc[extension.agent_id] = [];
        }
        acc[extension.agent_id].push(extension);
        return acc;
      }, {});
      setExtensionsMap(extensionsMap);
    } catch (error) {
      console.error('Failed to fetch agent extensions:', error);
      snackbar.error('Failed to fetch agent extensions');
    }
  };
  React.useEffect(() => {
    // KB counts and agent extensions are per-account; skip both in
    // tenant-wide mode (the API requires accountId and there's no
    // sensible aggregate across accounts).
    if (isTenantWide) return;
    fetchKBCounts();
    fetchAgentExtensions();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [accountId, isTenantWide]);

  React.useEffect(() => {
    // Refresh KB counts when allAgents changes (in case new agents are added)
    if (isTenantWide) return;
    if (allAgents && allAgents.length > 0) {
      fetchKBCounts();
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [allAgents, isTenantWide]);

  React.useEffect(() => {
    listAgents();
  }, [accountId, allAgents, kbCountsMap, extensionsMap]); // Added kbCountsMap and extensionsMap as dependency

  React.useEffect(() => {
    let filteredData = originalData;

    // Filter by search text
    if (searchAgentByName !== '') {
      filteredData = filteredData.filter((item) => {
        const agentName = item[0]?.drillDownQuery?.name?.toLowerCase();
        return agentName?.includes(searchAgentByName?.toLowerCase());
      });
    }

    // Filter by agent type
    if (agentTypeFilter !== 'all') {
      filteredData = filteredData.filter((item) => {
        // The agent data is stored in the component, we need to find it from allAgents
        const agentName = item[0]?.drillDownQuery?.name;
        const agent = allAgents?.find((a) => (a.aliases?.[0] ?? a.name) === agentName);

        if (agentTypeFilter === 'nudgebee-system-agent') {
          return agent?.type === 'system';
        } else if (agentTypeFilter === 'user-created-agent') {
          return agent?.type === 'custom';
        }
        return true;
      });
    }

    setData(filteredData);
  }, [searchAgentByName, agentTypeFilter, originalData, allAgents]);

  const handleSearchEnter = () => {
    listAgents();
  };

  const handleEditAgent = (agent) => {
    setSelectedAgent(agent);
    if (agent.type === 'custom') {
      setEditMode(true);
      setCustomizeMode(false);
    } else {
      setEditMode(false);
      setCustomizeMode(true);
    }
    setCreateAgentModal(true);
  };

  const handleExtendAgent = (agent) => {
    setSelectedAgent(agent);
    setExtensionMode(true);
    setCreateAgentModal(true);
  };

  const handleDeleteAgent = (agent) => {
    setAgentToDelete(agent);
    setDeleteModal(true);
  };

  const confirmDeleteAgent = async () => {
    if (!agentToDelete) {
      return;
    }

    setIsDeleting(true);
    try {
      const response = await apiAskNudgebee.deleteAgent(agentAccountId(agentToDelete), agentToDelete.name);
      if (!(response?.data?.data?.ai_delete_agent?.data?.status === 'ok')) {
        const reason = parseHttpResponseBodyMessage(response?.data);
        snackbar.error(reason ? `Failed to delete agent - ${reason}` : 'Failed to delete agent');
        return;
      }

      snackbar.success(
        agentToDelete.overridden
          ? `Agent "${agentToDelete.aliases?.[0] || agentToDelete.name}" reverted to system agent successfully`
          : `Agent "${agentToDelete.aliases?.[0] || agentToDelete.name}" deleted successfully`
      );
      setDeleteModal(false);
      setAgentToDelete(null);
      refreshAgentListing();
    } catch (error) {
      console.error('Error deleting agent:', error);
      snackbar.error('Failed to delete agent');
    } finally {
      setIsDeleting(false);
    }
  };

  const handleMenuAction = (action, agent) => {
    switch (action.id) {
      case 'sharing':
        setSharingAgent(agent);
        break;
      case 'add-kb':
        handleOpenKbSelectionModal(agent);
        break;
      case 'edit':
        handleEditAgent(agent);
        break;
      case 'extend':
        handleExtendAgent(agent);
        break;
      case 'delete':
        handleDeleteAgent(agent);
        break;
      default:
        break;
    }
  };

  const getMenuItems = (agent) => {
    const hasExtensions = extensionsMap[agent.name]?.length > 0;
    const menuItems = [];
    const orgAgent = isOrgAgent(agent);
    // An organisation agent is read-only for account admins; only a tenant
    // admin edits, re-scopes or deletes it.
    const canEditAgent = !orgAgent || tenantAdmin;

    // Prioritize knowledge — per account, so not in the tenant-wide view of an
    // organisation agent.
    if (!(orgAgent && isTenantWide)) {
      menuItems.push({
        id: 'add-kb',
        label: 'Prioritize knowledge',
        icon: DataBaseDark,
      });
    }

    // Edit
    if (canEditAgent) {
      menuItems.push({
        id: 'edit',
        label: agent.type === 'custom' ? 'Edit Agent' : 'Override Agent Prompt',
        icon: EditIcon,
      });
    }

    // Who can use it (tenant admins, custom agents)
    if (tenantAdmin && agent.type === 'custom' && !agent.overridden) {
      menuItems.push({
        id: 'sharing',
        label: 'Who can use it',
        reactIcon: <PeopleOutlineIcon sx={{ fontSize: ds.text.title, color: ds.gray[700] }} />,
      });
    }

    // Extend (only for system agents)
    if (agent.type === 'system') {
      menuItems.push({
        id: 'extend',
        label: hasExtensions ? 'Update tools' : 'Add tools',
        icon: PlusIconSecondary,
      });
    }

    // Delete/Revert
    if (agent.type === 'custom' && !agent.overridden && canEditAgent) {
      menuItems.push({
        id: 'delete',
        label: 'Delete Agent',
        icon: deleteIcon,
      });
    } else if (agent.overridden) {
      menuItems.push({
        id: 'delete',
        label: 'Revert Agent',
        icon: deleteIcon,
      });
    }

    return menuItems;
  };

  const listAgents = () => {
    const listAgentResponse = allAgents ?? [];
    if (listAgentResponse.length > 0) {
      const agents = listAgentResponse.map((agent) => {
        const icon = getIcon(agent?.name?.toLowerCase());
        const currentAgentName = agent.name;
        const kbCount = (kbCountsMap[currentAgentName] || 0) + wildcardKbCount;
        const hasExtensions = extensionsMap[currentAgentName]?.length > 0;
        const rowAccountId = agentAccountId(agent);
        const orgAgent = isOrgAgent(agent);
        const canManage = orgAgent
          ? isTenantWide
            ? tenantAdmin
            : hasWriteAccess(accountId)
          : (!isTenantWide || agent.type === 'custom') && Boolean(rowAccountId) && hasWriteAccess(rowAccountId);
        const actionCell = {
          component: canManage ? (
            // Portal the menu to <body> so it escapes the nested
            // overflow:auto + sticky-column stack this table lives in
            // (scrollable TableContainer inside the fixed-height Settings
            // modal). Rendered inline, Safari mis-lays-out the popover
            // surface into a tall empty panel; a body portal avoids that.
            <ThreeDotsMenu
              menuItems={getMenuItems(agent)}
              onMenuClick={handleMenuAction}
              data={agent}
              disablePortal={false}
              sx={{ padding: ds.space[1] }}
            />
          ) : (
            <></>
          ),
        };
        // Letter fallback shown when no icon resolves to something drawable.
        const avatarFallback = (
          <Avatar
            style={{
              width: '16px',
              height: '16px',
              flexShrink: 0,
              border: `1px solid ${ds.blue[400]}`,
              color: ds.blue[400],
              backgroundColor: ds.background[100],
              fontSize: ds.text.small,
              fontWeight: ds.weight.medium,
              borderRadius: ds.radius.sm,
              padding: '1px 0px 0px',
            }}
          >
            {agent.name ? agent.name[0].toUpperCase() : '?'}
          </Avatar>
        );
        // Icons come in two shapes: `require('*.svg')` modules expose the URL
        // at `.default`, while `*.icon.svg` assets are compiled to React
        // components by @svgr/webpack (no `.default`). Render each accordingly
        // and fall back to the letter avatar when neither is drawable —
        // otherwise a truthy-but-URL-less icon renders blank with no fallback.
        let agentIconEl = avatarFallback;
        if (icon) {
          // SVGR (*.icon.svg) icons can be a plain function component OR a
          // forwardRef/memo object (typeof 'object' with a $$typeof marker) —
          // both render as a component. require('*.svg') modules expose the URL
          // at .default and getNubiIconUrl() returns a string — those go via SafeIcon.
          const isComponent = typeof icon === 'function' || (typeof icon === 'object' && icon !== null && '$$typeof' in icon);
          if (isComponent) {
            const AgentSvg = icon;
            agentIconEl = <Box component={AgentSvg} aria-label='agent icon' sx={{ width: 18, height: 18, flexShrink: 0 }} />;
          } else {
            const iconSrc = icon.default ?? (typeof icon === 'string' ? icon : null);
            agentIconEl = iconSrc ? (
              <Box sx={{ display: 'inline-flex', flexShrink: 0, mt: '1px' }}>
                <SafeIcon src={iconSrc} alt='agent icon' width={18} height={18} />
              </Box>
            ) : (
              avatarFallback
            );
          }
        }
        return [
          {
            component: (
              <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: ds.space[2], minWidth: 0, maxWidth: '100%' }}>
                <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: ds.space[2], width: '100%' }}>
                  {agentIconEl}
                  <Box sx={{ fontWeight: ds.weight.medium, minWidth: 0, wordBreak: 'break-word', lineHeight: 1.4 }}>
                    {agent.aliases?.[0] ?? agent.name}
                  </Box>
                </Box>
                <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'flex-start', gap: ds.space[2] }}>
                  <OwnerTypeBadge type={agent.type} systemSuffix='System Agent' userLabel='User Created Agent' />
                  {orgAgent && (
                    <Box component='span' sx={{ display: 'inline-flex' }} data-testid='agent-org-badge'>
                      <Label text={agent.visibility === 'selected_accounts' ? 'Selected accounts' : 'Organisation'} tone='info' />
                    </Box>
                  )}
                  {agent.overridden && agent.type === 'custom' && (
                    <Box
                      sx={{
                        display: 'inline-flex',
                        alignItems: 'center',
                        justifyContent: 'center',
                        backgroundColor: ds.amber[100],
                        color: ds.amber[700],
                        fontSize: ds.text.caption,
                        fontWeight: ds.weight.semibold,
                        padding: '2px 6px',
                        borderRadius: ds.radius.pill,
                        border: `1px solid ${ds.amber[200]}`,
                        textTransform: 'uppercase',
                        letterSpacing: '0.5px',
                      }}
                    >
                      ⚠ USER OVERRIDDEN
                    </Box>
                  )}
                  {hasExtensions && (
                    <Box
                      sx={{
                        display: 'inline-flex',
                        alignItems: 'center',
                        justifyContent: 'center',
                        backgroundColor: ds.green[100],
                        color: ds.green[600],
                        fontSize: ds.text.caption,
                        fontWeight: ds.weight.semibold,
                        padding: '2px 6px',
                        borderRadius: ds.radius.pill,
                        border: `1px solid ${ds.green[200]}`,
                        textTransform: 'uppercase',
                        letterSpacing: '0.5px',
                      }}
                    >
                      ✓ ADD-ON CONFIGURED
                    </Box>
                  )}
                </Box>
              </Box>
            ),
            drillDownQuery: {
              name: agent.aliases?.[0] ?? agent.name,
            },
          },
          {
            component: <AgentDescriptionCell text={agent.description} />,
          },
          {
            component:
              orgAgent && !isTenantWide ? (
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                  <Label text={agent.status} />
                  <OrgAccountSwitch
                    item={agent}
                    name={agent.aliases?.[0] ?? agent.name}
                    noun='agent'
                    accountId={accountId}
                    tenantAdmin={tenantAdmin}
                    setOverride={apiAskNudgebee.setAgentAccountOverride}
                    onChanged={() => refreshAgentListing?.()}
                    testId='agent-account-switch'
                  />
                </Box>
              ) : (
                <Label text={agent.status} />
              ),
          },
          {
            component: <Text value={agent.tools?.join(', ') || '-'} showAutoEllipsis requiredToolTip lineClamp={2} />,
          },
          {
            component: <AgentUsageCell agentName={agent.name} />,
          },
          // Tools column is already present above; in tenant-wide mode we
          // skip the KB-count column and replace it with an Account column
          // so the user can tell custom rows apart.
          ...(isTenantWide
            ? [
                {
                  // account_names (selected_accounts, possibly several) takes
                  // priority over the single-owner account_name — ellipsis +
                  // tooltip keeps the column from stretching for those rows.
                  component: (
                    <Text
                      value={
                        agent.account_names?.length
                          ? agent.account_names.join(', ')
                          : agent.account_name || (agent.type === 'system' ? '—' : agent.account_id || '—')
                      }
                      showAutoEllipsis
                      lineClamp={2}
                    />
                  ),
                },
                actionCell,
              ]
            : [
                {
                  // KB Count Indicator Column
                  component: (
                    <Box
                      role='button'
                      tabIndex={0}
                      sx={{ display: 'flex', alignItems: 'center', cursor: 'pointer', gap: ds.space[1] }}
                      onClick={() => {
                        handleOpenKbSelectionModal(agent);
                      }}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter' || e.key === ' ') {
                          e.preventDefault();
                          handleOpenKbSelectionModal(agent);
                        }
                      }}
                    >
                      <Text value={`${kbCount}`} sx={{ fontWeight: 'medium' }} />
                    </Box>
                  ),
                },
                actionCell,
              ]),
        ];
      });
      setOriginalData(agents);
      setData(agents);
      setAllAgentNames(listAgentResponse.map((agent) => agent.name));
    } else {
      setData([]);
      setOriginalData([]);
    }
  };

  const {
    toAddCount: kbToAddCount,
    toRemoveCount: kbToRemoveCount,
    alwaysLoadChangeCount: kbAlwaysLoadChangeCount,
    noChanges: kbNoChanges,
  } = kbPriorities;

  return (
    <>
      {/* KB Selection Modal */}
      <Modal
        width={'lg'}
        open={isKbSelectionModalOpen}
        handleClose={handleCloseKbSelectionModal}
        title={`Prioritize knowledge for ${selectedAgent?.aliases?.[0] || selectedAgent?.name || 'Agent'}`}
        actionButtons={
          <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: ds.space[3], width: '100%' }}>
            <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600] }}>
              {kbNoChanges
                ? 'No changes'
                : [
                    kbToAddCount > 0 ? `${kbToAddCount} to add` : null,
                    kbToRemoveCount > 0 ? `${kbToRemoveCount} to remove` : null,
                    kbAlwaysLoadChangeCount > 0 ? `${kbAlwaysLoadChangeCount} always-load change(s)` : null,
                  ]
                    .filter(Boolean)
                    .join(', ')}
            </Typography>
            <Box sx={{ display: 'flex', gap: ds.space[3] }}>
              <Button tone='secondary' size='md' onClick={handleCloseKbSelectionModal}>
                Cancel
              </Button>
              <Button tone='primary' size='md' onClick={handleSaveKbChanges} disabled={kbPriorities.isSavingKb || kbNoChanges}>
                {kbPriorities.isSavingKb ? 'Saving...' : 'Save Changes'}
              </Button>
            </Box>
          </Box>
        }
      >
        <Box sx={{ minHeight: '400px' }}>
          <AgentKnowledgeList priorities={kbPriorities} agentName={selectedAgent?.name} />
        </Box>
      </Modal>
      {/* Create Agent Modal */}
      <Modal
        width={'lg'}
        open={createAgentModal && !extensionMode}
        contentStyles={{
          overflow: 'hidden',
        }}
        handleClose={(_event, reason) => {
          if (reason === 'backdropClick' || reason === 'escapeKeyDown') {
            return;
          }
          setCreateAgentModal(false);
          setEditMode(false);
          setCustomizeMode(false);
          setSelectedAgent(null);
        }}
        title={editMode ? 'Edit Agent' : customizeMode ? 'Override Agent Prompt' : 'Add Agent'}
        subtitle={editMode ? 'Edit the agent details' : 'Create a specialized AI assistant tailored to your specific needs.'}
        backgroundColor={ds.blue[100]}
        actionButtons={
          <Box display='flex' alignItems='center' justifyContent='flex-end' gap={ds.space[3]} p='0px'>
            <Button
              tone='secondary'
              size='md'
              disabled={isSubmitting}
              onClick={() => {
                setCreateAgentModal(false);
                setEditMode(false);
                setCustomizeMode(false);
                setSelectedAgent(null);
              }}
            >
              Cancel
            </Button>
            <Button
              tone='primary'
              size='md'
              loading={isSubmitting}
              disabled={isSubmitting}
              onClick={() => {
                setTriggerSubmit(true);
              }}
            >
              {editMode ? 'Update Agent' : customizeMode ? 'Override Agent Prompt' : 'Create Agent'}
            </Button>
          </Box>
        }
      >
        <CreateAgentNew
          accountId={agentAccountId(selectedAgent)}
          scopeOptions={getScopeOptions(tenantAdmin, accountId)}
          initialVisibility={tenantAdmin ? 'organisation' : 'account'}
          handleClose={(value) => {
            if (value == 'success') {
              refreshAgentListing();
            }
            setCreateAgentModal(false);
            setEditMode(false);
            setCustomizeMode(false);
            setSelectedAgent(null);
          }}
          allAgents={allAgentNames}
          editMode={editMode}
          customizeMode={customizeMode}
          agentData={selectedAgent}
          triggerSubmit={triggerSubmit}
          onSubmitStart={() => {
            setIsSubmitting(true);
          }}
          onSubmitEnd={() => {
            // Called when submit ends (success or error)
            setTriggerSubmit(false);
            setIsSubmitting(false);
          }}
        />
      </Modal>

      {/* Create Agent Extension Modal */}
      <Modal
        width={'lg'}
        open={createAgentModal && extensionMode}
        contentStyles={{
          overflow: 'hidden',
        }}
        handleClose={() => {
          setCreateAgentModal(false);
          setExtensionMode(false);
          setSelectedAgent(null);
        }}
        title={selectedAgent && extensionsMap[selectedAgent.name]?.length > 0 ? 'Update tools' : 'Add tools'}
        subtitle='Add tools to extend the agent capabilities.'
        backgroundColor={ds.blue[100]}
        actionButtons={
          <Box display='flex' alignItems='center' justifyContent='flex-end' gap={ds.space[3]} p='0px'>
            <Button
              tone='secondary'
              size='md'
              disabled={isSubmitting}
              onClick={() => {
                setCreateAgentModal(false);
                setExtensionMode(false);
                setSelectedAgent(null);
              }}
            >
              Cancel
            </Button>
            <Button
              tone='primary'
              size='md'
              loading={isSubmitting}
              disabled={isSubmitting}
              onClick={() => {
                setTriggerSubmit(true);
              }}
            >
              {selectedAgent && extensionsMap[selectedAgent.name]?.length > 0 ? 'Update tools' : 'Save tools'}
            </Button>
          </Box>
        }
      >
        <CreateAgentExtension
          accountId={accountId}
          handleClose={(value) => {
            if (value == 'success') {
              refreshAgentListing();
              fetchAgentExtensions();
            }
            setCreateAgentModal(false);
            setExtensionMode(false);
            setSelectedAgent(null);
          }}
          agentData={selectedAgent}
          existingExtension={selectedAgent ? extensionsMap[selectedAgent.name]?.[0] : null}
          editMode={selectedAgent ? extensionsMap[selectedAgent.name]?.length > 0 : false}
          triggerSubmit={triggerSubmit}
          onSubmitStart={() => {
            setIsSubmitting(true);
          }}
          onSubmitEnd={() => {
            // Called when submit ends (success or error)
            setTriggerSubmit(false);
            setIsSubmitting(false);
          }}
        />
      </Modal>

      <Modal
        handleClose={() => {
          if (isDeleting) return;
          setDeleteModal(false);
          setAgentToDelete(null);
        }}
        title={
          agentToDelete?.overridden
            ? `Revert Agent: ${agentToDelete?.aliases?.[0] || agentToDelete?.name}`
            : `Delete Agent: ${agentToDelete?.aliases?.[0] || agentToDelete?.name}`
        }
        open={deleteModal}
        loader={isDeleting}
      >
        <Typography variant='body1' sx={{ mt: 2, mb: 1 }}>
          {agentToDelete?.overridden ? (
            <>
              Are you sure you want to revert the agent &quot;<strong>{agentToDelete?.aliases?.[0] || agentToDelete?.name}</strong>&quot; to the
              system agent?
              <br />
              <br />
              This will remove the custom override and restore the original system agent behavior. All custom configurations will be permanently
              removed.
            </>
          ) : (
            <>
              Are you sure you want to delete the agent &quot;<strong>{agentToDelete?.aliases?.[0] || agentToDelete?.name}</strong>&quot;?
              <br />
              <br />
              This action cannot be undone. All associated configurations and data will be permanently removed.
            </>
          )}
        </Typography>
        <Box sx={{ p: 1, mb: ds.space[2], display: 'flex', justifyContent: 'flex-end', alignItems: 'center', gap: ds.space[4] }}>
          <Button
            tone='secondary'
            size='sm'
            onClick={() => {
              setDeleteModal(false);
              setAgentToDelete(null);
            }}
            disabled={isDeleting}
          >
            Cancel
          </Button>
          <Button tone='primary' size='sm' onClick={confirmDeleteAgent} loading={isDeleting}>
            {agentToDelete?.overridden ? 'Revert' : 'Delete'}
          </Button>
        </Box>
      </Modal>

      <KnowledgeBaseSharingModal
        open={Boolean(sharingAgent)}
        onClose={() => setSharingAgent(null)}
        item={sharingItem}
        noun='agent'
        saveVisibility={apiAskNudgebee.updateAgentVisibility}
        listOverrides={apiAskNudgebee.listAgentAccountOverrides}
        accountOption={
          sharingAgent && !isOrgAgent(sharingAgent)
            ? { label: isTenantWide ? 'Its account' : 'This account', targetAccountId: agentAccountId(sharingAgent) }
            : sharingAgent && accountId
            ? { label: 'This account', targetAccountId: accountId }
            : null
        }
        descriptions={ORG_SCOPE_DESCRIPTIONS}
        testId='agent-sharing-modal'
        onSaved={() => refreshAgentListing?.()}
      />

      {actionsNotice && (
        <Box sx={{ mb: ds.space[3] }} data-testid='agent-actions-notice'>
          <Banner tone='info' surface='section' message={actionsNotice} />
        </Box>
      )}
      <ListingLayout id='all-agents'>
        <ListingLayout.Toolbar
          title={
            <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: ds.space[2] }}>
              Agents
              {/* Hybrid: system catalog (tenant-wide) + custom agents
                  per account. Two chips when in account mode so users
                  see they're working against both layers. */}
              <HybridScopeChips accountId={accountId} tenantWritable={tenantAdmin} />
            </Box>
          }
          actions={
            <>
              <DownloadButton onClick={() => ({ tableId: 'agents' })} size='sm' />
              {/* refreshAgentListing reloads allAgents, and the effect above re-runs the KB
                  counts when it changes. Extensions are keyed on accountId alone, so nothing
                  would refetch them - hence the explicit call. */}
              <RefreshButton
                id='agents-refresh'
                onRefresh={() => {
                  refreshAgentListing();
                  if (!isTenantWide) fetchAgentExtensions();
                }}
                loading={loadingAgents}
              />
              {/* Tenant admins can also add organisation agents from the tenant-wide view. */}
              {((!isTenantWide && hasWriteAccess(accountId)) || (isTenantWide && tenantAdmin)) && (
                <Button tone='primary' size='sm' id='create-agent' onClick={() => setCreateAgentModal(true)}>
                  <Box
                    sx={{
                      display: 'flex',
                      alignItems: 'center',
                      gap: ds.space[2],
                      fontFamily: ds.font.sans,
                      fontSize: ds.text.small,
                      fontWeight: ds.weight.medium,
                    }}
                  >
                    <SafeIcon src={PlusIcon} alt='plus' />
                    Create Custom Agent
                  </Box>
                </Button>
              )}
            </>
          }
        >
          <SearchInput
            id='agent-search'
            label='Search Agent'
            value={searchAgentByName}
            onChange={(value) => setSearchAgentByName(value)}
            onEnterPress={handleSearchEnter}
          />
          <FilterDropdown
            id='agent-type-filter'
            label='Agent Type'
            options={[
              { value: 'all', label: 'All Agents' },
              { value: 'nudgebee-system-agent', label: `${baseTitle} System Agent` },
              { value: 'user-created-agent', label: 'User Created Agent' },
            ]}
            value={agentTypeFilter}
            onSelect={(e) => setAgentTypeFilter(e?.target?.value || 'all')}
          />
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          <CustomTable
            headers={
              isTenantWide
                ? [
                    { name: 'Name', width: '20%' },
                    { name: 'Description', width: '30%' },
                    { name: 'Status', width: '10%' },
                    { name: 'Tools', width: '15%' },
                    { name: 'Usage', width: '5%', info: USAGE_COLUMN_INFO },
                    { name: 'Account(s)', width: '15%' },
                    { name: 'Action', width: '5%' },
                  ]
                : [
                    { name: 'Name', width: '15%' },
                    { name: 'Description', width: '30%' },
                    { name: 'Status', width: '10%' },
                    { name: 'Tools', width: '10%' },
                    { name: 'Usage', width: '5%', info: USAGE_COLUMN_INFO },
                    {
                      name: 'KB',
                      width: '5%',
                      info: "Knowledge bases prioritized for this agent. Every agent can use all of the account's knowledge bases; click to change which are prioritized",
                    },
                    { name: 'Action', width: '5%' },
                  ]
            }
            tableData={data}
            rowsPerPage={data.length}
            totalRows={data.length}
            loading={loadingAgents}
            id='agents'
            stickyHeader={stickyTable}
            sx={stickyTable ? { maxHeight: 'calc(90vh - 300px)', overflowY: 'auto' } : undefined}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
};

ListAgents.propTypes = {
  accountId: PropTypes.string,
  stickyTable: PropTypes.bool,
};

export default ListAgents;
