import React from 'react';
import { Box, Stack } from '@mui/material';
import { Chip } from '@ui/Chip';
import { ds } from '@utils/colors';
import ProvidersTable from './ProvidersTable';

/**
 * LLM configuration v2 (LLM_CONFIG_V2 flag): the provider-grouped view with
 * in-place add / edit / delete of credentials and models (step 1) and each
 * credential's account scope and defaults (step 2, the Accounts action).
 */
const LLMConfigurationScreen = ({ stickyTable = false }) => (
  <Box>
    <Stack direction='row' spacing={1} alignItems='center' useFlexGap flexWrap='wrap' sx={{ mb: ds.space[3] }}>
      <Chip size='sm' variant='tag' tone='info'>
        1 · Add your provider and select its models
      </Chip>
      <Box component='span' sx={{ color: ds.gray[500] }}>
        →
      </Box>
      <Chip size='sm' variant='tag' tone='info'>
        2 · Map credentials to your accounts
      </Chip>
    </Stack>
    <ProvidersTable stickyTable={stickyTable} />
  </Box>
);

export default LLMConfigurationScreen;
