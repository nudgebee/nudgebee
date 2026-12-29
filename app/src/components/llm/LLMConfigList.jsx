import React, { useState, useEffect, useCallback, useMemo } from 'react';
import { Stack } from '@mui/material';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import { ListingLayout } from '@ui/ListingLayout';
import Tooltip from '@ui/Tooltip';
import { Chip } from '@ui/Chip';
import { ds } from '@utils/colors';
import { Label } from '@ui/Label';
import FilterDropdown from '@ui/FilterDropdown';
import SearchInput from '@ui/SearchInput';
import RefreshButton from '@shared/buttons/RefreshButton';
import useRefresh from '@hooks/useRefresh';
import CustomTable from '@shared/tables/CustomTable';
import { toast as snackbar } from '@ui/Toast';
import apiIntegrations from '@api1/integrations';
import { parseIntegrationItem } from '@api1/integrations/helpers';

const STATUS_OPTIONS = [
  { label: 'Enabled', value: 'enabled' },
  { label: 'Disabled', value: 'disabled' },
];

const HEADERS = ['Name', 'Account', 'Created By', 'Updated By', 'Status'];

/**
 * Read-only LLM Provider listing inside the Nubi Settings modal. All
 * management actions (add / edit / enable / disable / delete / test) now
 * live on the Admin → Integrations page; this view is purely a quick
 * what's-configured glance with a Banner pointing to the canonical
 * management surface.
 */
