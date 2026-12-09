import React from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import apiKnowledgeBase, { KB_AGENT_WILDCARD, ALWAYS_LOAD_MAX_CHARS } from '@api1/knowledge-base';
import ListingLayout from '@ui/ListingLayout';
import SearchInput from '@ui/SearchInput';
import CustomTable from '@shared/tables/CustomTable';
import { Label } from '@ui/Label';
import { Checkbox } from '@ui/Checkbox';
import Text from '@shared/format/Text';
import Loader from '@shared/Loader';
import SafeIcon from '@shared/icons/SafeIcon';
import { DataBaseDark } from '@assets';
import { ds } from 'src/utils/colors';
import { toast as snackbar } from '@ui/Toast';
import { isOSSDeploymentMode } from '@hooks/useBCortexEnabled';

// The knowledge an agent prioritizes, and which skills it always loads, shared
// by the agent row's "Prioritize knowledge" dialog and the agent form's Skills
// step. Priorities are per account and keyed by agent name.

// Agents that only delegate: the text marked on them reaches the provider agent
// that writes the query (#40899), so the dialog says where it applies.
const QUERY_DELEGATING_AGENTS = ['metrics', 'metrics_query', 'traces'];

// Why a linked knowledge base cannot be marked "Always load", or '' when it can.
// Mirrors the llm-server rules (#40899): only user-written text skills within
// the size cap. The mark is always set on this agent's own link; a skill linked
// to All agents gets that link added on save, the All-agents link stays as is.
export const alwaysLoadDisabledReason = (kb, { isSelected }) => {
  if (kb.kb_type !== 'manual') {
    return 'Only user-written skills can be always loaded. Connected sources are search only.';
  }
  if (kb.format === 'pdf') {
    return 'PDF skills cannot be always loaded. Use a text skill.';
  }
  if ((kb.content?.length || 0) > ALWAYS_LOAD_MAX_CHARS) {
    return `This skill is longer than ${ALWAYS_LOAD_MAX_CHARS.toLocaleString()} characters. Shorten it to always load it.`;
  }
  if (!isSelected) {
    return 'Prioritize this skill for the agent first.';
  }
  return '';
};

