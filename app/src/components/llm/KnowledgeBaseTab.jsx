import { useEffect, useMemo, useState, useRef } from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import { Banner } from '@ui/Banner';
import { Label } from '@ui/Label';
import { Switch } from '@ui/Switch';
import { Chip } from '@ui/Chip';
import CustomTable from '@shared/tables/CustomTable';
import { Input } from '@ui/Input';
import { Select } from '@ui/Select';
import Tooltip from '@ui/Tooltip';
import HistoryIcon from '@mui/icons-material/History';
import RefreshIcon from '@mui/icons-material/Refresh';
import PeopleOutlineIcon from '@mui/icons-material/PeopleOutline';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import apiKnowledgeBase, { KB_AGENT_WILDCARD } from '@api1/knowledge-base';
import apiAskNudgebee from '@api1/ask-nudgebee';
import apiKubernetes from '@api1/kubernetes';
import Loader from '@shared/Loader';
import { toast as snackbar } from '@ui/Toast';
import { Button } from '@ui/Button';
import { EmptyState } from '@ui/EmptyState';
import ThreeDotsMenu from '@ui/ThreeDotsMenu';
import { Modal } from '@ui/Modal';
import { EditIcon, DeleteIconRed as deleteIcon, serviceNowIcon, jiraIcon, ManualTriggerIconBlue } from '@assets';
import { hasWriteAccess, isTenantAdmin } from '@lib/auth';
import { ds } from '@utils/colors';
import SafeIcon from '@shared/icons/SafeIcon';
import { Card } from '@ui/Card';
import Tabs from '@shared/navigation/Tabs';
import { MemoryTable } from '@components/llm/MemoryTable';
import ScopeChip from '@components/llm/ScopeChip';
import KnowledgePolicySettings from '@components/llm/KnowledgePolicySettings';
import { formatTrigger, formatDuration, formatDocuments } from '@components/llm/kbLoadHistoryFormat';
import { isKbRetriggerDisabled } from '@components/llm/kbRetrigger';
import KBDocumentsModal from '@components/llm/KBDocumentsModal';
import KnowledgeBaseFormModal from '@components/llm/KnowledgeBaseFormModal';
import { CODE_AGENT_NAME, TOOL_INSTRUCTIONS_PRESET } from '@components/llm/toolInstructionsPreset';
import KnowledgeBaseSharingModal from '@components/llm/KnowledgeBaseSharingModal';
import SkillSourcesSection, { SkillDetailsModal, shortCommit } from '@components/llm/SkillSourcesSection';

// Context-tag options are built from the account's real resources: Service = k8s
// workloads, Namespace = k8s namespaces. The full "Group: value" string is what
// gets stored in the note's context_tags. (Cluster is the account itself, so it's
// dropped; Database is a follow-up.)
const buildContextTagOptions = ({ services = [], namespaces = [] }) => [
  ...services.map((value) => ({ value: `service: ${value}`, label: value, group: 'Service' })),
  ...namespaces.map((value) => ({ value: `namespace: ${value}`, label: value, group: 'Namespace' })),
];

const formatExactDate = (dateString) => {
  if (!dateString) return '-';
  return new Date(dateString).toLocaleDateString('en-US', {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  });
};

const formatDate = (dateString) => {
  if (!dateString) {
    return '-';
  }
  const date = new Date(dateString);
  const now = new Date();
  const diffMs = now - date;
  const diffMins = Math.floor(diffMs / 60000);
  const diffHours = Math.floor(diffMins / 60);
  const diffDays = Math.floor(diffHours / 24);

  if (diffMins < 1) return 'just now';
  if (diffMins < 60) return `${diffMins}m ago`;
  if (diffHours < 24) return `${diffHours}h ago`;
  if (diffDays < 7) return `${diffDays}d ago`;

  return date.toLocaleDateString('en-US', { year: 'numeric', month: 'short', day: 'numeric' });
};

// Integration logo for a KB row/card, based on its source.
const getIntegrationLogo = (knowledgeBase) => {
  if (knowledgeBase.kb_type === 'manual') {
    return ManualTriggerIconBlue;
  }
  if (!knowledgeBase.kb_source) {
    return null;
  }
  switch (knowledgeBase.kb_source) {
    case 'servicenow':
      return serviceNowIcon;
    case 'confluence':
      return jiraIcon;
    default:
      return null;
  }
};

// Status → Label tone mapping.
const getKbStatusTone = (status) =>
  status === 'active' ? 'success' : status === 'processing' ? 'warning' : status === 'error' ? 'critical' : 'neutral';

// Three-dots menu items for a KB (retrigger / history / delete), gated by type + access.
// `options.offForAll` adds "Turn off for all accounts" (an organisation KB seen
// from one account, by a tenant admin); `options.sharing` adds "Who can use it"
// (an integration's organisation KB, for a tenant admin, #40605);
// `options.noHistory` drops Load History where there is no account to read it in.
// A skill synced from a skill source (source_id) gets "Skill details", and can
// only be deleted once its source no longer has it (archived).
const getKbMenuItems = (knowledgeBase, hasAccess, options = {}) => [
  // Retrigger for every KB: a user-created KB has no source to re-sync, but its
  // stored content still needs re-embedding when its vectors are lost or the
  // way content is indexed changes.
  {
    label: 'Retrigger',
    value: 'retrigger',
    icon: RefreshIcon,
    disabled: isKbRetriggerDisabled(knowledgeBase, hasAccess),
  },
  ...(options.noHistory
    ? []
    : [
        {
          label: 'Load History',
          value: 'history',
          icon: HistoryIcon,
        },
      ]),
  ...(options.sharing ? [{ label: 'Who can use it', value: 'sharing', icon: PeopleOutlineIcon }] : []),
  ...(options.offForAll ? [{ label: 'Turn off for all accounts', value: 'off_for_all', icon: RefreshIcon }] : []),
  ...(knowledgeBase.source_id ? [{ label: 'Skill details', value: 'skill_details', icon: InfoOutlinedIcon }] : []),
  // Delete: manual KBs, or archived integration KBs (their integration is
  // disabled, so the sync won't recreate the row). A synced skill only once
  // archived: the backend refuses otherwise, and the next sync would bring it back.
  ...((knowledgeBase.kb_type === 'manual' && !knowledgeBase.source_id) || knowledgeBase.status === 'archived'
    ? [
        {
          label: 'Delete',
          value: 'delete',
          icon: deleteIcon,
          disabled: !hasAccess,
        },
      ]
    : []),
];

// Source lifecycle is separate from the user's permission to retrieve this KB.
const KbStatusLabel = ({ knowledgeBase }) => {
  // error_message on an *active* KB is not a failure: the load succeeded but
  // left something out (pages or figures over the ingest caps, figures no
  // vision model could read). Saying "Ready" there would hide a partial index,
  // so it gets its own label. The backend clears the column on a clean load.
  const indexedWithGaps = knowledgeBase.status === 'active' && !!knowledgeBase.error_message;
  const labels = { active: 'Ready', processing: 'Syncing', error: 'Sync failed', archived: 'Source unavailable' };
  const explanation = indexedWithGaps
    ? `${knowledgeBase.error_message} Everything that was indexed is retrievable.`
    : knowledgeBase.status === 'archived'
    ? 'This source is no longer eligible for knowledge sync. Check the integration, account connection, and knowledge sync settings. Stored content is retained but cannot be retrieved, even when Use in answers is on.'
    : knowledgeBase.status === 'error'
    ? `${
        knowledgeBase.error_message || 'The latest sync failed.'
      } Previously indexed content may still appear in search; direct skill loading requires Ready.`
    : knowledgeBase.status === 'processing'
    ? 'Sync is in progress. Previously indexed content may still appear in search; direct skill loading requires Ready.'
    : 'Content is ready. Use in answers, retrieval mode, and agent access determine whether it is retrieved.';
  return (
    <Tooltip title={explanation} placement='top'>
      <Box component='span' sx={{ display: 'inline-flex', cursor: 'help' }}>
        <Label
          text={indexedWithGaps ? 'Ready with gaps' : labels[knowledgeBase.status] || knowledgeBase.status}
          tone={indexedWithGaps ? 'warning' : getKbStatusTone(knowledgeBase.status)}
        />
      </Box>
    </Tooltip>
  );
};
KbStatusLabel.propTypes = { knowledgeBase: PropTypes.object };

