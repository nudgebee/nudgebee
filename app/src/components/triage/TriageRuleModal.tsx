import React, { useEffect, useState, useCallback, useMemo } from 'react';
import { Box, Typography, Radio, RadioGroup, FormControlLabel, CircularProgress } from '@mui/material';
import Tabs from '@shared/navigation/Tabs';
import { Input } from '@ui/Input';
import { Modal } from '@ui/Modal';
import { Button as DsButton } from '@ui/Button';
import { Select } from '@ui/Select';
import { Switch } from '@ui/Switch';
import { Callout } from '@ui/Callout';
import BlockWithHeading from '@components/runbooks/BlockWithHeading';
import { toast as snackbar } from '@ui/Toast';
import { ds } from 'src/utils/colors';
import CustomDateTimePicker from '@shared/widgets/CustomDateTimePicker';
import dayjs from 'dayjs';
import apiTriage, {
  type TriageRule,
  type CreateTriageRuleInput,
  type UpdateTriageRuleInput,
  type RulePreviewResponse,
  type TriageSource,
  type MaintenanceSchedule,
} from '@api1/triage';
import MaintenanceScheduleEditor from './MaintenanceScheduleEditor';
import {
  MAINTENANCE_ACTION,
  MAINTENANCE_RULE_TYPE,
  newMaintenanceSchedule,
  parseSchedule,
  serializeSchedule,
  validateSchedule,
} from './maintenanceSchedule';

interface TriageRuleModalProps {
  open: boolean;
  handleClose: () => void;
  accountId?: string;
  provider?: string;
  rule?: TriageRule | null;
  isCreate: boolean;
  onSuccess?: (savedRule?: TriageRule) => void;
}

const RULE_TYPES = [
  { value: 'suppression', label: 'Suppression', description: 'Suppress or drop matching events' },
  { value: 'scoring', label: 'Scoring', description: 'Adjust the priority score of matching events' },
  { value: 'classification', label: 'Classification', description: 'Automatically classify matching events' },
  {
    value: MAINTENANCE_RULE_TYPE,
    label: 'Maintenance window',
    description: 'Pause notifications for matching alerts that fire inside a maintenance window',
  },
];

// A rule cannot be changed into or out of a maintenance window once saved (the server refuses
// it): when editing, lock the tabs to the side of that line the rule is on.
const ruleTypeTabOptions = (lockedToMaintenance: boolean | null) => ({
  tabOptions: RULE_TYPES.map((t) => ({
    value: t.value,
    text: t.label,
    disabled: lockedToMaintenance !== null && (t.value === MAINTENANCE_RULE_TYPE) !== lockedToMaintenance,
  })),
});

const SUPPRESSION_ACTIONS = [
  { value: 'suppress', label: 'Suppress', description: 'Mark as suppressed but keep visible' },
  { value: 'drop', label: 'Drop', description: 'Completely hide from view' },
];

const CLASSIFICATION_ACTIONS = [
  { value: 'auto_classify_fp', label: 'False Positive', description: 'Auto-classify as false positive' },
  { value: 'auto_classify_duplicate', label: 'Duplicate', description: 'Auto-classify as duplicate' },
];

// Convert "key:value,key2:value2" to JSON string {"key":"value","key2":"value2"}
const labelsToJson = (labels: string): string => {
  if (!labels.trim()) return '';
  const obj: Record<string, string> = {};
  labels.split(',').forEach((pair) => {
    const idx = pair.indexOf(':');
    if (idx > 0) {
      const key = pair.substring(0, idx).trim();
      const value = pair.substring(idx + 1).trim();
      if (key) obj[key] = value;
    }
  });
  return Object.keys(obj).length > 0 ? JSON.stringify(obj) : '';
};

// Convert JSON string {"key":"value"} to "key:value,key2:value2"
const jsonToLabels = (json: string): string => {
  if (!json) return '';
  try {
    const obj = JSON.parse(json);
    if (typeof obj === 'object' && obj !== null) {
      return Object.entries(obj)
        .map(([k, v]) => `${k}:${v}`)
        .join(',');
    }
  } catch {
    // If it's already in key:value format (not JSON), return as-is
    return json;
  }
  return json;
};

