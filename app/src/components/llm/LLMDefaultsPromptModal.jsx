import React from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { Checkbox } from '@ui/Checkbox';
import { ds } from '@utils/colors';
import LLMDefaultsSummary from './LLMDefaultsSummary';

/**
 * The save-time popup of an LLM integration change, driven by a prompt from
 * decideLLMDefaultsPrompt. Presentational: the caller owns the ticks and the
 * save. Shared by the v2 credential forms; the classic AddLLMConfigModal still
 * carries its own copy until it migrates.
 */
const LLMDefaultsPromptModal = ({ prompt, report, saving, onBack, onChange, onConfirm }) => {
  if (!prompt) {
    return null;
  }
  const { kind, tenantDefault, accountDefault, askAccountDefault } = prompt;
  const title =
    kind === 'blocked'
      ? 'Accounts would have no LLM'
      : kind === 'first'
      ? report.env_configured
        ? 'Make this the organisation default?'
        : 'Your organisation has no default LLM'
      : 'Save and change defaults?';

  return (
    <Modal
      width='sm'
      open
      onClose={onBack}
      title={title}
      actionButtons={
        kind === 'blocked' ? (
          <Button id='llm-defaults-prompt-ok-btn' tone='secondary' size='md' onClick={onBack}>
            Back
          </Button>
        ) : (
          <>
            <Button id='llm-defaults-prompt-back-btn' tone='secondary' size='md' onClick={onBack} disabled={saving}>
              Back
            </Button>
            <Button
              id='llm-defaults-prompt-save-btn'
              tone='primary'
              size='md'
              loading={saving}
              onClick={() => onConfirm(tenantDefault, accountDefault)}
            >
              Save
            </Button>
          </>
        )
      }
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[4] }}>
        {kind === 'first' && (
          <>
            <Typography sx={{ fontSize: ds.text.body, color: ds.gray[700], lineHeight: 1.5 }}>
              {report.env_configured
                ? "Accounts that don't have their own default currently use the LLM provided by the platform. Make this config the organisation default to switch them to it."
                : "Your organisation doesn't have a default LLM yet. Accounts that don't have their own default can't use AI features until you set one. You can make this config the default below."}
            </Typography>
            <Checkbox
              id='llm-defaults-prompt-tenant-default'
              size='sm'
              checked={tenantDefault}
              onChange={(v) => onChange({ tenantDefault: v })}
              label='Use this config as the organisation default'
            />
            {askAccountDefault && (
              <Checkbox
                id='llm-defaults-prompt-account-default'
                size='sm'
                checked={!!accountDefault}
                onChange={(v) => onChange({ accountDefault: v })}
                label='Use as the default for the selected accounts'
              />
            )}
          </>
        )}
        <LLMDefaultsSummary report={report} action='save' />
      </Box>
    </Modal>
  );
};

LLMDefaultsPromptModal.propTypes = {
  prompt: PropTypes.shape({
    kind: PropTypes.oneOf(['blocked', 'first', 'confirm']).isRequired,
    tenantDefault: PropTypes.bool,
    accountDefault: PropTypes.bool,
    askAccountDefault: PropTypes.bool,
  }),
  report: PropTypes.object,
  saving: PropTypes.bool,
  onBack: PropTypes.func.isRequired,
  onChange: PropTypes.func.isRequired,
  onConfirm: PropTypes.func.isRequired,
};

export default LLMDefaultsPromptModal;
