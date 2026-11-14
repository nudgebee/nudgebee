import React, { useEffect, useState } from 'react';
import PropTypes from 'prop-types';
import { Box, Typography } from '@mui/material';
import FilterDropdown from '@ui/FilterDropdown';
import { Label } from '@ui/Label';
import { ds } from '@utils/colors';
import apiIntegrations from '@api1/integrations';
import { autogenFormValues } from '@components/integrations/form/schemaForm';
import { orgAccessCards, parseOrgMapping, writeOrgAccess, SL1_CONNECTION_KEYS } from './scienceLogicAccounts';

const EMPTY = { options: [], message: '', loading: false };

const optionLabel = (o) => `${o.label} (${o.value})`;
const valuesOf = (selection) => (Array.isArray(selection) ? selection : []).map((v) => String(v && typeof v === 'object' ? v.value : v));

// ScienceLogicOrgAccess edits organization_account_mapping as one card per
// account selected in the SL1 dialog: the SL1 organizations a customer account
// may read and, for a Kubernetes account, its SL1 cluster. The choices are read
// from SL1 with the dialog's connection once it has been tested.
const ScienceLogicOrgAccess = ({ value, onChange, formValues, config, accountOptions, unlocked, disabled }) => {
  const mapping = parseOrgMapping(value);
  const cards = orgAccessCards({ selected: formValues?.account_id, owner: formValues?.owner_account_id, mapping: mapping || [], accountOptions });

  // Keep the stored list in step with the cards when the selection or the
  // service provider changes, so an account taken out loses its access (all of
  // them included). The edit form fills the selection and the saved list in the
  // same update, so there is no moment with a saved list and no accounts.
  const selectionKey = cards.map((c) => `${c.accountId}:${c.owner}`).join('|');
  useEffect(() => {
    if (mapping === null) return;
    const next = writeOrgAccess(cards);
    if (next !== (value || '')) onChange(next);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectionKey]);

  const [orgs, setOrgs] = useState(EMPTY);
  const [clusters, setClusters] = useState(EMPTY);
  // Every one of these fields is a connection field: editing it locks the cards
  // until Test Connection passes again, so typing never reaches SL1.
  const connection = autogenFormValues(config, formValues, SL1_CONNECTION_KEYS);
  const connectionKey = JSON.stringify(connection);
  useEffect(() => {
    if (!unlocked) {
      setOrgs(EMPTY);
      setClusters(EMPTY);
      return undefined;
    }
    let cancelled = false;
    setOrgs({ ...EMPTY, loading: true });
    setClusters({ ...EMPTY, loading: true });
    const load = (fn, set) =>
      apiIntegrations.getAutogenOptions({ autogen_func: fn, form_values: connection }).then((res) => {
        if (!cancelled) set({ options: Array.isArray(res?.options) ? res.options : [], message: res?.message || '', loading: false });
      });
    load('listSL1Organizations', setOrgs);
    load('listSL1Clusters', setClusters);
    return () => {
      cancelled = true;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [unlocked, connectionKey]);

  const update = (accountId, patch) => onChange(writeOrgAccess(cards.map((c) => (c.accountId === accountId ? { ...c, ...patch } : c))));

  const setOrgIds = (card, selection) => {
    const orgIds = valuesOf(selection);
    // A cluster outside the account's organizations is not one it may read.
    const cluster = clusters.options.find((o) => o.value === card.clusterId);
    const keepCluster = !cluster || !cluster.group || orgIds.includes(cluster.group);
    update(card.accountId, { orgIds, clusterId: keepCluster ? card.clusterId : '' });
  };

  // Typing IDs is the fallback when SL1 can't list them.
  const typeOrgs = unlocked && !orgs.loading && orgs.options.length === 0;
  const typeClusters = unlocked && !clusters.loading && clusters.options.length === 0;
  const orgOptions = orgs.options.map((o) => ({ label: optionLabel(o), value: o.value }));
  const clusterOptionsFor = (card) =>
    clusters.options.filter((o) => card.owner || !o.group || card.orgIds.includes(o.group)).map((o) => ({ label: optionLabel(o), value: o.value }));

  const help = { fontSize: 'var(--ds-text-small)', color: ds.gray[400] };
  const fieldLabel = { fontSize: 'var(--ds-text-small)', color: ds.gray[600], mb: ds.space[1] };

  return (
    <Box data-testid='sl1-org-access'>
      <Typography sx={{ color: ds.brand[500], fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-medium)', mb: ds.space[1] }}>
        SL1 organization access
      </Typography>
      <Typography sx={{ ...help, mb: ds.space[3] }}>
        Choose which SL1 organizations each selected account may read. An account with no organization reads nothing from SL1.
      </Typography>
      {!unlocked && (
        <Typography sx={{ ...help, mb: ds.space[3] }}>Run Test Connection to load your SL1 organizations and Kubernetes clusters.</Typography>
      )}
      {unlocked && orgs.message && <Typography sx={{ ...help, mb: ds.space[3] }}>{orgs.message}</Typography>}
      {mapping === null && (
        <Typography sx={{ ...help, color: ds.red[500], mb: ds.space[3] }}>
          The saved organization access could not be read; choosing organizations below replaces it.
        </Typography>
      )}
      {cards.length === 0 && <Typography sx={help}>Select accounts above to choose what each may read.</Typography>}
      {cards.map((card) => {
        const noAccess = !card.owner && card.orgIds.length === 0;
        const showCluster = card.kubernetes || card.owner || !!card.clusterId;
        const tone = card.owner ? ds.brand : noAccess ? ds.amber : ds.blue;
        return (
          <Box
            key={card.accountId}
            data-testid={`sl1-org-card-${card.accountId}`}
            sx={{
              border: `1px solid ${tone[300]}`,
              backgroundColor: tone[100],
              borderRadius: 'var(--ds-radius-lg)',
              p: ds.space[4],
              mb: ds.space[3],
            }}
          >
            <Box sx={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', mb: ds.space[3], gap: ds.space[2] }}>
              <Typography sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-semibold)' }}>{card.name}</Typography>
              {card.owner ? <Label tone='info'>Service provider</Label> : card.kubernetes ? <Label tone='neutral'>Kubernetes</Label> : null}
            </Box>
            {card.owner && (
              <Typography sx={{ ...help, color: ds.gray[600], mb: showCluster ? ds.space[3] : 0 }}>Reads every SL1 organization.</Typography>
            )}
            <Box sx={{ display: 'flex', gap: ds.space[3], flexWrap: 'wrap' }}>
              {!card.owner && (
                <Box sx={{ flex: '1 1 260px', minWidth: 0 }}>
                  <Typography sx={fieldLabel}>SL1 organizations</Typography>
                  <FilterDropdown
                    label='SL1 organizations'
                    placeholder={typeOrgs ? 'Type an organization ID' : 'Select organizations'}
                    multiple
                    freeSolo={typeOrgs}
                    options={orgOptions}
                    value={card.orgIds}
                    onSelect={(_e, selection) => setOrgIds(card, selection)}
                    isOptionsLoading={orgs.loading}
                    sx={{ width: '100%' }}
                    disabled={disabled || !unlocked}
                  />
                  {noAccess && (
                    <Typography sx={{ fontSize: 'var(--ds-text-caption)', color: ds.amber[700], mt: ds.space[1] }}>
                      Reads nothing from SL1 until you pick an organization.
                    </Typography>
                  )}
                </Box>
              )}
              {showCluster && (
                <Box sx={{ flex: '1 1 260px', minWidth: 0 }}>
                  <Typography sx={fieldLabel}>{card.owner ? 'Kubernetes cluster (optional)' : 'Kubernetes cluster'}</Typography>
                  <FilterDropdown
                    label='Kubernetes cluster'
                    placeholder={typeClusters ? "Type the cluster's SL1 device ID" : 'Select a cluster'}
                    freeSolo={typeClusters}
                    options={clusterOptionsFor(card)}
                    value={card.clusterId || null}
                    onSelect={(_e, selection) => update(card.accountId, { clusterId: valuesOf([selection].filter((v) => v != null))[0] || '' })}
                    isOptionsLoading={clusters.loading}
                    sx={{ width: '100%' }}
                    disabled={disabled || !unlocked || noAccess}
                  />
                </Box>
              )}
            </Box>
          </Box>
        );
      })}
    </Box>
  );
};

ScienceLogicOrgAccess.propTypes = {
  value: PropTypes.string,
  onChange: PropTypes.func.isRequired,
  formValues: PropTypes.object,
  config: PropTypes.object,
  accountOptions: PropTypes.array,
  unlocked: PropTypes.bool,
  disabled: PropTypes.bool,
};

export default ScienceLogicOrgAccess;