// Edit button (manual KBs) + three-dots menu — shared by the card and table views.
const KnowledgeBaseActions = ({
  knowledgeBase,
  onEdit,
  onDelete,
  onRetrigger,
  onViewHistory,
  onTurnOffForAll,
  onSharing,
  onSkillDetails,
  hasAccess,
  menuOptions,
}) => {
  const handleMenuClick = (item) => {
    if (item.value === 'skill_details') {
      onSkillDetails(knowledgeBase);
      return;
    }
    if (item.value === 'off_for_all') {
      onTurnOffForAll(knowledgeBase);
      return;
    }
    if (item.value === 'sharing') {
      onSharing(knowledgeBase);
      return;
    }
    if (item.value === 'edit') {
      onEdit(knowledgeBase);
    } else if (item.value === 'delete') {
      onDelete(knowledgeBase);
    } else if (item.value === 'retrigger') {
      onRetrigger(knowledgeBase);
    } else if (item.value === 'history') {
      onViewHistory(knowledgeBase);
    }
  };

  return (
    <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space.mul(0, 3), flexShrink: 0 }}>
      {/* A synced skill's content and scope come from its skill source. */}
      {hasAccess && knowledgeBase.kb_type === 'manual' && !knowledgeBase.source_id && (
        <Button
          tone='ghost'
          size='sm'
          icon={<SafeIcon src={EditIcon} alt='Edit' width={14} height={14} />}
          onClick={() => onEdit(knowledgeBase)}
          aria-label='Edit knowledge base'
        />
      )}
      <ThreeDotsMenu
        menuItems={getKbMenuItems(knowledgeBase, hasAccess, menuOptions)}
        data={knowledgeBase}
        onMenuClick={handleMenuClick}
        sx={{ p: ds.space[1], '& .MuiSvgIcon-root': { fontSize: 'var(--ds-text-title)' } }}
      />
    </Box>
  );
};
KnowledgeBaseActions.propTypes = {
  knowledgeBase: PropTypes.object,
  onEdit: PropTypes.func,
  onDelete: PropTypes.func,
  onRetrigger: PropTypes.func,
  onViewHistory: PropTypes.func,
  onTurnOffForAll: PropTypes.func,
  onSharing: PropTypes.func,
  onSkillDetails: PropTypes.func,
  hasAccess: PropTypes.bool,
  menuOptions: PropTypes.shape({ offForAll: PropTypes.bool, sharing: PropTypes.bool, noHistory: PropTypes.bool }),
};

const statusTone = (status) => {
  switch (status) {
    case 'success':
      return 'success';
    case 'failure':
      return 'critical';
    case 'partial':
      return 'warning';
    default:
      return 'neutral';
  }
};

const KBLoadHistoryModal = ({ open, onClose, accountId, kbId, kbName }) => {
  const [history, setHistory] = useState([]);
  const [loading, setLoading] = useState(false);

  useEffect(() => {
    if (open && kbId) {
      // Guard against a stale response overwriting fresh data when `kbId`
      // changes (or the modal closes) while a request is still in flight.
      let active = true;
      setLoading(true);
      apiKnowledgeBase
        .getKBLoadHistory(accountId, kbId)
        .then((response) => {
          if (active) setHistory(response.data || []);
        })
        .catch(() => {
          if (active) setHistory([]);
        })
        .finally(() => {
          if (active) setLoading(false);
        });
      return () => {
        active = false;
      };
    }
  }, [open, kbId, accountId]);

  return (
    <Modal open={open} handleClose={onClose} title={`Load History: ${kbName || ''}`} width='md'>
      <Box sx={{ padding: ds.space[4] }}>
        {loading ? (
          <Loader />
        ) : history.length === 0 ? (
          <Typography sx={{ fontSize: 'var(--ds-text-body)', color: 'var(--ds-gray-500)', textAlign: 'center', py: ds.space[6] }}>
            No load history found
          </Typography>
        ) : (
          <CustomTable
            headers={[
              { name: 'Date' },
              { name: 'Trigger' },
              { name: 'Status' },
              {
                // Not "Documents": ingestion splits a long document into
                // several chunks so the reranker can score all of it, and this
                // ledger counts what was embedded — chunks. The KB's own Docs
                // column and its drilldown stay in documents.
                name: 'Chunks',
                info: 'Embedding units. A long document is split into several chunks so retrieval can score all of it, so this counts chunks, not documents. Shown as embedded / submitted when a load did not embed everything it scraped.',
              },
              { name: 'Duration' },
              { name: 'Error' },
            ]}
            tableData={history.map((entry) => [
              { text: formatDate(entry.created_at) },
              { text: formatTrigger(entry) },
              { component: <Label text={entry.request_status} tone={statusTone(entry.request_status)} /> },
              { text: formatDocuments(entry) },
              { text: formatDuration(entry.load_duration_seconds) },
              { text: entry.error_message || '-' },
            ])}
            rowsPerPage={history.length}
            totalRows={history.length}
          />
        )}
      </Box>
    </Modal>
  );
};

KBLoadHistoryModal.propTypes = {
  open: PropTypes.bool.isRequired,
  onClose: PropTypes.func.isRequired,
  accountId: PropTypes.string.isRequired,
  kbId: PropTypes.string,
  kbName: PropTypes.string,
};

// Names a list of knowledge bases for a one-line summary, capped so an account
// with dozens of KBs doesn't render a wall of text (a real dev account returned
// 29). The full list is available via tooltip at the call site.
const KB_NAME_LIST_CAP = 5;
const formatKBNameList = (kbs, cap = KB_NAME_LIST_CAP) => {
  const names = kbs.map((kb) => kb.name);
  if (names.length <= cap) return names.join(', ');
  return `${names.slice(0, cap).join(', ')} +${names.length - cap} more`;
};

// Test retrieval panel — runs the real KB pre-step for a question and reports
// what an agent would actually receive.
//
// Deliberately reports the pre-step's ACTUAL rules, not a score threshold: the
// relative cutoff was removed from retrieveRelevantKB because cosine scores
// cluster in a narrow high band (0.839-0.852) and it could never drop anything.
// Relevance is decided upstream by rag-server's cross-encoder, which simply
// doesn't return sub-threshold documents. The only drop the pre-step performs
// is fail-closed on documents no knowledge base in scope owns.
const TestRetrievalPanel = ({
  accountId,
  knowledgeBases = [],
  knowledgeBasesLoading = false,
  query,
  onQueryChange,
  kbId,
  onKbChange,
  onRun,
  running,
  result,
  error,
}) => {
  // Match retrieval eligibility: only active, enabled sources can contribute.
  const kbOptions = useMemo(
    () => [
      { value: '', label: 'All knowledge bases' },
      ...knowledgeBases
        .filter(
          (kb) =>
            kb.status === 'active' &&
            kb.enabled !== false &&
            !kb.switched_off &&
            // Organisation KBs (no account_id) are retrievable in every account that lists them.
            (!accountId || kb.account_id === accountId || !kb.account_id)
        )
        .map((kb) => ({
          value: kb.id,
          label: accountId ? kb.name : `${kb.name} — ${kb.account_name || kb.account_id || (kb.visibility ? 'Organisation' : 'Unknown connection')}`,
        })),
    ],
    [knowledgeBases, accountId]
  );
  const scopedKB = kbId ? knowledgeBases.find((kb) => kb.id === kbId) : null;

  // Split by ELIGIBILITY first. An archived KB, one whose load failed and left
  // it in "error", and one the user has switched off are all skipped by
  // attribution for every question — listing any of them as "contributed
  // nothing" would imply it had a chance and lost.
  const candidates = result?.candidates || [];
  const unmatched = candidates.filter((kb) => kb.eligible && !kb.matched);
  const ineligible = candidates.filter((kb) => !kb.eligible);
  const archivedCount = ineligible.filter((kb) => kb.status === 'archived').length;
  const erroredCount = ineligible.filter((kb) => kb.status === 'error').length;
  // Called out separately from the load failures: this one is a one-click fix.
  const disabledCount = ineligible.filter((kb) => kb.enabled === false).length;

  return (
    <Card elevation='flat' sx={{ mt: ds.space[2], py: ds.space[4], px: ds.space.mul(1, 5) }}>
      <Typography
        sx={{
          fontSize: 'var(--ds-text-body)',
          fontWeight: 'var(--ds-font-weight-semibold)',
          fontFamily: 'var(--ds-font-display)',
          color: 'var(--ds-gray-700)',
        }}
      >
        Test retrieval
      </Typography>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], mt: ds.space[1] }}>
        <Typography sx={{ fontSize: 'var(--ds-text-small)' }}>Connection</Typography>
        <ScopeChip accountId={accountId} />
      </Box>
      <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)', mt: ds.space[1] }}>
        Ask a question the way an agent would receive it. This runs the real retrieval step and shows which documents would reach the agent — and
        which are dropped because no knowledge base in scope owns them. Pick a single knowledge base to ask whether that one answers the question.
      </Typography>

      <Box sx={{ display: 'flex', alignItems: 'flex-end', gap: ds.space[3], mt: ds.space[4], flexWrap: 'wrap' }}>
        <Box sx={{ minWidth: '240px' }}>
          {/* Select/Input 'sm' and Button 'md' are all 32px in the DS size
              tokens — the only combination where the three line up exactly. */}
          <Select
            size='sm'
            label='Knowledge base'
            value={kbId}
            onChange={onKbChange}
            options={kbOptions}
            loading={knowledgeBasesLoading}
            placeholder='All knowledge bases'
          />
        </Box>
        <Box sx={{ flex: 1, minWidth: '280px' }}>
          <Input
            size='sm'
            label='Question'
            value={query}
            onChange={onQueryChange}
            placeholder='e.g. auth-svc is throwing 5xx after a deploy, safe to restart?'
            onKeyDown={(e) => {
              if (e.key === 'Enter') onRun();
            }}
          />
        </Box>
        <Button tone='primary' size='md' onClick={onRun} loading={running} disabled={!query.trim()}>
          Run
        </Button>
      </Box>

      {error && (
        <Box sx={{ mt: ds.space[3] }}>
          <Banner tone='critical' message={error} />
        </Box>
      )}

      {result?.timed_out && (
        <Box sx={{ mt: ds.space[3] }}>
          <Banner
            tone='warning'
            message='Retrieval timed out. In a real request the agent would run with no knowledge base content at all (the pre-step fails open).'
          />
        </Box>
      )}

      {result && !result.timed_out && (
        <Box sx={{ mt: ds.space[4] }}>
          <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)', mb: ds.space[2] }}>
            {`Retrieved ${result.retrieved} of a possible ${result.top_k} · ${result.injected} injected · ${result.dropped} dropped`}
          </Typography>

          {/* A single-KB search removes the competition that decides real
              retrieval: normally every knowledge base contends for the same
              top_k slots, so winning here is not the same as reaching an agent. */}
          {scopedKB && (
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', mb: ds.space[2] }}>
              {`Searched only "${scopedKB.name}". In a real request every knowledge base competes for the same ${result.top_k} slots, so a match here does not on its own mean an agent receives it.`}
            </Typography>
          )}

          {(result.documents || []).length === 0 && (
            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)' }}>
              Nothing was returned for this question. The relevance threshold is applied upstream, so an empty result means no document was judged
              relevant — not that retrieval failed.
            </Typography>
          )}

          {(result.documents || []).map((doc) => (
            <Box
              key={`${doc.rank}-${doc.url || doc.subject}`}
              sx={{
                display: 'flex',
                alignItems: 'center',
                gap: ds.space[3],
                px: ds.space[3],
                py: ds.space[2],
                mb: ds.space[2],
                border: '1px solid var(--ds-gray-300)',
                borderRadius: ds.radius.md,
                backgroundColor: doc.injected ? 'transparent' : 'var(--ds-background-200)',
              }}
            >
              <Typography
                sx={{
                  fontFamily: 'var(--ds-font-mono)',
                  fontSize: 'var(--ds-text-caption)',
                  color: 'var(--ds-gray-600)',
                  flexShrink: 0,
                }}
              >
                {Number(doc.score).toFixed(2)}
              </Typography>
              <Box sx={{ minWidth: 0, flex: 1 }}>
                <Typography
                  sx={{
                    fontSize: 'var(--ds-text-small)',
                    color: 'var(--ds-gray-700)',
                    overflow: 'hidden',
                    textOverflow: 'ellipsis',
                    whiteSpace: 'nowrap',
                  }}
                >
                  {doc.subject || '(untitled document)'}
                </Typography>
                <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)' }}>
                  {doc.kb_name || doc.source || 'Not owned by a knowledge base'}
                </Typography>
              </Box>
              {doc.injected ? (
                <Label text='Injected' tone='success' />
              ) : (
                <Tooltip title={doc.drop_reason || 'Dropped before the prompt.'}>
                  <Box sx={{ display: 'inline-flex' }}>
                    <Label text='Dropped' tone='warning' />
                  </Box>
                </Tooltip>
              )}
            </Box>
          ))}

          {unmatched.length > 0 && (
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', mt: ds.space[2] }}>
              {`In scope but contributed nothing to this question: ${formatKBNameList(unmatched)}`}
            </Typography>
          )}

          {ineligible.length > 0 && (
            <Tooltip title={formatKBNameList(ineligible, ineligible.length)}>
              <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', mt: ds.space[1], width: 'fit-content' }}>
                {`${ineligible.length} knowledge base${ineligible.length === 1 ? '' : 's'} could not contribute to any question${
                  archivedCount > 0 || erroredCount > 0 || disabledCount > 0
                    ? ` (${[
                        erroredCount > 0 ? `${erroredCount} failed to load` : '',
                        archivedCount > 0 ? `${archivedCount} source unavailable` : '',
                        disabledCount > 0 ? `${disabledCount} switched off` : '',
                      ]
                        .filter(Boolean)
                        .join(', ')})`
                    : ''
                }.`}
              </Typography>
            </Tooltip>
          )}
        </Box>
      )}
    </Card>
  );
};

