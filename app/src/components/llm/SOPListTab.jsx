import React, { useCallback, useEffect, useRef, useState } from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import { Stat } from '@ui/Stat';
import { Label } from '@ui/Label';
import { Banner } from '@ui/Banner';
import { Button } from '@ui/Button';
import { Skeleton } from '@ui/Skeleton';
import { EmptyState } from '@ui/EmptyState';
import Tooltip from '@ui/Tooltip';
import CustomTable from '@shared/tables/CustomTable';
import { formatClockCompact } from '@shared/format/Datetime';
import apiKnowledgeBase from '@api1/knowledge-base';
import { hasWriteAccess, isTenantAdmin } from '@lib/auth';
import KBDocumentsModal from '@components/llm/KBDocumentsModal';
import { ds } from '@utils/colors';

// b-Cortex → Knowledge → SOPs (#44658): every SOP in the account's knowledge bases, how much of each the platform
// could run (its coverage, from the latest stored review), and a header that sums them up. A row opens the SOP's plan.

const mutedSx = { fontSize: ds.text.small, color: ds.gray[600] };
const HEADERS = [
  { name: 'SOP' },
  { name: 'Knowledge base' },
  { name: 'Coverage' },
  { name: 'Needs approval' },
  { name: 'No capability' },
  { name: 'No integration' },
  { name: 'Last reviewed' },
];
const NOT_OPENABLE = "This page can't be opened right now: the search index did not return its current id. Try again later.";

// Edit rights as the Knowledge Base tab decides them: an organisation knowledge base belongs to the tenant.
const canEditItem = (item, accountId) => (item.org_kb ? isTenantAdmin() : hasWriteAccess(accountId));

const SOPListTab = ({ accountId }) => {
  const [list, setList] = useState(null);
  const [error, setError] = useState(null);
  const [openItem, setOpenItem] = useState(null);
  // Only the newest request may set the list: switching accounts while one is in flight must not show the old account's SOPs.
  const generation = useRef(0);

  const load = useCallback(async () => {
    const mine = ++generation.current;
    const response = await apiKnowledgeBase.listSOPReviews(accountId);
    if (mine !== generation.current) return;
    if (response.data) {
      setList(response.data);
      setError(null);
    } else {
      // Keep whatever list is already shown: a failed refresh must not replace good data with zeros.
      setError(response.errors?.[0]?.message || 'Could not list the SOPs.');
    }
  }, [accountId]);

  useEffect(() => {
    setList(null);
    setError(null);
    setOpenItem(null);
    if (accountId) load();
  }, [accountId, load]);

  if (!accountId) {
    return <EmptyState title='Pick an account' description='SOPs are listed per account.' />;
  }
  if (list === null) {
    // Nothing to show yet: the error alone on a failed first load, never a zeroed summary that reads as real data.
    return error ? <Banner tone='critical' message={error} /> : <Skeleton size='title' />;
  }

  const { summary, items } = list;
  const open = (item) => item?.document_id && setOpenItem(item);
  const closePlan = () => {
    setOpenItem(null);
    load(); // a review made in the plan shows in the list
  };
  const titleCell = (item) =>
    item.document_id ? (
      <Button tone='link' size='sm' onClick={() => open(item)} data-testid={`sop-list-open-${item.document_ref}`}>
        {item.title}
      </Button>
    ) : (
      <Tooltip title={NOT_OPENABLE} placement='top'>
        <Box component='span' sx={{ color: ds.gray[600], cursor: 'help' }} data-testid={`sop-list-unopenable-${item.document_ref}`}>
          {item.title}
        </Box>
      </Tooltip>
    );
  const count = (item, value) => (item.reviewed ? String(value) : '—');

  return (
    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }} data-testid='sop-list-tab'>
      <Typography sx={mutedSx}>
        Every SOP in this account&apos;s knowledge bases and how much of it the platform could run, from its latest review. Pages appear here once
        marked SOP, classified, or reviewed.
      </Typography>
      <Box sx={{ display: 'flex', gap: ds.space[4], flexWrap: 'wrap' }} data-testid='sop-list-summary'>
        <Stat id='sop-list-total-sops' label='SOPs' value={summary.sops} />
        <Stat
          id='sop-list-average-coverage'
          label='Average coverage'
          value={`${summary.average_coverage}%`}
          sub={`${summary.reviewed} of ${summary.sops} reviewed`}
        />
        <Stat id='sop-list-no-capability' label='Steps with no capability' value={summary.no_capability_steps} />
      </Box>
      {error && <Banner tone='critical' message={error} />}
      {list.truncated && <Banner tone='info' message={`Showing the first ${items.length} SOPs. The totals above count all of them.`} />}
      {items.length === 0 && !error ? (
        <EmptyState
          title='No SOPs yet'
          description='Mark a knowledge base page as SOP, or review one from its Automation plan tab, and it appears here.'
        />
      ) : (
        <CustomTable
          id='sop-list-table'
          headers={HEADERS}
          tableData={items.map((item) => [
            { component: titleCell(item), drilldownQuery: { ref: item.document_ref } },
            { text: item.kb_name },
            {
              component: item.reviewed ? (
                <Typography sx={{ fontSize: ds.text.body }}>{`${item.automatable_percent}%`}</Typography>
              ) : (
                <Label tone='neutral'>Not reviewed</Label>
              ),
            },
            { text: count(item, item.needs_approval) },
            { text: count(item, item.no_capability) },
            { text: count(item, item.no_integration) },
            { text: item.reviewed ? `${formatClockCompact(item.reviewed_at)}${item.reviewed_by ? ` by ${item.reviewed_by}` : ''}` : '—' },
          ])}
          onRowClick={(query) => open(items.find((item) => item.document_ref === query?.ref))}
        />
      )}
      <KBDocumentsModal
        open={Boolean(openItem)}
        onClose={closePlan}
        accountId={accountId}
        kbId={openItem?.kb_id}
        kbName={openItem?.kb_name}
        canEdit={Boolean(openItem) && canEditItem(openItem, accountId)}
        knowledgeBase={
          openItem ? { id: openItem.kb_id, name: openItem.kb_name, kb_type: openItem.kb_type, integration_id: openItem.integration_id } : undefined
        }
        // A manual knowledge base is one document: its modal opens as it is.
        focusDocument={
          openItem && openItem.kb_type !== 'manual'
            ? {
                id: openItem.document_id,
                title: openItem.title,
                url: openItem.url || undefined,
                document_key: openItem.document_key,
                note_category: openItem.note_category,
              }
            : undefined
        }
      />
    </Box>
  );
};

SOPListTab.propTypes = {
  accountId: PropTypes.string,
};

export default SOPListTab;