export const useAgentKnowledgePriorities = () => {
  const [availableKbs, setAvailableKbs] = React.useState([]);
  const [isLoadingKbs, setIsLoadingKbs] = React.useState(false);
  const [isSavingKb, setIsSavingKb] = React.useState(false);
  const [kbSearchTerm, setKbSearchTerm] = React.useState('');
  const [selectedKbIds, setSelectedKbIds] = React.useState([]);
  const [alreadyMappedKbIds, setAlreadyMappedKbIds] = React.useState([]);
  // KBs mapped to every agent via the wildcard row. They reach this agent too,
  // so they are shown ticked but locked: "all agents" is a KB-level setting and
  // unticking it here would strip the KB from every other agent.
  const [allAgentsKbIds, setAllAgentsKbIds] = React.useState([]);
  // "Always load" is a flag on this agent's link: the ids marked when the
  // priorities were loaded, and the ids marked now.
  const [alwaysLoadKbIds, setAlwaysLoadKbIds] = React.useState([]);
  const [selectedAlwaysLoadKbIds, setSelectedAlwaysLoadKbIds] = React.useState([]);

  const reset = () => {
    setAvailableKbs([]);
    setSelectedKbIds([]);
    setKbSearchTerm('');
    setAlreadyMappedKbIds([]);
    setAllAgentsKbIds([]);
    setAlwaysLoadKbIds([]);
    setSelectedAlwaysLoadKbIds([]);
  };

  const fetchAvailableKbs = async (kbAccountId) => {
    setIsLoadingKbs(true);
    try {
      const response = await apiKnowledgeBase.getKnowledgeBases(kbAccountId);
      if (response && !response.errors?.length) {
        setAvailableKbs(response.data || []);
      } else {
        snackbar.error('Failed to fetch knowledge bases');
        setAvailableKbs([]);
      }
    } catch (error) {
      console.error('Error fetching KBs:', error);
      snackbar.error('Failed to fetch knowledge bases');
      setAvailableKbs([]);
    } finally {
      setIsLoadingKbs(false);
    }
  };

  const fetchAlreadyMappedKbs = async (kbAccountId, agentName) => {
    try {
      // The wildcard list is fetched alongside the agent's own mappings: those KBs
      // reach this agent as well, and rendering them unticked would read as "not
      // mapped" right after someone chose "All agents" in the KB form.
      const [response, wildcardResponse] = await Promise.all([
        agentName ? apiKnowledgeBase.getAgentKnowledgeBases(kbAccountId, agentName) : Promise.resolve({ data: [] }),
        apiKnowledgeBase.getAgentKnowledgeBases(kbAccountId, KB_AGENT_WILDCARD),
      ]);
      if (response && !response.errors?.length) {
        const mappedIds = (response.data || []).map((kb) => kb.id);
        const alwaysLoadIds = (response.data || []).filter((kb) => kb.always_load).map((kb) => kb.id);
        setAlreadyMappedKbIds(mappedIds);
        setSelectedKbIds(mappedIds);
        setAlwaysLoadKbIds(alwaysLoadIds);
        setSelectedAlwaysLoadKbIds(alwaysLoadIds);
      } else {
        snackbar.error('Failed to fetch mapped knowledge bases for agent');
      }
      setAllAgentsKbIds(wildcardResponse && !wildcardResponse.errors?.length ? (wildcardResponse.data || []).map((kb) => kb.id) : []);
    } catch (error) {
      console.error('Error fetching already mapped KBs:', error);
      snackbar.error('Failed to fetch mapped knowledge bases for agent');
    }
  };

  // Loads the account's knowledge bases and the agent's priorities. An agent
  // not created yet (no name) has none of its own.
  const load = (kbAccountId, agentName) => {
    reset();
    fetchAvailableKbs(kbAccountId);
    fetchAlreadyMappedKbs(kbAccountId, agentName);
  };

  const toggle = (kbId) => {
    // All-agents KBs are locked here — they are managed from the KB form.
    if (allAgentsKbIds.includes(kbId)) {
      return;
    }
    setSelectedKbIds((prev) => {
      if (prev.includes(kbId)) {
        return prev.filter((id) => id !== kbId);
      }
      return [...prev, kbId];
    });
    // Unlinking a skill drops its "Always load" mark with it.
    if (selectedKbIds.includes(kbId)) {
      setSelectedAlwaysLoadKbIds((prev) => prev.filter((id) => id !== kbId));
    }
  };

  const toggleAlwaysLoad = (kbId) => {
    setSelectedAlwaysLoadKbIds((prev) => (prev.includes(kbId) ? prev.filter((id) => id !== kbId) : [...prev, kbId]));
  };

  const toAddCount = selectedKbIds.filter((id) => !alreadyMappedKbIds.includes(id)).length;
  const toRemoveCount = alreadyMappedKbIds.filter((id) => !selectedKbIds.includes(id)).length;
  const alwaysLoadChangeCount =
    alreadyMappedKbIds.filter((id) => selectedKbIds.includes(id) && alwaysLoadKbIds.includes(id) !== selectedAlwaysLoadKbIds.includes(id)).length +
    selectedAlwaysLoadKbIds.filter((id) => allAgentsKbIds.includes(id) && !alreadyMappedKbIds.includes(id) && !selectedKbIds.includes(id)).length;
  const noChanges = toAddCount === 0 && toRemoveCount === 0 && alwaysLoadChangeCount === 0;

  // Writes the changes for agentName and reports them in a toast. Returns
  // false when nothing changed.
  const save = async (kbAccountId, agentName) => {
    // A skill linked to All agents has no link for this agent yet; marking it
    // adds one (the All-agents link itself can't carry the mark).
    const toMap = [
      ...selectedKbIds.filter((id) => !alreadyMappedKbIds.includes(id)),
      ...selectedAlwaysLoadKbIds.filter((id) => allAgentsKbIds.includes(id) && !alreadyMappedKbIds.includes(id) && !selectedKbIds.includes(id)),
    ];
    const toUnmap = alreadyMappedKbIds.filter((id) => !selectedKbIds.includes(id));
    // Links that stay but whose "Always load" mark changed — the map call is an
    // upsert, so calling it again with the new value flips the flag.
    const toRemark = alreadyMappedKbIds.filter(
      (id) => selectedKbIds.includes(id) && alwaysLoadKbIds.includes(id) !== selectedAlwaysLoadKbIds.includes(id)
    );

    if (toMap.length === 0 && toUnmap.length === 0 && toRemark.length === 0) {
      return false;
    }

    setIsSavingKb(true);
    try {
      let mapSuccess = 0;
      let mapError = 0;
      let unmapSuccess = 0;
      let unmapError = 0;
      let remarkSuccess = 0;
      let remarkError = 0;
      // The backend says why it refused a mark (too long, not a text skill, …);
      // surface the first reason rather than only a count.
      let firstErrorMessage = '';

      for (const kbId of toMap) {
        try {
          // New links start unmarked, so the flag is only sent when it is set.
          const response = selectedAlwaysLoadKbIds.includes(kbId)
            ? await apiKnowledgeBase.mapKnowledgeBaseToAgent(kbAccountId, kbId, agentName, true)
            : await apiKnowledgeBase.mapKnowledgeBaseToAgent(kbAccountId, kbId, agentName);
          if (response?.errors?.length > 0) {
            mapError++;
            firstErrorMessage = firstErrorMessage || response.errors[0]?.message || '';
          } else {
            mapSuccess++;
          }
        } catch (error) {
          console.error('Error mapping KB:', kbId, error);
          mapError++;
        }
      }

      for (const kbId of toRemark) {
        try {
          const response = await apiKnowledgeBase.mapKnowledgeBaseToAgent(kbAccountId, kbId, agentName, selectedAlwaysLoadKbIds.includes(kbId));
          if (response?.errors?.length > 0) {
            remarkError++;
            firstErrorMessage = firstErrorMessage || response.errors[0]?.message || '';
          } else {
            remarkSuccess++;
          }
        } catch (error) {
          console.error('Error updating always load for KB:', kbId, error);
          remarkError++;
        }
      }

      for (const kbId of toUnmap) {
        try {
          const response = await apiKnowledgeBase.unmapKnowledgeBaseFromAgent(kbAccountId, kbId, agentName);
          if (response?.errors?.length > 0) {
            unmapError++;
          } else {
            unmapSuccess++;
          }
        } catch (error) {
          console.error('Error unmapping KB:', kbId, error);
          unmapError++;
        }
      }

      const successParts = [];
      if (mapSuccess > 0) {
        successParts.push(`${mapSuccess} added`);
      }
      if (unmapSuccess > 0) {
        successParts.push(`${unmapSuccess} removed`);
      }
      if (remarkSuccess > 0) {
        successParts.push(`${remarkSuccess} always-load updated`);
      }
      if (successParts.length > 0) {
        snackbar.success(`Knowledge bases updated: ${successParts.join(', ')}`);
      }

      const errorTotal = mapError + unmapError + remarkError;
      if (errorTotal > 0) {
        snackbar.error(`Failed to update ${errorTotal} knowledge base(s)`, firstErrorMessage ? { description: firstErrorMessage } : undefined);
      }
    } catch (error) {
      console.error('Error saving KB changes:', error);
      snackbar.error('Failed to save knowledge base changes');
    } finally {
      setIsSavingKb(false);
    }
    return true;
  };

  const filteredKbs = !kbSearchTerm.trim()
    ? availableKbs
    : availableKbs.filter(
        (kb) => kb.name?.toLowerCase().includes(kbSearchTerm.toLowerCase()) || kb.description?.toLowerCase().includes(kbSearchTerm.toLowerCase())
      );

  return {
    availableKbs,
    filteredKbs,
    isLoadingKbs,
    isSavingKb,
    kbSearchTerm,
    setKbSearchTerm,
    selectedKbIds,
    alreadyMappedKbIds,
    allAgentsKbIds,
    selectedAlwaysLoadKbIds,
    toAddCount,
    toRemoveCount,
    alwaysLoadChangeCount,
    noChanges,
    load,
    reset,
    toggle,
    toggleAlwaysLoad,
    save,
  };
};