const TriageRuleModal: React.FC<TriageRuleModalProps> = ({ open, handleClose, accountId, provider, rule, isCreate, onSuccess }) => {
  const [name, setName] = useState('');
  const [description, setDescription] = useState('');
  // priority + scoreAdjustment hold transient string values ('', '-') during typing so users can
  // clear/edit the field without number-coercion stomping their input. Coerced on submit.
  const [priority, setPriority] = useState<number | string>(100);
  const [ruleType, setRuleType] = useState<string>('suppression');
  const [matchFingerprint, setMatchFingerprint] = useState('');
  const [matchAlertname, setMatchAlertname] = useState('');
  const [matchNamespace, setMatchNamespace] = useState('');
  const [matchService, setMatchService] = useState('');
  const [matchSource, setMatchSource] = useState('');
  const [matchPriority, setMatchPriority] = useState('');
  const [matchLabels, setMatchLabels] = useState('');
  const [matchFindingType, setMatchFindingType] = useState('');
  const [action, setAction] = useState('suppress');
  const [scoreAdjustment, setScoreAdjustment] = useState<number | string>(0);
  const [effectiveUntil, setEffectiveUntil] = useState<Date | null>(null);
  const [schedule, setSchedule] = useState<MaintenanceSchedule>(() => newMaintenanceSchedule());
  const [submitting, setSubmitting] = useState(false);
  const isMaintenance = ruleType === MAINTENANCE_RULE_TYPE;

  // Apply to existing state
  const [applyToExisting, setApplyToExisting] = useState(false);
  const [preview, setPreview] = useState<RulePreviewResponse | null>(null);
  const [previewLoading, setPreviewLoading] = useState(false);

  // Source dropdown options, fetched from the backend for this account.
  const [sourceOptions, setSourceOptions] = useState<TriageSource[]>([]);

  useEffect(() => {
    if (open) {
      if (rule && !isCreate) {
        setName(rule.name || '');
        setDescription(rule.description || '');
        setPriority(rule.priority || 100);
        setRuleType(rule.rule_type || 'suppression');
        setMatchFingerprint(rule.match_fingerprint || '');
        setMatchAlertname(rule.match_alertname || '');
        setMatchNamespace(rule.match_namespace || '');
        setMatchService(rule.match_service || '');
        setMatchSource(rule.match_source || '');
        // Older rules were saved lowercase, and "critical" (not an event priority) matches HIGH
        // events on the server; show both the way the options below spell them.
        const storedPriority = (rule.match_priority || '').trim().toUpperCase();
        setMatchPriority(storedPriority === 'CRITICAL' ? 'HIGH' : storedPriority);
        setMatchLabels(jsonToLabels(rule.match_labels || ''));
        setMatchFindingType(rule.match_finding_type || '');
        setAction(rule.action || 'suppress');
        if (rule.action_value) {
          try {
            const actionValue = JSON.parse(rule.action_value);
            setScoreAdjustment(actionValue.adjustment || 0);
          } catch {
            setScoreAdjustment(0);
          }
        }
        setEffectiveUntil(rule.effective_until ? new Date(rule.effective_until) : null);
        setSchedule(parseSchedule(rule.schedule) ?? newMaintenanceSchedule());
      } else {
        setName('');
        setDescription('');
        setPriority(100);
        setRuleType('suppression');
        setMatchFingerprint('');
        setMatchAlertname('');
        setMatchNamespace('');
        setMatchService('');
        setMatchSource('');
        setMatchPriority('');
        setMatchLabels('');
        setMatchFindingType('');
        setAction('suppress');
        setScoreAdjustment(0);
        setEffectiveUntil(null);
        setSchedule(newMaintenanceSchedule());
      }
      setApplyToExisting(rule?.apply_to_existing ?? false);
      setPreview(null);
    }
  }, [open, rule, isCreate]);

  // Fetch preview when applyToExisting is enabled and match criteria change
  const fetchPreview = useCallback(
    async (isCancelled: () => boolean = () => false) => {
      const hasMatchCriteria =
        matchFingerprint || matchAlertname || matchNamespace || matchService || matchSource || matchPriority || matchLabels || matchFindingType;
      if (!accountId || !applyToExisting || isMaintenance || !hasMatchCriteria || !ruleType || !action) {
        setPreview(null);
        return;
      }

      setPreviewLoading(true);
      try {
        const result = await apiTriage.previewTriageRule({
          cloud_account_id: accountId,
          rule_type: ruleType,
          action,
          match_fingerprint: matchFingerprint || undefined,
          match_alertname: matchAlertname || undefined,
          match_namespace: matchNamespace || undefined,
          match_service: matchService || undefined,
          match_source: matchSource || undefined,
          match_priority: matchPriority || undefined,
          match_labels: labelsToJson(matchLabels) || undefined,
          match_finding_type: matchFindingType || undefined,
        });
        if (!isCancelled()) {
          setPreview(result);
        }
      } catch (error) {
        console.error('Failed to fetch preview:', error);
        if (!isCancelled()) {
          setPreview(null);
        }
      } finally {
        if (!isCancelled()) {
          setPreviewLoading(false);
        }
      }
    },
    [
      accountId,
      ruleType,
      action,
      matchFingerprint,
      matchAlertname,
      matchNamespace,
      matchService,
      matchSource,
      matchPriority,
      matchLabels,
      matchFindingType,
      applyToExisting,
      isMaintenance,
    ]
  );

  useEffect(() => {
    if (open && applyToExisting) {
      let cancelled = false;
      const debounceTimer = setTimeout(() => fetchPreview(() => cancelled), 500);
      return () => {
        cancelled = true;
        clearTimeout(debounceTimer);
      };
    }
  }, [open, applyToExisting, fetchPreview]);

  useEffect(() => {
    if (ruleType === 'suppression') {
      setAction('suppress');
    } else if (ruleType === 'scoring') {
      setAction('adjust_score');
    } else if (ruleType === 'classification') {
      setAction('auto_classify_fp');
    } else if (ruleType === MAINTENANCE_RULE_TYPE) {
      setAction(MAINTENANCE_ACTION);
    }
  }, [ruleType]);

  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    apiTriage.listTriageSources(provider, accountId).then((sources) => {
      if (!cancelled) setSourceOptions(sources);
    });
    return () => {
      cancelled = true;
    };
  }, [open, provider, accountId]);

  const visibleSourceOptions = useMemo(() => {
    const opts = [{ label: 'Any', value: '' }, ...sourceOptions.map((s) => ({ label: s.label, value: s.value }))];
    // Keep an already-saved source selectable even if it isn't in the fetched set.
    if (matchSource && !opts.some((o) => o.value === matchSource)) {
      opts.push({ label: matchSource, value: matchSource });
    }
    return opts;
  }, [sourceOptions, matchSource]);

  const handleSubmit = async () => {
    if (!name.trim()) {
      snackbar.error('Rule name is required');
      return;
    }
    if (!accountId) {
      snackbar.error('Account ID is required to save rules');
      return;
    }
    if (!ruleType) {
      snackbar.error('Please select a rule type');
      return;
    }
    const hasMatchCriteria =
      matchFingerprint || matchAlertname || matchNamespace || matchService || matchSource || matchPriority || matchLabels || matchFindingType;
    if (!hasMatchCriteria) {
      snackbar.error('Please specify at least one match criterion');
      return;
    }
    if (isMaintenance) {
      const scheduleError = validateSchedule(schedule);
      if (scheduleError) {
        snackbar.error(scheduleError);
        return;
      }
    }
    setSubmitting(true);
    try {
      // Coerce transient string state ('', '-') back to numbers at submit time.
      const priorityNum = typeof priority === 'number' ? priority : parseInt(priority) || 100;
      const scoreAdjNum = typeof scoreAdjustment === 'number' ? scoreAdjustment : parseInt(scoreAdjustment) || 0;

      let actionValue: string | undefined;
      if (ruleType === 'scoring') {
        actionValue = JSON.stringify({ adjustment: scoreAdjNum });
      }

      const data: CreateTriageRuleInput = {
        cloud_account_id: accountId,
        rule_type: ruleType as CreateTriageRuleInput['rule_type'],
        action,
        match_fingerprint: matchFingerprint || undefined,
        match_alertname: matchAlertname || undefined,
        match_namespace: matchNamespace || undefined,
        match_service: matchService || undefined,
        match_source: matchSource || undefined,
        match_priority: matchPriority || undefined,
        match_labels: labelsToJson(matchLabels) || undefined,
        match_finding_type: matchFindingType || undefined,
        action_value: actionValue,
        priority: priorityNum,
        effective_until: effectiveUntil?.toISOString(),
        name: name || undefined,
        description: description || undefined,
        // The server refuses apply-to-existing for maintenance windows: the decision is made
        // once, when an alert arrives, from its fire time.
        apply_to_existing: isMaintenance ? false : applyToExisting,
        schedule: isMaintenance ? serializeSchedule(schedule) : undefined,
      };

      let result;
      if (isCreate) {
        result = await apiTriage.createTriageRule(data);
      } else {
        // Update existing rule
        const updateData: UpdateTriageRuleInput = {
          ...data,
          rule_id: rule!.id,
        };
        result = await apiTriage.updateTriageRule(updateData);
      }

      if (result?.success) {
        let successMsg = isCreate ? 'Rule created successfully' : 'Rule updated successfully';
        if (result.bulk_operation?.events_to_update) {
          successMsg += `. Applied to ${result.bulk_operation.events_to_update} existing events.`;
        }
        snackbar.success(successMsg);
        handleClose();
        onSuccess?.(result.rule);
      } else {
        snackbar.error(result?.error || 'Failed to save rule');
      }
    } catch (error) {
      // Log the message, not the Error object — Next's dev overlay promotes any
      // console.error(Error) to a blocking runtime-error screen, even though this
      // is an expected, already-handled validation/save failure (shown below via toast).
      console.error('Failed to save rule:', error instanceof Error ? error.message : error);
      snackbar.error(error instanceof Error && error.message ? error.message : 'Failed to save rule');
    } finally {
      setSubmitting(false);
    }
  };

  const renderActionConfig = () => {
    if (ruleType === 'suppression') {
      return (
        <RadioGroup value={action} onChange={(e) => setAction(e.target.value)}>
          {SUPPRESSION_ACTIONS.map((opt) => (
            <FormControlLabel
              key={opt.value}
              value={opt.value}
              control={<Radio size='small' />}
              label={
                <Box>
                  <Typography variant='body2' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>
                    {opt.label}
                  </Typography>
                  <Typography variant='caption' sx={{ color: ds.gray[600] }}>
                    {opt.description}
                  </Typography>
                </Box>
              }
              sx={{ alignItems: 'flex-start', mb: ds.space[2] }}
            />
          ))}
        </RadioGroup>
      );
    } else if (ruleType === 'scoring') {
      return (
        <Box>
          <Typography variant='body2' sx={{ mb: ds.space[4] }}>
            Adjust the event priority score:
          </Typography>
          <Input
            type='number'
            label='Score Adjustment'
            value={String(scoreAdjustment)}
            onChange={(value) => {
              // Allow transient '' / '-' so users can clear or start a negative number.
              if (value === '' || value === '-') {
                setScoreAdjustment(value);
              } else {
                const parsed = parseInt(value);
                setScoreAdjustment(isNaN(parsed) ? 0 : parsed);
              }
            }}
            size='sm'
            help='Positive = increase priority, Negative = decrease'
          />
        </Box>
      );
    } else if (ruleType === 'classification') {
      return (
        <RadioGroup value={action} onChange={(e) => setAction(e.target.value)}>
          {CLASSIFICATION_ACTIONS.map((opt) => (
            <FormControlLabel
              key={opt.value}
              value={opt.value}
              control={<Radio size='small' />}
              label={
                <Box>
                  <Typography variant='body2' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>
                    {opt.label}
                  </Typography>
                  <Typography variant='caption' sx={{ color: ds.gray[600] }}>
                    {opt.description}
                  </Typography>
                </Box>
              }
              sx={{ alignItems: 'flex-start', mb: ds.space[2] }}
            />
          ))}
        </RadioGroup>
      );
    } else if (ruleType === MAINTENANCE_RULE_TYPE) {
      return (
        <Box display='flex' flexDirection='column' gap={ds.space[4]}>
          <Callout tone='info' data-testid='maintenance-consequences'>
            <Typography variant='body2'>
              Alerts that match and fire inside the window do not send notifications. Their priority, incidents, automations and AI investigation are
              unchanged, and they stay in the inbox with a &apos;Notifications paused&apos; hint. Alerts after the window notify normally.
            </Typography>
          </Callout>
          <MaintenanceScheduleEditor value={schedule} onChange={setSchedule} />
        </Box>
      );
    }
    return null;
  };

  const renderPreviewContent = () => {
    if (previewLoading) {
      return (
        <Box display='flex' alignItems='center' gap={ds.space[4]}>
          <CircularProgress size={20} />
          <Typography variant='body2' sx={{ color: ds.gray[600] }}>
            Checking matching events...
          </Typography>
        </Box>
      );
    }

    if (preview) {
      return (
        <Box>
          <Typography variant='body2' sx={{ fontWeight: 'var(--ds-font-weight-semibold)', mb: ds.space[2] }}>
            {preview.matching_events_count} event{preview.matching_events_count !== 1 ? 's' : ''} will be affected
          </Typography>
          {preview.matching_events_count > 0 && (
            <>
              <Typography variant='caption' sx={{ color: ds.gray[600], display: 'block', mb: ds.space[2] }}>
                {preview.new_status === 'NO_CHANGE' ? (
                  'Priority score will be adjusted (no status change)'
                ) : (
                  <>
                    Status will change to: <strong>{preview.new_status}</strong>
                  </>
                )}
              </Typography>
              {preview.sample_events.length > 0 && (
                <Box mt={ds.space[2]}>
                  <Typography variant='caption' sx={{ color: ds.gray[600], fontWeight: 'var(--ds-font-weight-medium)' }}>
                    Sample matching events:
                  </Typography>
                  {preview.sample_events.slice(0, 3).map((event) => (
                    <Typography key={event.id} variant='caption' sx={{ display: 'block', color: ds.gray[700], ml: ds.space[2] }}>
                      • {event.title}
                      {event.namespace && ` (${event.namespace})`}
                    </Typography>
                  ))}
                  {preview.sample_events.length > 3 && (
                    <Typography variant='caption' sx={{ color: ds.gray[600], ml: ds.space[2] }}>
                      ... and {preview.matching_events_count - 3} more
                    </Typography>
                  )}
                </Box>
              )}
            </>
          )}
        </Box>
      );
    }

    return (
      <Typography variant='body2' sx={{ color: ds.gray[600] }}>
        Define match criteria above to see how many events will be affected
      </Typography>
    );
  };

  return (
    <Modal
      width='md'
      open={open}
      handleClose={handleClose}
      title={isCreate ? 'Create Triage Rule' : 'Edit Triage Rule'}
      contentStyles={{ padding: '0px' }}
      loader={submitting}
      actionButtons={
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: 'var(--ds-space-3)', p: 'var(--ds-space-3) var(--ds-space-5)' }}>
          <DsButton id='cancel' tone='secondary' size='md' onClick={handleClose} disabled={submitting}>
            Cancel
          </DsButton>
          <DsButton id='submit' tone='primary' size='md' onClick={handleSubmit} disabled={submitting}>
            {isCreate ? 'Create Rule' : 'Save Changes'}
          </DsButton>
        </Box>
      }
    >
      <Box p={ds.space[5]} sx={{ maxHeight: '70vh', overflowY: 'auto', display: 'flex', flexDirection: 'column', gap: ds.space[6] }}>
        <BlockWithHeading number={1} heading='Basic Information' isExpandable={false}>
          <Box display='flex' flexDirection='column' gap={ds.space[4]}>
            <Input label='Rule Name' value={name} onChange={setName} size='sm' placeholder='e.g., Suppress maintenance alerts' required />
            <Input label='Description' value={description} onChange={setDescription} type='textarea' rows={2} size='sm' />
            <Input
              type='number'
              label='Priority'
              value={String(priority)}
              onChange={(value) => {
                // Allow transient '' during typing so users can clear and retype.
                if (value === '') {
                  setPriority(value);
                } else {
                  const parsed = parseInt(value);
                  setPriority(isNaN(parsed) ? 100 : parsed);
                }
              }}
              size='sm'
              help='Lower numbers are evaluated first'
            />
          </Box>
        </BlockWithHeading>

        <BlockWithHeading number={2} heading='Rule Type' isExpandable={false}>
          <Tabs
            value={ruleType}
            onChange={setRuleType}
            behavior='filter'
            variant='secondary'
            ariaLabel='Rule type'
            options={ruleTypeTabOptions(isCreate || !rule ? null : rule.rule_type === MAINTENANCE_RULE_TYPE)}
          />
          <Box mt={ds.space[3]}>
            <Callout tone='info'>{RULE_TYPES.find((t) => t.value === ruleType)?.description}</Callout>
          </Box>
          {!isCreate && rule ? (
            <Typography variant='caption' sx={{ color: ds.gray[600], display: 'block', mt: ds.space[2] }}>
              {rule.rule_type === MAINTENANCE_RULE_TYPE
                ? 'A maintenance window rule cannot be changed to another type. Create a new rule instead.'
                : 'A rule cannot be changed into a maintenance window. Create a new rule instead.'}
            </Typography>
          ) : null}
        </BlockWithHeading>

        <BlockWithHeading number={3} heading='Match Criteria' isExpandable={true} defaultStateOfExpand={true}>
          <Typography variant='body2' sx={{ color: ds.gray[600], mb: ds.space[4] }}>
            Define which events this rule applies to. At least one criterion is required.
          </Typography>
          <Box display='flex' flexDirection='column' gap={ds.space[4]}>
            <Input label='Fingerprint (exact match)' value={matchFingerprint} onChange={setMatchFingerprint} size='sm' />
            <Input label='Alert Name (regex)' value={matchAlertname} onChange={setMatchAlertname} size='sm' placeholder='e.g., KubePodCrashLooping' />
            <Input label='Namespace (exact match)' value={matchNamespace} onChange={setMatchNamespace} size='sm' placeholder='e.g., kube-system' />
            <Input label='Service (regex)' value={matchService} onChange={setMatchService} size='sm' />
            <Select label='Source' value={matchSource} size='sm' options={visibleSourceOptions} onChange={(next) => setMatchSource(next)} />
            <Select
              label='Priority'
              value={matchPriority}
              size='sm'
              options={[
                { label: 'Any', value: '' },
                { label: 'High', value: 'HIGH' },
                { label: 'Medium', value: 'MEDIUM' },
                { label: 'Low', value: 'LOW' },
                { label: 'Info', value: 'INFO' },
                { label: 'Debug', value: 'DEBUG' },
              ]}
              onChange={(next) => setMatchPriority(next)}
            />
            <Input
              label='Labels (key:value, comma-separated)'
              value={matchLabels}
              onChange={setMatchLabels}
              size='sm'
              placeholder='env:production,team:platform'
            />
            <Input label='Finding Type' value={matchFindingType} onChange={setMatchFindingType} size='sm' />
          </Box>
        </BlockWithHeading>

        <BlockWithHeading number={4} heading={isMaintenance ? 'Schedule' : 'Action'} isExpandable={false}>
          {renderActionConfig()}
        </BlockWithHeading>

        {!isMaintenance && (
          <BlockWithHeading number={5} heading='Apply to Existing Events' isExpandable={false}>
            <Box display='flex' alignItems='center' gap={ds.space[4]} mb={ds.space[4]}>
              <Switch checked={applyToExisting} onChange={(_e, checked) => setApplyToExisting(checked)} />
              <Box>
                <Typography variant='body2' sx={{ fontWeight: 'var(--ds-font-weight-medium)' }}>
                  Apply this rule to existing events
                </Typography>
                <Typography variant='caption' sx={{ color: ds.gray[600] }}>
                  Update matching events that are currently open
                </Typography>
              </Box>
            </Box>

            {applyToExisting && (
              <Box
                p={ds.space[4]}
                sx={{
                  bgcolor: ds.blue[100],
                  borderRadius: 'var(--ds-radius-lg)',
                  border: `1px solid ${ds.blue[500]}`,
                }}
              >
                {renderPreviewContent()}
              </Box>
            )}
          </BlockWithHeading>
        )}

        <BlockWithHeading number={isMaintenance ? 5 : 6} heading='Expiration (Optional)' isExpandable={true} defaultStateOfExpand={false}>
          <Typography variant='body2' sx={{ color: ds.gray[600], mb: ds.space[4] }}>
            Set an expiration date for temporary rules.
          </Typography>
          <CustomDateTimePicker
            id='triage-expires-at'
            label='Expires At'
            value={effectiveUntil ? dayjs(effectiveUntil) : null}
            onChange={(newValue: import('dayjs').Dayjs | null) => setEffectiveUntil(newValue ? newValue.toDate() : null)}
            minDate={undefined}
            minDateTime={dayjs()}
            maxDateTime={undefined}
            componentsProps={undefined}
          />
        </BlockWithHeading>
      </Box>
    </Modal>
  );
};

export default TriageRuleModal;
