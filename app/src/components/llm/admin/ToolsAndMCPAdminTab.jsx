import { useState } from 'react';
import { Box } from '@mui/material';
import { ToggleGroup } from '@ui/ToggleGroup';
import { Banner } from '@ui/Banner';
import ListTools from '@components/llm/ListTools';
import AutomationToolsList from '@components/llm/AutomationToolsList';
import MCPConfigList from '@components/llm/MCPConfigList';
import AdminAccountFilter from './AdminAccountFilter';
import useAdminAction from '@components/user-management/useAdminAction';
import { ds } from '@utils/colors';
import { toAssistantLabel, useBrandingConfig } from '@hooks/useTenantBranding';

/**
 * Admin → AI & Tools → Tools & MCP. Merges ListTools (self-fetches via
 * accountId, tenant-wide when unset) with MCPConfigList (tenant-wide only,
 * no accountId — same read-only listing Settings' old LLMModelConfigurationTab
 * mounted, both now deleted, docs/ia-consolidation-plan.md). The account
 * filter only affects the Tools sub-view. MCP Servers carries the same
 * read-only banner LLMModelConfigurationTab's own MCP sub-tab did — Providers'
 * equivalent is the LLM one, restored when Providers got its own tab; this one
 * was missed in the initial move and is restored here.
 */
const ToolsAndMCPAdminTab = ({ stickyTable = false }) => {
  const assistant = toAssistantLabel(useBrandingConfig().assistantName);
  const [activeSubTab, setActiveSubTab] = useState('tools');
  const [accountId, setAccountId] = useState('');

  // Overview's "N MCPs" chip deep-links here with ?action=tools-mcp-servers so it
  // lands on the MCP Servers sub-view instead of the Tools default.
  useAdminAction('tools-mcp-servers', () => setActiveSubTab('mcp'));

  return (
    <Box>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[3], mb: ds.space[3], flexWrap: 'wrap', justifyContent: 'space-between' }}>
        <ToggleGroup
          selection='single'
          options={[
            { value: 'tools', label: 'Tools' },
            { value: 'mcp', label: 'MCP Servers' },
            { value: 'automations', label: 'Automations' },
          ]}
          value={activeSubTab}
          onChange={(next) => setActiveSubTab(next)}
          size='md'
          ariaLabel='Tools & MCP'
        />
        {activeSubTab === 'tools' && <AdminAccountFilter value={accountId} onChange={setAccountId} />}
        {activeSubTab === 'mcp' && (
          <Box sx={{ width: '50%', minWidth: 0 }}>
            <Banner
              tone='info'
              surface='section'
              actionsPlacement='inline'
              message={
                <>
                  Choose which tools need approval here with <strong>Manage</strong>. Add or edit <strong>MCP Servers</strong> from{' '}
                  <strong>Admin → Integrations → MCP</strong>.
                </>
              }
              actions={[{ label: 'Manage in Integrations', onClick: () => window.open('/accounts/account-form?cloudProvider=mcp', '_blank') }]}
            />
          </Box>
        )}
        {activeSubTab === 'automations' && (
          <Box sx={{ width: '50%', minWidth: 0 }}>
            <Banner
              tone='info'
              surface='section'
              actionsPlacement='inline'
              message={
                <>
                  Automations {assistant} can run as tools, and whether each asks first. <strong>Manage</strong> changes both; the AI description and
                  trigger are edited in the <strong>automation</strong> itself.
                </>
              }
              actions={[{ label: 'Open Automations', onClick: () => window.open('/automation', '_blank') }]}
            />
          </Box>
        )}
      </Box>
      {activeSubTab === 'tools' && <ListTools accountId={accountId} stickyTable={stickyTable} />}
      {activeSubTab === 'mcp' && <MCPConfigList stickyTable={stickyTable} />}
      {activeSubTab === 'automations' && <AutomationToolsList stickyTable={stickyTable} />}
    </Box>
  );
};

export default ToolsAndMCPAdminTab;