// The list of an account's knowledge bases with the agent's priorities and
// "Always load" marks. Why a skill cannot be always loaded is written in the
// row, not hidden in a tooltip.
// compact leaves out Status and Created By, so the list fits the narrower wizard card.
export const AgentKnowledgeList = ({ priorities, agentName, compact = false }) => {
  const { availableKbs, filteredKbs, isLoadingKbs, kbSearchTerm, setKbSearchTerm, selectedKbIds, alreadyMappedKbIds, allAgentsKbIds } = priorities;

  if (isLoadingKbs) {
    return (
      <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', minHeight: '350px' }}>
        <Loader style={{ position: 'static', height: '100%', width: '100%' }} />
      </Box>
    );
  }
  if (availableKbs.length === 0) {
    return (
      <Box sx={{ display: 'flex', flexDirection: 'column', justifyContent: 'center', alignItems: 'center', minHeight: '350px', gap: ds.space[4] }}>
        <SafeIcon src={DataBaseDark} alt='database' width={48} height={48} style={{ opacity: 0.5 }} />
        <Typography sx={{ textAlign: 'center', color: ds.gray[600], fontSize: ds.text.bodyLg }}>No knowledge bases found.</Typography>
        <Typography sx={{ textAlign: 'center', color: ds.gray[500], fontSize: ds.text.small }}>
          {isOSSDeploymentMode() ? 'Create a knowledge base first.' : 'Create a knowledge base in b-Cortex → Knowledge → Knowledge Base first.'}
        </Typography>
      </Box>
    );
  }
  return (
    <Box sx={{ pt: ds.space[4] }}>
      {/* A mapping is a priority boost, not access (#39919): every agent
          searches all of the account's active knowledge bases, and the ones
          mapped here get reserved space in this agent's results. */}
      <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600], mb: ds.space[3] }}>
        Every agent can use all of this account&apos;s knowledge bases. Prioritized ones get reserved space in this agent&apos;s search results, so a
        specialist runbook is not crowded out by larger knowledge bases.
      </Typography>
      <Typography sx={{ fontSize: ds.text.small, color: ds.gray[600], mb: ds.space[3] }}>
        <strong>Always load</strong> puts a skill&apos;s full text into this agent&apos;s prompt on every run, instead of leaving it to search.
        {QUERY_DELEGATING_AGENTS.includes(agentName) && ' For this agent it applies to the agent that writes the query.'}
      </Typography>
      <ListingLayout id='kb-selection-list'>
        <ListingLayout.Toolbar>
          <SearchInput id='kb-selection-search' label='Search Knowledge Base' value={kbSearchTerm} onChange={(value) => setKbSearchTerm(value)} />
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          <CustomTable
            headers={
              compact
                ? [
                    { name: '', width: '6%' },
                    { name: 'Name', width: '32%' },
                    { name: 'Description', width: '38%' },
                    { name: 'Always load', width: '24%' },
                  ]
                : [
                    { name: '', width: '5%' },
                    { name: 'Name', width: '22%' },
                    { name: 'Description', width: '25%' },
                    { name: 'Always load', width: '20%' },
                    { name: 'Status', width: '12%' },
                    { name: 'Created By', width: '16%' },
                  ]
            }
            tableData={filteredKbs.map((kb) => {
              const isAlreadyMapped = alreadyMappedKbIds.includes(kb.id);
              const isMappedToAllAgents = allAgentsKbIds.includes(kb.id);
              const isSelected = isMappedToAllAgents || selectedKbIds.includes(kb.id);
              // A mark already set on this agent's own link stays visible
              // and can always be cleared, whatever else applies now.
              const isMarked = priorities.selectedAlwaysLoadKbIds.includes(kb.id);
              const alwaysLoadReason = isMarked ? '' : alwaysLoadDisabledReason(kb, { isMappedToAllAgents, isSelected });
              const row = [
                {
                  component: (
                    <Box onClick={(e) => e.stopPropagation()} sx={{ display: 'inline-flex' }}>
                      <Checkbox
                        size='sm'
                        checked={isSelected}
                        disabled={isMappedToAllAgents}
                        onChange={() => priorities.toggle(kb.id)}
                        aria-label={`Select ${kb.name || 'knowledge base'}`}
                      />
                    </Box>
                  ),
                },
                {
                  component: (
                    <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                      <Text value={kb.name} sx={{ fontWeight: ds.weight.medium }} />
                      {isMappedToAllAgents && <Label text='All agents' tone='info' />}
                      {isAlreadyMapped && !isMappedToAllAgents && <Label text='Prioritized' tone='success' />}
                    </Box>
                  ),
                },
                {
                  component: (
                    <Text
                      value={kb.description || '-'}
                      sx={{
                        display: '-webkit-box',
                        WebkitLineClamp: 2,
                        WebkitBoxOrient: 'vertical',
                        overflow: 'hidden',
                      }}
                    />
                  ),
                },
                {
                  component: (
                    <Box onClick={(e) => e.stopPropagation()} sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
                      <Checkbox
                        size='sm'
                        checked={isMarked}
                        disabled={!!alwaysLoadReason}
                        onChange={() => priorities.toggleAlwaysLoad(kb.id)}
                        aria-label={`Always load ${kb.name || 'knowledge base'}`}
                        data-testid={`kb-always-load-${kb.id}`}
                      />
                      {alwaysLoadReason && <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[600] }}>{alwaysLoadReason}</Typography>}
                    </Box>
                  ),
                },
                {
                  // A disabled KB can still be mapped — the mapping is just
                  // dormant until it is switched back on. Say so here, or the
                  // row reads as "active" and the agent silently ignores it.
                  component: kb.enabled === false ? <Label text='disabled' tone='warning' /> : <Label text={kb.status || 'active'} />,
                },
                {
                  component: <Text value={kb.created_by?.display_name || '-'} />,
                },
              ];
              return compact ? row.slice(0, 4) : row;
            })}
            rowsPerPage={10}
            totalRows={filteredKbs.length}
            loading={false}
            id='kb-selection-table'
            onRowClick={(rowData, rowIndex) => {
              const kb = filteredKbs[rowIndex];
              if (!kb) {
                return;
              }
              priorities.toggle(kb.id);
            }}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </Box>
  );
};

AgentKnowledgeList.propTypes = {
  priorities: PropTypes.object.isRequired,
  agentName: PropTypes.string,
  compact: PropTypes.bool,
};
