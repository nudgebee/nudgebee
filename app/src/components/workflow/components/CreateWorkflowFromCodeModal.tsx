import React, { useEffect, useMemo, useState } from 'react';
import { Box, Typography } from '@mui/material';
import * as jsYaml from 'js-yaml';
import { useRouter } from 'next/router';
import { CodeEditor } from '@ui/CodeEditor';
import { Modal } from '@ui/Modal';
import { Banner } from '@ui/Banner';
import { Button } from '@ui/Button';
import { snackbar } from '@shared/snackbarService';
import { ds } from 'src/utils/colors';
import { Toggle } from '@ui/Toggle';
import { parseAutomationsFromCode, topLevelAutomations } from '../workflowExport';
import { importAutomations } from '../automationImport';

type CodeFormat = 'json' | 'yaml';

interface CreateWorkflowFromCodeModalProps {
  open: boolean;
  onClose: () => void;
  accountId: string;
  onCreated?: () => void;
}

const quoteNames = (items: Array<string | { name: string }>) => items.map((item) => `"${typeof item === 'string' ? item : item.name}"`).join(', ');

const DEFAULT_JSON = JSON.stringify(
  {
    name: 'New Automation',
    definition: {
      version: 'v1',
      timeout: '5m',
      inputs: [],
      output: {},
      tasks: [],
      triggers: [{ type: 'manual', params: {} }],
    },
  },
  null,
  2
);

const DEFAULT_YAML = `name: New Automation
definition:
  version: v1
  timeout: 5m
  inputs: []
  output: {}
  tasks: []
  triggers:
    - type: manual
      params: {}
`;