const LLMConfigList = ({ stickyTable = false }) => {
  const [integrations, setIntegrations] = useState([]);
  const [loading, setLoading] = useState(false);
  const { beginRequest } = useRefresh();

  const [nameInput, setNameInput] = useState('');
  const [selectedNameFilter, setSelectedNameFilter] = useState('');
  // Default to no status filter — a tenant whose only LLM provider is
  // currently disabled would otherwise land on an empty tab and assume
  // nothing is configured. The status chip on each row already
  // communicates state per-row.
  const [selectedStatusFilter, setSelectedStatusFilter] = useState('');
  const [currentPage, setCurrentPage] = useState(0);
  const [recordsPerPage, setRecordsPerPage] = useState(10);
  const [totalCount, setTotalCount] = useState(0);

  const fetchIntegrations = useCallback(async () => {
    // Paging and both filters are user-driven, so a slow response must not
    // land on top of a newer one.
    const req = beginRequest('llm-integrations');
    setLoading(true);
    try {
      const response = await apiIntegrations.listIntegrations({
        type: 'llm',
        limit: recordsPerPage,
        offset: currentPage * recordsPerPage,
        name: selectedNameFilter || undefined,
        status: selectedStatusFilter || undefined,
      });
      if (req.superseded) return;
      // Fail-closed on GraphQL errors so a partial-data response doesn't
      // show an empty list and mislead the operator into thinking nothing
      // is configured.
      const gqlErrors = response?.data?.errors;
      if (Array.isArray(gqlErrors) && gqlErrors.length > 0) {
        const msg = gqlErrors[0]?.message || 'Failed to load LLM configurations';
        snackbar.error(msg);
        return;
      }
      const rawRows = response?.data?.data?.integrations_list?.rows || [];
      setIntegrations(rawRows.map(parseIntegrationItem));
      setTotalCount(response?.data?.data?.integrations_aggregate?.rows?.[0]?.count || 0);
    } catch (err) {
      if (req.superseded) return;
      // eslint-disable-next-line no-console
      console.error('LLMConfigList: fetch threw', err);
      snackbar.error('Failed to load LLM configurations');
    } finally {
      // Superseded: the newer request owns the flag and will clear it.
      if (!req.superseded) setLoading(false);
    }
  }, [currentPage, recordsPerPage, selectedNameFilter, selectedStatusFilter, beginRequest]);

  useEffect(() => {
    fetchIntegrations();
  }, [fetchIntegrations]);

  // integrations_cloud_accounts comes back as array, object, or null depending
  // on the response shape — normalize before mapping. Each account renders as
  // its own chip in the Account column.
  // The tenant's default LLM provider is recorded as the integration's own
  // default_llm_provider config value.
  const isTenantDefault = (item) =>
    (Array.isArray(item?.integration_config_values) ? item.integration_config_values : []).some(
      (v) => v?.name === 'default_llm_provider' && v?.value === 'true'
    );

  const linkedAccounts = (item) => (Array.isArray(item?.integrations_cloud_accounts) ? item.integrations_cloud_accounts : []);

  // The marker sits on the config's own name rather than in a column, because
  // it is a property of this config, not of any one account it serves: the
  // tenant default, used by every account without its own default.
  const nameCell = (item) => {
    if (!isTenantDefault(item)) {
      return { text: item.name || '-' };
    }
    return {
      component: (
        <Stack direction='row' spacing={0.5} alignItems='center' useFlexGap flexWrap='wrap'>
          <span>{item.name || '-'}</span>
          <Chip size='sm' variant='tag' tone='success'>
            Default
          </Chip>
          <Tooltip title="Accounts that don't have their own default use this config.">
            <InfoOutlinedIcon sx={{ fontSize: ds.text.body, color: ds.gray[500], cursor: 'help' }} />
          </Tooltip>
        </Stack>
      ),
    };
  };

  const accountChips = (item) => {
    const linked = linkedAccounts(item).filter((d) => d?.cloud_account_name);
    if (linked.length === 0) {
      // No accounts: every account in the organisation can use it.
      return (
        <Chip size='sm' variant='tag' tone='info'>
          Organisation
        </Chip>
      );
    }
    return (
      <Stack direction='row' spacing={0.5} useFlexGap flexWrap='wrap'>
        {linked.map((acc, i) => (
          <Chip key={`${acc.cloud_account_name}-${i}`} size='sm' variant='tag' tone='neutral'>
            {acc.cloud_account_name}
          </Chip>
        ))}
      </Stack>
    );
  };

  const tableData = useMemo(
    () =>
      integrations.map((item) => [
        nameCell(item),
        { component: accountChips(item) },
        { text: item?.created_by_display_name || '-' },
        { text: item?.updated_by_display_name || '-' },
        { component: <Label text={item.status || '-'} /> },
      ]),
    [integrations]
  );

  const selectedStatusOption = STATUS_OPTIONS.find((o) => o.value === selectedStatusFilter) ?? null;

  return (
    <>
      <ListingLayout id='llm-config-list'>
        <ListingLayout.Toolbar actions={<RefreshButton id='llm-config-refresh' onRefresh={fetchIntegrations} loading={loading} />}>
          <Stack direction='row' alignItems='center' spacing={1}>
            <FilterDropdown
              id='llm-config-status-filter'
              label='Status'
              options={STATUS_OPTIONS}
              value={selectedStatusOption}
              onSelect={(_e, item) => {
                setSelectedStatusFilter(item?.value || '');
                setCurrentPage(0);
              }}
            />
            <SearchInput
              id='llm-config-name-search'
              value={nameInput}
              onChange={(next) => {
                setNameInput((prev) => {
                  if (prev.trim() !== '' && next.trim() === '') {
                    setSelectedNameFilter('');
                    setCurrentPage(0);
                  }
                  return next;
                });
              }}
              onEnterPress={() => {
                setSelectedNameFilter(nameInput);
                setCurrentPage(0);
              }}
              onClear={() => {
                setNameInput('');
                setSelectedNameFilter('');
                setCurrentPage(0);
              }}
              label='Enter Name'
            />
          </Stack>
        </ListingLayout.Toolbar>
        <ListingLayout.Body>
          <CustomTable
            id='llm-config'
            loading={loading}
            tableData={tableData}
            headers={HEADERS}
            totalRows={totalCount}
            rowsPerPage={recordsPerPage}
            pageNumber={currentPage + 1}
            onPageChange={(page, limit) => {
              setCurrentPage(page - 1);
              setRecordsPerPage(limit);
            }}
            stickyHeader={stickyTable}
            sx={stickyTable ? { maxHeight: 'calc(90vh - 340px)', overflowY: 'auto' } : undefined}
          />
        </ListingLayout.Body>
      </ListingLayout>
    </>
  );
};

export default LLMConfigList;