TestRetrievalPanel.propTypes = {
  accountId: PropTypes.string,
  knowledgeBases: PropTypes.array,
  knowledgeBasesLoading: PropTypes.bool,
  query: PropTypes.string,
  onQueryChange: PropTypes.func,
  kbId: PropTypes.string,
  onKbChange: PropTypes.func,
  onRun: PropTypes.func,
  running: PropTypes.bool,
  result: PropTypes.object,
  error: PropTypes.string,
};

const KnowledgeBaseTab = ({ accountId, focusKbId = null }) => {
  // Tenant-wide mode: when no accountId is in scope (b-Cortex opened from
  // the global sidebar where the page has no current account), fetch every
  // KB the caller can read across the tenant. The backend handler routes
  // empty account_id to a tenant-wide read and row-filters by
  // HasAccountAccess. Create and the account-level settings stay hidden;
  // a row's actions run against the one account it belongs to.
  const isTenantWide = !accountId;
  const tenantAdmin = isTenantAdmin();
  // Organisation KBs belong to the tenant: no account_id, and visibility says
  // which accounts see them. Writes to one go through its owner (empty
  // account_id) and need a tenant admin; in an account's view its switch is
  // that account's own on/off (switched_off), not the KB's.
  // An integration's knowledge base is one of these too (#40605).
  const isOrgKb = (kb) => Boolean(kb) && !kb.account_id && Boolean(kb.visibility) && kb.visibility !== 'account';
  const kbAccountId = (kb) => {
    if (isOrgKb(kb)) return '';
    if (!isTenantWide) return accountId;
    if (!kb) return '';
    return kb.account_id || '';
  };
  const canWriteKb = (kb) => (isOrgKb(kb) ? tenantAdmin : Boolean(kbAccountId(kb)) && hasWriteAccess(kbAccountId(kb)));
  // Reads (load history, documents) of an organisation KB go through the
  // account viewing it; the tenant-wide view has none.
  const kbReadAccountId = (kb) => (isOrgKb(kb) ? accountId || '' : kbAccountId(kb));
  // The account the create/edit form works in: the page's, or in tenant-wide
  // mode the account of the KB being edited (set by handleEdit).
  const [editAccountId, setEditAccountId] = useState('');
  // For a selected-accounts KB being edited: the accounts it is shared with.
  const [formScopeAccountIds, setFormScopeAccountIds] = useState([]);
  const formAccountId = isTenantWide ? editAccountId : accountId;
  const [loading, setLoading] = useState(true);
  const [submitting, setSubmitting] = useState(false);
  const [knowledgeBases, setKnowledgeBases] = useState([]);
  const [error, setError] = useState(null);
  const [formModalOpen, setFormModalOpen] = useState(false);
  // Set while the form was opened from "Add tool instructions".
  const [formPreset, setFormPreset] = useState(null);
  const [deleteModalOpen, setDeleteModalOpen] = useState(false);
  const [selectedKnowledgeBase, setSelectedKnowledgeBase] = useState(null);
  const [historyModalOpen, setHistoryModalOpen] = useState(false);
  const [historyKB, setHistoryKB] = useState(null);
  const [documentsKB, setDocumentsKB] = useState(null);
  const [sharingKB, setSharingKB] = useState(null);
  const [skillDetailsKB, setSkillDetailsKB] = useState(null);
  // Skill sources (tenant admins): the section lists them, and synced rows look
  // their repository up by source_id.
  const [skillSources, setSkillSources] = useState([]);
  const [skillSourcesLoading, setSkillSourcesLoading] = useState(false);
  const [activeTab, setActiveTab] = useState('manual');
  const [agents, setAgents] = useState([]);
  const [agentsLoading, setAgentsLoading] = useState(false);
  const [tools, setTools] = useState([]);
  const [toolsLoading, setToolsLoading] = useState(false);
  const [contextTagOptions, setContextTagOptions] = useState([]);
  const [contextTagsLoading, setContextTagsLoading] = useState(false);
  // agent ids the KB being edited is already mapped to; [KB_AGENT_WILDCARD] means
  // all agents. Fetched before the modal opens so the picker never flips under
  // the user mid-edit.
  const [formAgentIds, setFormAgentIds] = useState([]);
  // Ids whose enable/disable request is in flight, so only that row's switch
  // shows a spinner instead of blocking the whole table on `submitting`.
  const [togglingEnabledIds, setTogglingEnabledIds] = useState([]);
  // Refs mirror the two pieces of state fetchKnowledgeBases needs to read: it is
  // re-created every render and captured by long-lived timers, so reading the
  // state directly would give it whichever render's values the interval closed
  // over rather than the current ones.
  const togglingEnabledIdsRef = useRef(togglingEnabledIds);
  togglingEnabledIdsRef.current = togglingEnabledIds;
  const knowledgeBasesRef = useRef([]);
  knowledgeBasesRef.current = knowledgeBases;

  // Test retrieval — runs the real KB pre-step for a question so an operator can
  // see what an agent would actually receive, without asking the agent anything.
  const [retrievalOpen, setRetrievalOpen] = useState(false);
  const [retrievalQuery, setRetrievalQuery] = useState('');
  const [retrievalKbId, setRetrievalKbId] = useState('');
  const [retrievalRunning, setRetrievalRunning] = useState(false);
  const [retrievalResult, setRetrievalResult] = useState(null);
  const [retrievalError, setRetrievalError] = useState(null);
  const retrievalRequestRef = useRef(0);

  useEffect(() => {
    retrievalRequestRef.current += 1;
    setRetrievalKbId('');
    setRetrievalResult(null);
    setRetrievalError(null);
    setRetrievalRunning(false);
  }, [accountId]);

  useEffect(() => {
    if (retrievalKbId && !knowledgeBases.some((kb) => kb.id === retrievalKbId && kb.status === 'active' && kb.enabled !== false)) {
      retrievalRequestRef.current += 1;
      setRetrievalKbId('');
      setRetrievalResult(null);
      setRetrievalRunning(false);
    }
  }, [knowledgeBases, retrievalKbId]);

  // Create and the account-level settings need the page's account, so they
  // stay hidden in tenant-wide mode. Row actions use canWriteKb instead.
  const hasAccess = !isTenantWide && hasWriteAccess(accountId);
  // Tenant admins can also add organisation KBs from the tenant-wide view.
  const canCreate = hasAccess || (isTenantWide && tenantAdmin);
  // "Who can use it" choices in the form, for tenant admins only. "This
  // account" is the page's account, or in the tenant-wide view the account of
  // the KB being edited; with no account (a tenant-wide create, or an
  // organisation KB edited there) only the organisation scopes are offered.
  const formScopeOptions = tenantAdmin
    ? [
        ...(formAccountId ? [{ value: 'account', label: isTenantWide ? 'Its account' : 'This account' }] : []),
        { value: 'organisation', label: 'Organisation' },
        { value: 'selected_accounts', label: 'Selected accounts' },
      ]
    : null;

  // silent = background poll: skip the full-page spinner and error toasts.
  // isStale lets an account-scoped caller discard a response that resolved after
  // the account changed; mutation-driven refreshes leave it at the default and
  // always apply.
  const fetchKnowledgeBases = async (silent = false, isStale = () => false) => {
    try {
      if (!silent) setLoading(true);
      // Empty accountId is intentional in tenant-wide mode — the backend
      // routes that to ListKnowledgebasesForTenant + ACL row-filtering.
      const response = await apiKnowledgeBase.getKnowledgeBases(accountId || '');
      if (isStale()) return;
      if (response.errors && response.errors.length > 0) {
        if (!silent) {
          setError('Failed to fetch knowledge bases');
          snackbar.error('Failed to fetch knowledge bases');
        }
      } else if (response.data) {
        // A row whose switch is mid-flight keeps its optimistic `enabled`: the
        // 60s poll can carry pre-write data and would otherwise flip the switch
        // back under the user for a whole poll interval. Every other field
        // still comes from the server.
        const pending = togglingEnabledIdsRef.current;
        setKnowledgeBases(
          pending.length === 0
            ? response.data
            : response.data.map((kb) => {
                if (!pending.includes(kb.id)) return kb;
                const local = knowledgeBasesRef.current.find((prev) => prev.id === kb.id);
                return local ? { ...kb, enabled: local.enabled, switched_off: local.switched_off } : kb;
              })
        );
        setError(null);
      } else {
        setKnowledgeBases([]);
      }
    } catch (err) {
      console.error('Error fetching knowledge bases:', err);
      if (!silent && !isStale()) {
        setError('An error occurred while fetching knowledge bases');
        snackbar.error('An error occurred while fetching knowledge bases');
      }
    } finally {
      if (!silent && !isStale()) setLoading(false);
    }
  };

  // A link to one knowledge base (a fix step's runbook) opens its documents once the list has loaded, once per link.
  const focusedKbRef = useRef(null);
  useEffect(() => {
    if (!focusKbId || loading || focusedKbRef.current === focusKbId) return;
    focusedKbRef.current = focusKbId;
    const kb = knowledgeBases.find((k) => k.id === focusKbId);
    if (kb) setDocumentsKB(kb);
    // A failed list already said so; this is for a list that loaded without it.
    else if (!error) snackbar.error('This knowledge base is not available here');
  }, [focusKbId, loading, knowledgeBases, error]);

  useEffect(() => {
    let cancelled = false;
    fetchKnowledgeBases(false, () => cancelled);
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [accountId]);

  const fetchSkillSources = async (silent = false, isStale = () => false) => {
    if (!tenantAdmin) return;
    if (!silent) setSkillSourcesLoading(true);
    try {
      const response = await apiKnowledgeBase.listSkillSources();
      if (isStale()) return;
      if (response.errors && response.errors.length > 0) {
        if (!silent) snackbar.error(response.errors[0]?.message || 'Failed to load repositories');
        return;
      }
      setSkillSources(response.data || []);
    } catch (err) {
      console.error('Error fetching skill sources:', err);
    } finally {
      if (!silent) setSkillSourcesLoading(false);
    }
  };

  useEffect(() => {
    fetchSkillSources();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [tenantAdmin]);

  // A new source's first sync runs in the background: refresh until no source
  // is still pending or syncing, so its status and skills appear on their own.
  const sourcesSyncing = skillSources.some((s) => s.status === 'pending' || s.status === 'syncing');
  // Re-created when the account changes, like the 60s poll below, so it never
  // writes one account's list over another's; silent, so a failing call
  // doesn't toast every 10s.
  useEffect(() => {
    if (!sourcesSyncing) return undefined;
    let cancelled = false;
    const isStale = () => cancelled;
    const intervalId = setInterval(() => {
      fetchSkillSources(true, isStale);
      fetchKnowledgeBases(true, isStale);
    }, 10000);
    return () => {
      cancelled = true;
      clearInterval(intervalId);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sourcesSyncing, accountId, isTenantWide]);

  const sourcesById = useMemo(() => Object.fromEntries(skillSources.map((s) => [s.id, s])), [skillSources]);

  // Agents and tools back the `@`/`#` suggestions in the content box. Both load
  // for the form's account, which in tenant-wide mode is unset until an edit
  // opens.
  useEffect(() => {
    if (!formAccountId) return undefined;
    let cancelled = false;
    setAgentsLoading(true);
    apiAskNudgebee
      .listAgents({ accountId: formAccountId })
      .then((response) => {
        if (cancelled) return;
        const list = response?.data?.data?.ai_list_agents?.data || [];
        setAgents([...list].sort((a, b) => (a.name || '').localeCompare(b.name || '')));
      })
      .catch((err) => {
        if (cancelled) return;
        console.error('Error fetching agents:', err);
        setAgents([]);
      })
      .finally(() => {
        if (!cancelled) setAgentsLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [formAccountId]);

  useEffect(() => {
    if (!formAccountId) return undefined;
    let cancelled = false;
    setToolsLoading(true);
    apiAskNudgebee
      .listTools({ accountId: formAccountId })
      .then((response) => {
        if (cancelled) return;
        const list = response?.data?.data?.ai_list_tools?.data;
        setTools((Array.isArray(list) ? [...list] : []).sort((a, b) => (a.name || '').localeCompare(b.name || '')));
      })
      .catch((err) => {
        if (cancelled) return;
        console.error('Error fetching tools:', err);
        setTools([]);
      })
      .finally(() => {
        if (!cancelled) setToolsLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [formAccountId]);

  // Context-tag options — the account's real k8s resources (workloads shown as
  // "Service", namespaces as "Namespace"). Fetched once per form account so the
  // create/edit modal opens with the picker ready.
  useEffect(() => {
    if (!formAccountId) return undefined;
    let cancelled = false;
    setContextTagsLoading(true);
    Promise.all([apiKubernetes.getK8sWorkloadNames({ accountId: formAccountId }), apiKubernetes.getK8sNamespaceNames(formAccountId)])
      .then(([workloadsRes, namespacesRes]) => {
        if (cancelled) return;
        const services = [...new Set(workloadsRes?.data?.workloadNames || [])].sort((a, b) => a.localeCompare(b));
        const namespaces = [...new Set(namespacesRes?.data?.namespaces || [])].sort((a, b) => a.localeCompare(b));
        setContextTagOptions(buildContextTagOptions({ services, namespaces }));
      })
      .catch((err) => {
        if (cancelled) return;
        console.error('Error fetching context-tag options:', err);
        setContextTagOptions([]);
      })
      .finally(() => {
        if (!cancelled) setContextTagsLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [formAccountId]);

  // Poll every 60s so async KB status changes (processing -> active) appear
  // without a manual reload. Skipped in tenant-wide mode, where the list spans
  // every account; a row action there refreshes it once when it completes.
  useEffect(() => {
    if (isTenantWide) return undefined;
    let cancelled = false;
    const intervalId = setInterval(() => fetchKnowledgeBases(true, () => cancelled), 60000);
    return () => {
      cancelled = true;
      clearInterval(intervalId);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [accountId, isTenantWide]);

  const handleCreate = () => {
    setFormPreset(null);
    setSelectedKnowledgeBase(null);
    setFormAgentIds([]);
    setFormScopeAccountIds([]);
    if (isTenantWide) setEditAccountId('');
    setFormModalOpen(true);
  };

  // Starts a note for the code agent only; saving also marks it always load.
  const handleCreateToolInstructions = () => {
    setFormPreset(TOOL_INSTRUCTIONS_PRESET);
    setSelectedKnowledgeBase(null);
    setFormAgentIds([CODE_AGENT_NAME]);
    setFormScopeAccountIds([]);
    setFormModalOpen(true);
  };

  const handleEdit = async (knowledgeBase) => {
    setFormPreset(null);
    const kbAccount = kbAccountId(knowledgeBase);
    // Tenant-wide: point the form's agent / tool / tag loaders at this KB's account.
    if (isTenantWide) setEditAccountId(kbAccount);
    // Fetch full knowledge base data (including content) before editing
    try {
      setSubmitting(true);
      const response = await apiKnowledgeBase.getKnowledgeBase(kbAccount, knowledgeBase.id);
      if (response.errors && response.errors.length > 0) {
        snackbar.error('Failed to fetch knowledge base details');
        return;
      }
      if (response.data) {
        // Mapped agents are fetched before the modal opens so the picker renders
        // its real state on first paint. A failure here is not fatal: the KB is
        // still editable, the picker just opens with nothing ticked, so warn
        // rather than silently implying it is mapped to nobody.
        // An organisation KB is used by all agents of every account that sees
        // it, so it has no per-account mappings to load.
        if (isOrgKb(knowledgeBase)) {
          setFormAgentIds([]);
        } else {
          const agentsResponse = await apiKnowledgeBase.getKBAgents(kbAccount, knowledgeBase.id);
          if (agentsResponse.errors && agentsResponse.errors.length > 0) {
            snackbar.error('Failed to fetch the agents this knowledge base is mapped to');
          }
          setFormAgentIds(agentsResponse.data || []);
        }
        let sharedWith = [];
        if (knowledgeBase.visibility === 'selected_accounts') {
          const overrides = await apiKnowledgeBase.listKnowledgeBaseAccountOverrides(knowledgeBase.id);
          if (overrides.errors && overrides.errors.length > 0) {
            snackbar.error('Failed to load the accounts this knowledge base is shared with');
          }
          sharedWith = (overrides.data || []).filter((o) => o.enabled).map((o) => o.account_id);
        }
        setFormScopeAccountIds(sharedWith);
        setSelectedKnowledgeBase(response.data);
        setFormModalOpen(true);
      } else {
        snackbar.error('Failed to fetch knowledge base details');
      }
    } catch (err) {
      console.error('Error fetching knowledge base:', err);
      snackbar.error('An error occurred while fetching knowledge base details');
    } finally {
      setSubmitting(false);
    }
  };

  const handleDelete = (knowledgeBase) => {
    setSelectedKnowledgeBase(knowledgeBase);
    setDeleteModalOpen(true);
  };

  const handleRetrigger = async (knowledgeBase) => {
    try {
      setSubmitting(true);
      const response = await apiKnowledgeBase.retriggerKB(kbAccountId(knowledgeBase), knowledgeBase.id);
      if (response.errors && response.errors.length > 0) {
        snackbar.error(response.errors[0]?.message || 'Failed to retrigger knowledge base');
        return;
      }
      snackbar.success('Knowledge base re-processing started');
      fetchKnowledgeBases();
    } catch (err) {
      console.error('Error retriggering KB:', err);
      snackbar.error('An error occurred while retriggering');
    } finally {
      setSubmitting(false);
    }
  };

  // Enable/disable is applied optimistically: the switch is the only feedback a
  // user gets, and waiting for a round trip before it moves reads as a dead
  // control. The row is reverted from the server response on failure.
  const handleToggleEnabled = async (knowledgeBase, nextEnabled) => {
    const { id } = knowledgeBase;
    const applyLocally = (value) => setKnowledgeBases((prev) => prev.map((kb) => (kb.id === id ? { ...kb, enabled: value } : kb)));

    setTogglingEnabledIds((prev) => [...prev, id]);
    applyLocally(nextEnabled);
    try {
      const response = await apiKnowledgeBase.setKnowledgeBaseEnabled(kbAccountId(knowledgeBase), id, nextEnabled);
      if (response.errors && response.errors.length > 0) {
        applyLocally(!nextEnabled);
        snackbar.error(response.errors[0]?.message || 'Failed to update knowledge base');
        return;
      }
      snackbar.success(
        nextEnabled
          ? knowledgeBase.status === 'archived'
            ? `"${knowledgeBase.name}" use allowed — retrieval remains blocked until the source is available`
            : `"${knowledgeBase.name}" use allowed — retrieval depends on source status and retrieval settings`
          : `"${knowledgeBase.name}" excluded from new retrievals`
      );
    } catch (err) {
      applyLocally(!nextEnabled);
      console.error('Error updating knowledge base enabled flag:', err);
      snackbar.error('An error occurred while updating the knowledge base');
    } finally {
      setTogglingEnabledIds((prev) => prev.filter((pendingId) => pendingId !== id));
    }
  };

  // This account's own switch for an organisation KB: the KB stays on for the
  // rest of the organisation. Optimistic, like handleToggleEnabled.
  const handleToggleAccountSwitch = async (knowledgeBase, nextOn) => {
    const { id } = knowledgeBase;
    const applyLocally = (on) => setKnowledgeBases((prev) => prev.map((kb) => (kb.id === id ? { ...kb, switched_off: !on } : kb)));

    setTogglingEnabledIds((prev) => [...prev, id]);
    applyLocally(nextOn);
    try {
      const response = await apiKnowledgeBase.setKnowledgeBaseAccountOverride(accountId, id, nextOn);
      if (response.errors && response.errors.length > 0) {
        applyLocally(!nextOn);
        snackbar.error(response.errors[0]?.message || 'Failed to update knowledge base');
        return;
      }
      snackbar.success(
        nextOn ? `"${knowledgeBase.name}" is used in this account again` : `"${knowledgeBase.name}" is off for this account; other accounts keep it`
      );
    } catch (err) {
      applyLocally(!nextOn);
      console.error('Error updating knowledge base account switch:', err);
      snackbar.error('An error occurred while updating the knowledge base');
    } finally {
      setTogglingEnabledIds((prev) => prev.filter((pendingId) => pendingId !== id));
    }
  };

  // A tenant admin turns an organisation KB off for every account. It then
  // leaves every account's list; the tenant-wide view turns it back on.
  const handleTurnOffForAll = async (knowledgeBase) => {
    try {
      setSubmitting(true);
      const response = await apiKnowledgeBase.setKnowledgeBaseEnabled('', knowledgeBase.id, false);
      if (response.errors && response.errors.length > 0) {
        snackbar.error(response.errors[0]?.message || 'Failed to update knowledge base');
        return;
      }
      snackbar.success(`"${knowledgeBase.name}" is off for all accounts`);
      fetchKnowledgeBases();
    } catch (err) {
      console.error('Error turning knowledge base off for all accounts:', err);
      snackbar.error('An error occurred while updating the knowledge base');
    } finally {
      setSubmitting(false);
    }
  };

  const handleViewHistory = (knowledgeBase) => {
    setHistoryKB(knowledgeBase);
    setHistoryModalOpen(true);
  };

  // Memoised column definitions.
  //
  // handleEdit / handleRetrigger close over `accountId` (via the
  // apiKnowledgeBase calls), so the deps include accountId — switching
  // accounts must rebuild the handlers, otherwise the row actions fire
  // against the previous account. hasAccess is derived from accountId
  // (hasWriteAccess(accountId)) and added explicitly so the memo also
  // tracks role-only flips against the same account.
  //
  // The handler functions themselves are intentionally omitted: they're
  // re-declared on every render (recreated by React, not memoised), so
  // including them would invalidate the memo every render and defeat the
  // optimisation. eslint-disable below suppresses exhaustive-deps for
  // exactly this reason.
  const columns = useMemo(
    () => [
      {
        key: 'name',
        label: 'Name',
        type: 'text-short',
        wrap: true,
        render: (kb) => {
          const logo = getIntegrationLogo(kb);
          return (
            <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], minWidth: 0 }}>
              {logo && <SafeIcon src={logo} alt={kb.kb_source || 'integration'} width={18} height={18} style={{ flexShrink: 0 }} />}
              <Box sx={{ minWidth: 0 }}>
                <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], minWidth: 0 }}>
                  <Typography
                    sx={{
                      fontSize: 'var(--ds-text-body)',
                      fontWeight: 'var(--ds-font-weight-medium)',
                      color: 'var(--ds-gray-700)',
                      overflow: 'hidden',
                      textOverflow: 'ellipsis',
                      whiteSpace: 'nowrap',
                    }}
                  >
                    {kb.name}
                  </Typography>
                  {kb.kb_type === 'manual' && (
                    <Box component='span' sx={{ display: 'inline-flex', flexShrink: 0 }}>
                      <Label text={kb.note_category === 'sop' ? 'SOP' : 'Fact'} tone='neutral' />
                    </Box>
                  )}
                  {isOrgKb(kb) && (
                    <Box component='span' sx={{ display: 'inline-flex', flexShrink: 0 }} data-testid='kb-org-badge'>
                      <Label text={kb.visibility === 'selected_accounts' ? 'Selected accounts' : 'Organisation'} tone='info' />
                    </Box>
                  )}
                  {kb.source_id && (
                    <Tooltip title='Synced from a repository. Change it there; the repository settings decide who can use it.' placement='top'>
                      <Box component='span' sx={{ display: 'inline-flex', flexShrink: 0, cursor: 'help' }} data-testid='kb-synced-badge'>
                        <Label text='Synced' tone='info' />
                      </Box>
                    </Tooltip>
                  )}
                </Box>
                {kb.source_id && (
                  <Typography
                    sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)', fontFamily: 'var(--ds-font-mono)' }}
                    data-testid='kb-synced-source'
                  >
                    {[sourcesById[kb.source_id]?.repo || kb.skill_meta?.source_path, shortCommit(kb.skill_meta?.commit)].filter(Boolean).join(' · ')}
                  </Typography>
                )}
                {kb.context_tags?.length > 0 && (
                  <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: ds.space[1], marginTop: ds.space[1] }}>
                    {kb.context_tags.slice(0, 2).map((tag) => (
                      <Chip
                        key={tag}
                        variant='tag'
                        size='xs'
                        hue='blue'
                        sx={{ fontSize: 'var(--ds-text-caption)' }}
                        displayTooltip
                        tooltipCharLimit={24}
                      >
                        {tag}
                      </Chip>
                    ))}
                    {kb.context_tags.length > 2 && (
                      <Tooltip title={kb.context_tags.slice(2).join(', ')}>
                        <Box component='span' tabIndex={0} aria-label={`${kb.context_tags.length - 2} more tags`} sx={{ display: 'inline-flex' }}>
                          <Chip variant='count' size='xs' tone='info' sx={{ fontSize: 'var(--ds-text-caption)' }}>
                            +{kb.context_tags.length - 2}
                          </Chip>
                        </Box>
                      </Tooltip>
                    )}
                  </Box>
                )}
              </Box>
            </Box>
          );
        },
      },
      { key: 'status', label: 'Source status', type: 'status', render: (kb) => <KbStatusLabel knowledgeBase={kb} /> },
      {
        key: 'enabled',
        label: 'Use in answers',
        type: 'status',
        width: '130px',
        render: (kb) =>
          isOrgKb(kb) && !isTenantWide ? (
            <Tooltip
              title={
                kb.visibility === 'selected_accounts' && !tenantAdmin
                  ? 'Shared with selected accounts by your organisation. Only a tenant admin can change which accounts use it.'
                  : 'Shared by your organisation. Turning this off excludes it for this account only; other accounts keep it.'
              }
              placement='top'
            >
              <Box component='span' sx={{ display: 'inline-flex' }}>
                <Switch
                  size='sm'
                  checked={kb.enabled !== false && !kb.switched_off}
                  loading={togglingEnabledIds.includes(kb.id)}
                  disabled={!hasWriteAccess(accountId) || (kb.visibility === 'selected_accounts' && !tenantAdmin)}
                  onChange={(_event, checked) => handleToggleAccountSwitch(kb, checked)}
                  aria-label={`${kb.switched_off ? 'Use' : 'Stop using'} knowledge base ${kb.name} in this account`}
                  data-testid='kb-account-switch'
                />
              </Box>
            </Tooltip>
          ) : (
            <Tooltip
              title={
                kb.status === 'archived'
                  ? 'Source unavailable: this KB cannot be retrieved. Your preference is retained for when the source returns.'
                  : isOrgKb(kb)
                  ? 'Use this organisation KB in every account that can see it. Turning this off excludes it for all of them.'
                  : 'Allow this KB in new retrievals. Turning this off retains stored content and does not stop source sync.'
              }
              placement='top'
            >
              <Box component='span' sx={{ display: 'inline-flex' }}>
                <Switch
                  size='sm'
                  checked={kb.enabled !== false}
                  loading={togglingEnabledIds.includes(kb.id)}
                  disabled={!canWriteKb(kb)}
                  onChange={(_event, checked) => handleToggleEnabled(kb, checked)}
                  aria-label={`${kb.enabled === false ? 'Allow' : 'Exclude'} knowledge base ${kb.name} in answers`}
                />
              </Box>
            </Tooltip>
          ),
      },
      {
        key: 'document_count',
        label: 'Docs',
        type: 'count',
        // Drill into documents only once the source is Ready; while syncing or
        // failed the stored set is in flux or stale.
        render: (kb) =>
          kb.document_count > 0 && kb.status === 'active' && kbReadAccountId(kb) ? (
            <Button
              tone='link'
              size='sm'
              tooltip='View documents'
              aria-label={`View ${kb.document_count} documents of knowledge base ${kb.name}`}
              onClick={() => setDocumentsKB(kb)}
              data-testid='kb-documents-count-btn'
            >
              {kb.document_count}
            </Button>
          ) : (
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)' }}>
              {kb.document_count != null ? kb.document_count : '—'}
            </Typography>
          ),
      },
      {
        key: 'classification',
        label: 'Classification',
        type: 'text-short',
        render: (kb) => {
          const kinds = kb.kinds || [];
          const shapes = kb.shapes || [];
          const capabilities = kb.capabilities || [];
          const capabilityDetails = kb.capability_details || [];
          if (kinds.length === 0 && shapes.length === 0) {
            return <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)' }}>—</Typography>;
          }
          const formatShape = (shape) => {
            if (typeof shape !== 'string') return '';
            return shape
              .split('_')
              .filter(Boolean)
              .map((word) => word[0].toUpperCase() + word.slice(1))
              .join(' ');
          };
          const visibleShapes = shapes.slice(0, 2);
          const overflowShapes = shapes.slice(2);
          return (
            <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
              {kinds.length > 0 && (
                <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: ds.space[1] }}>
                  {kinds.map((kind) => (
                    <Label key={kind} text={kind === 'sop' ? 'SOP' : 'Knowledge'} tone={kind === 'sop' ? 'info' : 'neutral'} />
                  ))}
                </Box>
              )}
              {shapes.length > 0 && (
                <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: ds.space[1] }}>
                  {visibleShapes.map((shape) => (
                    <Chip
                      key={shape}
                      variant='tag'
                      size='xs'
                      hue='blue'
                      sx={{ fontSize: 'var(--ds-text-caption)' }}
                      displayTooltip
                      tooltipCharLimit={30}
                    >
                      {formatShape(shape)}
                    </Chip>
                  ))}
                  {overflowShapes.length > 0 && (
                    <Tooltip title={overflowShapes.map(formatShape).join(', ')} placement='top'>
                      <Box component='span' tabIndex={0} aria-label={`${overflowShapes.length} more shapes`} sx={{ display: 'inline-flex' }}>
                        <Chip variant='count' size='xs' tone='info' sx={{ fontSize: 'var(--ds-text-caption)' }}>
                          +{overflowShapes.length}
                        </Chip>
                      </Box>
                    </Tooltip>
                  )}
                </Box>
              )}
              {capabilities.length > 0 && (
                <Tooltip
                  title={
                    <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[1] }}>
                      {capabilities.map((cap) => {
                        const detail = capabilityDetails.find((d) => d.name === cap);
                        return (
                          <Box key={cap}>
                            <Typography sx={{ fontSize: 'var(--ds-text-caption)', fontWeight: 'var(--ds-font-weight-medium)' }}>
                              {cap}
                              {detail?.surface ? ` (${detail.surface}${detail.scope ? `, ${detail.scope}` : ''})` : ''}
                            </Typography>
                            {detail?.description && <Typography sx={{ fontSize: 'var(--ds-text-caption)' }}>{detail.description}</Typography>}
                          </Box>
                        );
                      })}
                    </Box>
                  }
                  placement='top'
                >
                  <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-600)', cursor: 'help', width: 'fit-content' }}>
                    {capabilities.length} capabilit{capabilities.length === 1 ? 'y' : 'ies'}
                  </Typography>
                </Tooltip>
              )}
            </Box>
          );
        },
      },
      ...(isTenantWide
        ? [
            {
              key: 'account_name',
              label: 'Account',
              type: 'text-short',
              render: (kb) => {
                if (isOrgKb(kb)) {
                  return <Label text={kb.visibility === 'selected_accounts' ? 'Selected accounts' : 'Organisation'} tone='info' />;
                }
                const name = kb.account_name || kb.account_id;
                return name ? (
                  <Chip tone='neutral' size='2xs' variant='tag'>
                    {name}
                  </Chip>
                ) : (
                  <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)' }}>—</Typography>
                );
              },
            },
          ]
        : []),
      {
        key: 'created_at',
        label: 'Added',
        type: 'date',
        render: (kb) =>
          kb.created_at ? (
            <Tooltip
              title={formatExactDate(kb.created_at) + (kb.created_by?.display_name ? ` by ${kb.created_by.display_name}` : '')}
              placement='top'
            >
              <Box component='span' sx={{ cursor: 'help' }}>
                <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-500)' }}>{formatDate(kb.created_at)}</Typography>
              </Box>
            </Tooltip>
          ) : (
            <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: 'var(--ds-gray-400)' }}>—</Typography>
          ),
      },
      // Row actions need one account to run in: every row in account mode, and
      // in tenant-wide mode only rows that belong to a single account.
      {
        key: 'actions',
        label: '',
        type: 'actions',
        render: (kb) =>
          kbAccountId(kb) || isOrgKb(kb) ? (
            <KnowledgeBaseActions
              knowledgeBase={kb}
              onEdit={handleEdit}
              onDelete={handleDelete}
              onRetrigger={handleRetrigger}
              onViewHistory={handleViewHistory}
              onTurnOffForAll={handleTurnOffForAll}
              onSharing={setSharingKB}
              onSkillDetails={setSkillDetailsKB}
              hasAccess={canWriteKb(kb)}
              menuOptions={{
                offForAll: isOrgKb(kb) && !isTenantWide && tenantAdmin,
                sharing: isOrgKb(kb) && kb.kb_type === 'integration' && tenantAdmin,
                noHistory: !kbReadAccountId(kb),
              }}
            />
          ) : null,
      },
    ],
    // eslint-disable-next-line react-hooks/exhaustive-deps -- handlers intentionally omitted, see docstring above
    [hasAccess, accountId, isTenantWide, togglingEnabledIds, tenantAdmin, sourcesById]
  );

  // Applies the picker's selection to llm_kb_agent_mappings. The KB itself is
  // already saved by the time this runs, so a mapping failure is reported but
  // never rolls the save back — it is a separate RPC per mapping, and the
  // wildcard ("all agents") is just another agent id to the backend.
  const syncAgentMappings = async (kbId, nextAgentIds, previousAgentIds) => {
    const toMap = nextAgentIds.filter((id) => !previousAgentIds.includes(id));
    const toUnmap = previousAgentIds.filter((id) => !nextAgentIds.includes(id));
    if (toMap.length === 0 && toUnmap.length === 0) {
      return true;
    }

    const results = await Promise.all([
      ...toMap.map((agentId) => apiKnowledgeBase.mapKnowledgeBaseToAgent(formAccountId, kbId, agentId)),
      ...toUnmap.map((agentId) => apiKnowledgeBase.unmapKnowledgeBaseFromAgent(formAccountId, kbId, agentId)),
    ]);
    const failed = results.filter((r) => r?.errors?.length > 0).length;
    if (failed > 0) {
      snackbar.error(`Failed to update agent mapping for ${failed} agent(s)`);
      return false;
    }
    return true;
  };

  const handleFormSubmit = async (data) => {
    const { agentIds = [], visibility, accountIds = [], ...kbPayload } = data;
    const toOrg = visibility === 'organisation' || visibility === 'selected_accounts';
    const wasOrg = isOrgKb(selectedKnowledgeBase);
    try {
      setSubmitting(true);
      let response;
      let kbId;

      if (selectedKnowledgeBase) {
        response = await apiKnowledgeBase.updateKnowledgeBase(wasOrg ? '' : formAccountId, selectedKnowledgeBase.id, kbPayload);
        if (response.errors && response.errors.length > 0) {
          const errorMessage = response.errors[0]?.message || 'Failed to update knowledge base';
          snackbar.error(errorMessage);
          return;
        }
        kbId = selectedKnowledgeBase.id;
        // A scope change is a separate step after the content is saved.
        const previous = selectedKnowledgeBase.visibility || 'account';
        const accountsChanged =
          visibility === 'selected_accounts' &&
          (accountIds.length !== formScopeAccountIds.length || accountIds.some((id) => !formScopeAccountIds.includes(id)));
        if (visibility && (visibility !== previous || accountsChanged)) {
          const scoped = await apiKnowledgeBase.updateKnowledgeBaseVisibility(
            kbId,
            visibility,
            accountIds,
            visibility === 'account' ? formAccountId : ''
          );
          if (scoped.errors && scoped.errors.length > 0) {
            snackbar.error(`Saved, but who can use it was not changed: ${scoped.errors[0]?.message || 'unknown error'}`);
            return;
          }
        }
        snackbar.success('Knowledge base updated successfully');
      } else {
        response = await apiKnowledgeBase.createKnowledgeBase(toOrg ? '' : accountId, {
          ...kbPayload,
          ...(toOrg ? { visibility, accountIds } : {}),
        });
        if (response.errors && response.errors.length > 0) {
          const errorMessage = response.errors[0]?.message || 'Failed to create knowledge base';
          snackbar.error(errorMessage);
          return;
        }
        kbId = response.data?.id;
        snackbar.success('Knowledge base created successfully');
      }

      // Organisation KBs are used by all agents in every account that sees
      // them, so only account KBs carry agent mappings.
      if (kbId && !toOrg && !wasOrg && formAccountId) {
        // A new note has no mappings yet, even when the form opened with some picked.
        // The preset maps the code agent below with always-load set, in one call.
        const toSync = formPreset ? agentIds.filter((id) => id !== CODE_AGENT_NAME) : agentIds;
        await syncAgentMappings(kbId, toSync, selectedKnowledgeBase ? formAgentIds : []);
        if (formPreset && agentIds.includes(CODE_AGENT_NAME)) {
          const marked = await apiKnowledgeBase.mapKnowledgeBaseToAgent(formAccountId, kbId, CODE_AGENT_NAME, true);
          if (marked?.errors?.length > 0) {
            snackbar.error(`Saved, but not set to always load: ${marked.errors[0]?.message || 'unknown error'}`);
          }
        }
      } else if (kbId && wasOrg && visibility === 'account' && formAccountId) {
        // Moved back to one account: it loses the implicit all-agents use, so
        // map it to all agents there to keep it working.
        await syncAgentMappings(kbId, [KB_AGENT_WILDCARD], []);
      }

      setFormModalOpen(false);
      setFormPreset(null);
      setSelectedKnowledgeBase(null);
      setFormAgentIds([]);
      fetchKnowledgeBases();
    } catch (err) {
      console.error('Error submitting knowledge base:', err);
      snackbar.error('An error occurred while saving the knowledge base');
    } finally {
      setSubmitting(false);
    }
  };

  const handleConfirmDelete = async () => {
    if (!selectedKnowledgeBase) {
      return;
    }

    try {
      setSubmitting(true);
      const response = await apiKnowledgeBase.deleteKnowledgeBase(kbAccountId(selectedKnowledgeBase), selectedKnowledgeBase.id);

      if (response.errors && response.errors.length > 0) {
        const errorMessage = response.errors[0]?.message || 'Failed to delete knowledge base';
        snackbar.error(errorMessage);
        return;
      }

      snackbar.success('Knowledge base deleted successfully');
      setDeleteModalOpen(false);
      setSelectedKnowledgeBase(null);
      fetchKnowledgeBases();
    } catch (err) {
      console.error('Error deleting knowledge base:', err);
      snackbar.error('An error occurred while deleting the knowledge base');
    } finally {
      setSubmitting(false);
    }
  };

  if (loading) {
    return (
      <Box sx={{ display: 'flex', justifyContent: 'center', alignItems: 'center', minHeight: ds.space.mul(1, 75) }}>
        <Loader />
      </Box>
    );
  }

  const handleRunRetrieval = async () => {
    const query = retrievalQuery.trim();
    if (!query || retrievalRunning) return;
    const requestId = ++retrievalRequestRef.current;
    setRetrievalRunning(true);
    setRetrievalError(null);
    // Clear the previous run's results: leaving them on screen while the new
    // query is in flight shows an answer to a question that is no longer the
    // one in the box.
    setRetrievalResult(null);
    try {
      const response = await apiKnowledgeBase.testRetrieval(accountId, query, retrievalKbId);
      if (requestId !== retrievalRequestRef.current) return;
      if (response.errors && response.errors.length > 0) {
        setRetrievalResult(null);
        setRetrievalError(response.errors[0]?.message || 'Failed to test retrieval');
        return;
      }
      setRetrievalResult(response.data);
    } catch (err) {
      if (requestId !== retrievalRequestRef.current) return;
      console.error('Error testing retrieval:', err);
      setRetrievalResult(null);
      setRetrievalError('An error occurred while testing retrieval');
    } finally {
      if (requestId === retrievalRequestRef.current) setRetrievalRunning(false);
    }
  };

  if (error && knowledgeBases.length === 0) {
    return (
      <Box sx={{ p: ds.space[5] }}>
        <Banner tone='critical' message={error} />
      </Box>
    );
  }

  return (
    <Box sx={{ p: 0 }}>
      {/* Header Section */}
      <Card
        elevation='flat'
        sx={{ py: ds.space[4], px: ds.space.mul(1, 5), display: 'flex', justifyContent: 'space-between', alignItems: 'flex-start' }}
      >
        <Box>
          <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], mb: ds.space[1] }}>
            <Typography
              sx={{
                fontSize: 'var(--ds-text-body-lg)',
                color: 'var(--ds-gray-700)',
                fontWeight: 'var(--ds-font-weight-semibold)',
                fontFamily: 'var(--ds-font-display)',
              }}
            >
              Knowledge Base
            </Typography>
            {/* Tenant admins manage organisation KBs from the tenant-wide view. */}
            <ScopeChip accountId={accountId} readOnly={!tenantAdmin} />
          </Box>
          <Typography
            sx={{
              fontSize: 'var(--ds-text-small)',
              color: 'var(--ds-gray-500)',
            }}
          >
            {isTenantWide
              ? tenantAdmin
                ? 'Viewing all knowledge bases across this tenant. Knowledge bases you add here are shared with the organisation.'
                : 'Viewing all knowledge bases across this tenant. Switch to an account-scoped page to create one, or to manage one shared across several accounts.'
              : "Account-scoped document library with AI semantic search-upload docs, map to agents, and they'll automatically search when needed."}
          </Typography>
        </Box>
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], flexShrink: 0, flexWrap: 'wrap', justifyContent: 'flex-end' }}>
          {!isTenantWide && accountId !== 'demo' && <KnowledgePolicySettings accountId={accountId} canEdit={hasAccess} />}
          {/* Read-only probe, so it stays available in tenant-wide mode too. */}
          <Button tone='secondary' size='sm' onClick={() => setRetrievalOpen((open) => !open)} aria-expanded={retrievalOpen}>
            Test retrieval
          </Button>
          {canCreate && !isTenantWide && (
            <Button tone='secondary' size='sm' onClick={handleCreateToolInstructions} data-testid='kb-add-tool-instructions-btn'>
              Add tool instructions
            </Button>
          )}
          {canCreate && (
            <Button tone='primary' size='sm' onClick={handleCreate} data-testid='kb-add-btn'>
              Add Knowledge Base
            </Button>
          )}
        </Box>
      </Card>

      {retrievalOpen && (
        <TestRetrievalPanel
          accountId={accountId}
          knowledgeBases={knowledgeBases}
          knowledgeBasesLoading={loading}
          query={retrievalQuery}
          onQueryChange={setRetrievalQuery}
          kbId={retrievalKbId}
          onKbChange={(id) => {
            retrievalRequestRef.current += 1;
            setRetrievalKbId(id);
            setRetrievalResult(null);
            setRetrievalError(null);
            setRetrievalRunning(false);
          }}
          onRun={handleRunRetrieval}
          running={retrievalRunning}
          result={retrievalResult}
          error={retrievalError}
        />
      )}

      {/* Empty State — org admins get the tabs below, each with its own empty text */}
      {knowledgeBases.length === 0 && !tenantAdmin && (
        <EmptyState
          surface
          size='section'
          illustration='first-time'
          title='No knowledge bases found'
          description='Create a knowledge base to provide the AI with account-specific documentation and context.'
          sx={{ marginBottom: ds.space[3] }}
        />
      )}

      {/* Knowledge Base List — tabbed by source; org admins also get the skill sources tab */}
      {(knowledgeBases.length > 0 || tenantAdmin) &&
        (() => {
          const integrationKBs = knowledgeBases.filter((kb) => kb.kb_type === 'integration');
          const userKBs = knowledgeBases.filter((kb) => kb.kb_type === 'manual');
          const visibleKBs = activeTab === 'integration' ? integrationKBs : userKBs;
          // columns lives at component scope via useMemo so CustomTable
          // gets a stable reference across renders.
          return (
            <Box sx={{ mt: ds.space[2] }}>
              <Tabs
                value={activeTab}
                onChange={(val) => setActiveTab(val)}
                variant='secondary'
                behavior='filter'
                smallSize
                options={{
                  tabOptions: [
                    { value: 'manual', text: 'User', count: userKBs.length },
                    { value: 'integration', text: 'Integration', count: integrationKBs.length },
                    ...(tenantAdmin ? [{ value: 'sources', text: 'Repositories', count: skillSources.length }] : []),
                  ],
                }}
              />
              <Box sx={{ mt: ds.space[2] }}>
                {activeTab === 'sources' ? (
                  <SkillSourcesSection
                    sources={skillSources}
                    skills={knowledgeBases.filter((kb) => kb.source_id)}
                    // The same Use in answers switch as the skill's row, so a repository's skills can be switched off from its list.
                    renderSkillSwitch={columns.find((c) => c.key === 'enabled')?.render}
                    loading={skillSourcesLoading}
                    onChanged={() => {
                      fetchSkillSources();
                      fetchKnowledgeBases(true);
                    }}
                  />
                ) : (
                  <MemoryTable
                    columns={columns}
                    rows={visibleKBs}
                    emptyText={`No ${activeTab === 'integration' ? 'integration' : 'user'} knowledge bases yet.`}
                  />
                )}
              </Box>
            </Box>
          );
        })()}

      {/* Create/Edit Modal */}
      <KnowledgeBaseFormModal
        open={formModalOpen}
        onClose={() => {
          setFormModalOpen(false);
          setFormPreset(null);
          setSelectedKnowledgeBase(null);
          setFormAgentIds([]);
        }}
        onSubmit={handleFormSubmit}
        preset={formPreset}
        editKnowledgeBase={selectedKnowledgeBase}
        loading={submitting}
        agents={agents}
        agentsLoading={agentsLoading}
        tools={tools}
        toolsLoading={toolsLoading}
        contextTagOptions={contextTagOptions}
        contextTagsLoading={contextTagsLoading}
        initialAgentIds={formAgentIds}
        // Tool instructions are always account-scoped: an organisation or shared note has no
        // per-agent mapping, so it could not be tied to the code agent or marked always load.
        scopeOptions={formPreset ? null : formScopeOptions}
        initialVisibility={selectedKnowledgeBase?.visibility || (isTenantWide ? 'organisation' : 'account')}
        initialAccountIds={formScopeAccountIds}
      />

      {/* Delete Confirmation Modal */}
      <Modal
        open={deleteModalOpen}
        handleClose={() => {
          if (submitting) return;
          setDeleteModalOpen(false);
          setSelectedKnowledgeBase(null);
        }}
        title={`Delete Knowledge Base: ${selectedKnowledgeBase?.name || ''}`}
        width='sm'
        loader={submitting}
        actionButtons={
          <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[3], py: ds.space[3], px: ds.space[5] }}>
            <Button
              tone='secondary'
              size='sm'
              onClick={() => {
                setDeleteModalOpen(false);
                setSelectedKnowledgeBase(null);
              }}
              disabled={submitting}
            >
              Cancel
            </Button>
            <Button tone='danger' size='sm' onClick={handleConfirmDelete} loading={submitting}>
              Delete
            </Button>
          </Box>
        }
      >
        <Box sx={{ padding: ds.space[5] }}>
          <Typography
            sx={{
              mb: ds.space[4],
              fontFamily: 'var(--ds-font-display)',
              fontSize: 'var(--ds-text-body)',
              fontWeight: 'var(--ds-font-weight-regular)',
              color: 'var(--ds-gray-700)',
              lineHeight: 1.5,
            }}
          >
            Are you sure you want to delete the knowledge base &quot;<strong>{selectedKnowledgeBase?.name}</strong>&quot;?
          </Typography>
          <Typography
            sx={{
              fontFamily: 'var(--ds-font-display)',
              fontSize: 'var(--ds-text-small)',
              fontWeight: 'var(--ds-font-weight-regular)',
              color: 'var(--ds-gray-500)',
              lineHeight: 1.5,
            }}
          >
            This action cannot be undone. The AI will no longer have access to this knowledge.
          </Typography>
        </Box>
      </Modal>

      {/* Load History Modal */}
      <KBLoadHistoryModal
        open={historyModalOpen}
        onClose={() => {
          setHistoryModalOpen(false);
          setHistoryKB(null);
        }}
        accountId={kbReadAccountId(historyKB)}
        kbId={historyKB?.id}
        kbName={historyKB?.name}
      />

      {/* Documents drilldown. Tenant-wide rows carry their own account_id. */}
      <KBDocumentsModal
        open={Boolean(documentsKB)}
        onClose={() => setDocumentsKB(null)}
        accountId={kbReadAccountId(documentsKB) || documentsKB?.account_id}
        kbId={documentsKB?.id}
        kbName={documentsKB?.name}
        canEdit={Boolean(documentsKB) && canWriteKb(documentsKB)}
        knowledgeBase={documentsKB}
      />

      <KnowledgeBaseSharingModal
        open={Boolean(sharingKB)}
        onClose={() => setSharingKB(null)}
        knowledgeBase={sharingKB}
        onSaved={fetchKnowledgeBases}
      />

      <SkillDetailsModal
        open={Boolean(skillDetailsKB)}
        onClose={() => setSkillDetailsKB(null)}
        knowledgeBase={skillDetailsKB}
        source={skillDetailsKB ? sourcesById[skillDetailsKB.source_id] : null}
      />
    </Box>
  );
};

KnowledgeBaseTab.propTypes = {
  // Optional: empty / unset means tenant-wide read-only mode (b-Cortex
  // opened from the global sidebar, no current account in scope).
  accountId: PropTypes.string,
  // Knowledge base whose documents open on load, from a link to it.
  focusKbId: PropTypes.string,
};

export default KnowledgeBaseTab;