const CreateWorkflowFromCodeModal: React.FC<CreateWorkflowFromCodeModalProps> = ({ open, onClose, accountId, onCreated }) => {
  const router = useRouter();
  const [format, setFormat] = useState<CodeFormat>('json');
  const [jsonText, setJsonText] = useState<string>(DEFAULT_JSON);
  const [yamlText, setYamlText] = useState<string>(DEFAULT_YAML);
  const [parseError, setParseError] = useState<string>('');
  const [submitting, setSubmitting] = useState<boolean>(false);

  useEffect(() => {
    if (open) {
      setFormat('json');
      setJsonText(DEFAULT_JSON);
      setYamlText(DEFAULT_YAML);
      setParseError('');
      setSubmitting(false);
    }
  }, [open]);

  const currentText = format === 'json' ? jsonText : yamlText;

  const validate = (value: string, fmt: CodeFormat) => {
    if (!value.trim()) {
      setParseError('');
      return;
    }
    try {
      if (fmt === 'json') {
        JSON.parse(value);
      } else {
        jsYaml.load(value);
      }
      setParseError('');
    } catch (err: any) {
      setParseError(err?.message || `Invalid ${fmt.toUpperCase()}`);
    }
  };

  const handleChange = (value: string) => {
    if (format === 'json') {
      setJsonText(value);
    } else {
      setYamlText(value);
    }
    validate(value, format);
  };

  const handleFormatChange = (next: string) => {
    if (next === format) return;
    const nextFormat = next as CodeFormat;
    setFormat(nextFormat);
    validate(nextFormat === 'json' ? jsonText : yamlText, nextFormat);
  };

  const formatOptions = useMemo(
    () => [
      { value: 'json', label: 'JSON' },
      { value: 'yaml', label: 'YAML' },
    ],
    []
  );

  const handleCreate = async () => {
    let parsed: any;
    try {
      parsed = format === 'json' ? JSON.parse(currentText) : jsYaml.load(currentText);
    } catch (err: any) {
      setParseError(err?.message || `Invalid ${format.toUpperCase()}`);
      return;
    }

    const pasted = parseAutomationsFromCode(parsed, format);
    if ('error' in pasted) {
      snackbar.error(pasted.error);
      return;
    }

    setSubmitting(true);
    try {
      const result = await importAutomations(accountId, pasted.requests);
      if ('error' in result) {
        snackbar.error(result.error);
        return;
      }
      const { created, skipped, failed, notTried } = result;
      if (created.length > 0) onCreated?.();

      if (failed) {
        const done = created.length > 0 ? ` Created before it: ${quoteNames(created)}.` : '';
        const left = notTried.length > 0 ? ` Not created yet: ${quoteNames(notTried)}.` : '';
        const retry = created.length > 0 ? ' Fix it and create again: automations that already exist are skipped.' : '';
        snackbar.error(`Could not create "${failed.name}": ${failed.message.replace(/[.\s]+$/, '')}.${done}${left}${retry}`);
        return;
      }
      if (created.length === 0) {
        // Nothing new: the modal stays open, so a copy meant to be separate can be renamed.
        snackbar.warning(
          skipped.length === 1
            ? `An automation named "${skipped[0].name}" already exists here, so nothing was created.`
            : `Nothing was created: all ${skipped.length} automations already exist here (${quoteNames(skipped)}).`
        );
        return;
      }

      const already =
        skipped.length > 0 ? ` Skipped ${skipped.length} that already exist${skipped.length === 1 ? 's' : ''}: ${quoteNames(skipped)}.` : '';
      snackbar.success(
        created.length === 1 && pasted.requests.length === 1
          ? `Automation "${created[0].name}" created successfully`
          : `Created ${created.length} automation${created.length === 1 ? '' : 's'}: ${quoteNames(created)}.${already}`
      );
      onClose();
      // Open the automation the paste was for, when that one is new: the only top-level one.
      const topLevel = topLevelAutomations(pasted.requests, accountId);
      const opened = topLevel.length === 1 ? created.find((item) => item.name === topLevel[0].name) : undefined;
      if (opened) router.push(`/automation/${encodeURIComponent(opened.id)}?accountId=${encodeURIComponent(accountId)}`);
    } catch (err: any) {
      snackbar.error(err?.message || 'Failed to create automation');
    } finally {
      setSubmitting(false);
    }
  };

  const isValid = !parseError && currentText.trim().length > 0;
  const formatLabel = format.toUpperCase();
  const containerWord = format === 'json' ? 'object' : 'mapping';

  return (
    <Modal
      open={open}
      handleClose={onClose}
      width='lg'
      hideTitleBackground={true}
      title='Create Automation from Code'
      subtitle='Paste or edit the automation definition below'
      actionButtons={
        <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: 'var(--ds-space-3)', padding: 'var(--ds-space-3) var(--ds-space-5)' }}>
          <Button id='wf-code-cancel-btn' tone='secondary' size='md' onClick={onClose} disabled={submitting}>
            Cancel
          </Button>
          <Button id='wf-code-create-btn' tone='primary' size='md' onClick={handleCreate} disabled={!isValid || submitting} loading={submitting}>
            Create Automation
          </Button>
        </Box>
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-3)', padding: 'var(--ds-space-4) 0' }}>
        <Box id='wf-code-format-tabs' sx={{ display: 'flex', justifyContent: 'flex-start' }}>
          <Toggle options={formatOptions} activeValue={format} onChange={handleFormatChange} size='sm' width='180px' />
        </Box>

        {parseError && (
          <Banner
            tone='critical'
            surface='section'
            message={
              <>
                <strong>{formatLabel} Parse Error:</strong> {parseError}
              </>
            }
          />
        )}
        <CodeEditor
          value={currentText}
          onChange={handleChange}
          language={format}
          height='480px'
          showLanguageLabel={false}
          error={Boolean(parseError)}
        />
        <Typography sx={{ fontSize: 'var(--ds-text-small)', color: ds.gray[400] }}>
          The {formatLabel} must include a <strong>name</strong> string and a <strong>definition</strong> {containerWord}.{' '}
          <strong>description</strong>, <strong>tags</strong> and <strong>status</strong> are optional. To create several at once, paste a list of
          them, as Copy JSON gives for an automation that calls others: each is created after the automations it calls, and one whose name already
          exists here is skipped, not duplicated.
        </Typography>
      </Box>
    </Modal>
  );
};

export default CreateWorkflowFromCodeModal;
