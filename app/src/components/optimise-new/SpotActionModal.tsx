import { useEffect, useMemo, useState } from 'react';
import { useRouter } from 'next/router';
import { Box, Typography } from '@mui/material';
import { Modal } from '@ui/Modal';
import { Button } from '@ui/Button';
import { CodeBlock } from '@ui/CodeBlock';
import { Skeleton } from '@ui/Skeleton';
import { toast } from '@ui/Toast';
import { useData } from '@context/DataContext';
import { formatCurrency } from '@shared/format/Currency';
import { getSpotCapacity, type SpotCapacity } from '@api1/kubernetes/spotCapacity';
import { ds } from 'src/utils/colors';
import { safeParseJSON } from './utils';
import { addCapacityStepFor, buildSpotPatchCommand, rolloutNoteFor, spotTargetFor, spotWorkloadOf } from './spotActions';

interface SpotActionModalProps {
  open: boolean;
  onClose: () => void;
  recommendation: any;
  onCreateTicket?: (rec: any) => void;
}

const copyCommand = async (command: string) => {
  try {
    await navigator.clipboard.writeText(command);
    toast.success('Command copied');
  } catch {
    toast.error('Could not copy the command');
  }
};

const Facts = ({ facts }: { facts: Array<{ label: string; value: string }> }) => (
  <Box component='dl' sx={{ m: 0, display: 'grid', gridTemplateColumns: 'max-content 1fr', columnGap: ds.space[4], rowGap: ds.space[1] }}>
    {facts.map((fact) => (
      <Box key={fact.label} sx={{ display: 'contents' }}>
        <Typography component='dt' variant='body2' sx={{ color: ds.gray[600] }}>
          {fact.label}
        </Typography>
        <Typography component='dd' variant='body2' sx={{ m: 0, color: ds.gray[700], fontWeight: ds.weight.medium, wordBreak: 'break-word' }}>
          {fact.value}
        </Typography>
      </Box>
    ))}
  </Box>
);

// Opened from "Move to Spot". Reads the cluster's spot nodes, then either
// offers the patch that moves the workload or, when the cluster has no spot
// nodes, the step that adds some. It changes nothing in the cluster itself.
const SpotActionModal = ({ open, onClose, recommendation: rec, onCreateTicket }: SpotActionModalProps) => {
  const router = useRouter();
  const { allCluster, selectedCluster } = useData();
  const accountId = rec?.account_id || '';
  const cluster = useMemo(
    () => (allCluster || []).find((c: any) => c?.value === accountId) || (selectedCluster?.value === accountId ? selectedCluster : null),
    [allCluster, selectedCluster, accountId]
  );
  const [capacity, setCapacity] = useState<SpotCapacity | null>(null);
  const [loading, setLoading] = useState(true);

  useEffect(() => {
    if (!open) return;
    let live = true;
    setLoading(true);
    getSpotCapacity(accountId).then((value) => {
      if (!live) return;
      setCapacity(value);
      setLoading(false);
    });
    return () => {
      live = false;
    };
  }, [open, accountId]);

  const workload = spotWorkloadOf(rec);
  const payload = safeParseJSON(rec?.recommendation) || {};
  const noSpotNodes = capacity != null && capacity.spotNodes === 0;
  const target = spotTargetFor(capacity, cluster?.k8s_provider || '');
  const patch = buildSpotPatchCommand(workload, target);
  const step = noSpotNodes ? addCapacityStepFor(rec, cluster) : null;
  const savings = Number(rec?.estimated_savings);

  const ticketButton = onCreateTicket && (
    <Button
      tone='secondary'
      size='sm'
      id='spot-action-create-ticket'
      disabled={!!rec?.ticket?.ticket_id}
      tooltip={rec?.ticket?.ticket_id ? `Ticket already created: ${rec.ticket.ticket_id}` : undefined}
      onClick={() => {
        onClose();
        onCreateTicket(rec);
      }}
    >
      Create Ticket
    </Button>
  );

  const command = noSpotNodes ? (step?.kind === 'command' ? step.command : null) : patch;
  const footer = (
    <Box sx={{ display: 'flex', justifyContent: 'flex-end', gap: ds.space[2], width: '100%' }}>
      {ticketButton}
      {step?.kind === 'node-pools' && (
        <Button
          tone='primary'
          size='sm'
          id='spot-action-open-node-pools'
          onClick={() => {
            onClose();
            router.push(`/kubernetes/details/${accountId}#optimize/auto-scaler`);
          }}
        >
          Open Auto Scaler
        </Button>
      )}
      {command && (
        <Button tone='primary' size='sm' id='spot-action-copy-command' onClick={() => copyCommand(command)}>
          Copy Command
        </Button>
      )}
    </Box>
  );

  const kindLabel = workload.kind ? workload.kind.toLowerCase() : 'workload';
  const workloadRef = workload.namespace ? `${workload.namespace}/${workload.name}` : workload.name;

  const body = (() => {
    if (loading) {
      return <Skeleton shape='rect' height={160} />;
    }
    if (noSpotNodes) {
      return (
        <>
          <Typography variant='body2' sx={{ color: ds.gray[700] }}>
            This cluster has no spot nodes yet, so {workload.name || 'this workload'} has nowhere to move. Add spot capacity, then come back to move
            the workload.
          </Typography>
          {step?.kind === 'node-pools' && (
            <Typography variant='body2' sx={{ color: ds.gray[700] }}>
              This cluster runs Karpenter: add spot to a node pool&apos;s capacity types under Auto Scaler → Node Pool.
            </Typography>
          )}
          {step && step.kind !== 'node-pools' && (
            <Typography variant='body2' sx={{ color: ds.gray[700] }}>
              {step.intro}
            </Typography>
          )}
          {step?.kind === 'command' && (
            <CodeBlock code={step.command} language='bash' tone='dark' wrap copyToast='Command copied' data-testid='spot-add-capacity-command' />
          )}
        </>
      );
    }
    const facts = [
      {
        label: 'Workload',
        value: `${workload.kind ? `${workload.kind} ` : ''}${workloadRef}${payload?.total_pods ? ` · ${payload.total_pods} pods` : ''}`,
      },
      ...(payload?.node_type || payload?.node_flavor
        ? [{ label: 'Runs on now', value: [payload.node_type, payload.node_flavor].filter(Boolean).join(' · ') }]
        : []),
      ...(target.observed && capacity
        ? [{ label: 'Spot nodes in cluster', value: `${capacity.spotNodes} (${target.terms.map((t) => `${t.key}=${t.value}`).join(', ')})` }]
        : []),
      ...(Number.isFinite(savings) && savings > 0 ? [{ label: 'Est. savings', value: `${formatCurrency(savings)} /mo` }] : []),
    ];
    return (
      <>
        <Typography variant='body2' sx={{ color: ds.gray[700] }}>
          Adds a spot node preference to {kindLabel} {workloadRef}. Pods prefer spot nodes and run on on-demand nodes when no spot node has room.
        </Typography>
        <Facts facts={facts} />
        {patch ? (
          <>
            <CodeBlock code={patch} language='bash' tone='dark' wrap copyToast='Command copied' data-testid='spot-patch-command' />
            <Typography variant='body2' sx={{ color: ds.gray[600] }} data-testid='spot-patch-note'>
              {rolloutNoteFor(workload.kind)} It replaces any preferred node affinity the workload already has
              {target.tolerations.length > 0 ? ', and its tolerations' : ''}. If the manifest lives in Git, add the same change there so a redeploy
              keeps it.
            </Typography>
          </>
        ) : (
          <Typography variant='body2' sx={{ color: ds.gray[600] }}>
            This recommendation does not name the workload&apos;s kind, so there is no command to show. A ticket carries it to the team that owns it.
          </Typography>
        )}
        {capacity == null && (
          <Typography variant='body2' sx={{ color: ds.gray[600] }} data-testid='spot-capacity-unknown'>
            This cluster&apos;s spot nodes could not be read, so the command uses the usual spot labels for {cluster?.k8s_provider || 'EKS'}.
          </Typography>
        )}
      </>
    );
  })();

  return (
    <Modal
      width='sm'
      open={open}
      handleClose={onClose}
      title={noSpotNodes ? 'Add Spot Capacity' : `Move ${workload.name || 'Workload'} to Spot`}
      actionButtons={loading ? undefined : footer}
      isConfirmRequired={false}
      isCancelRequired={false}
    >
      <Box sx={{ display: 'flex', flexDirection: 'column', gap: ds.space[3] }} id='spot-action-modal'>
        {body}
      </Box>
    </Modal>
  );
};

export default SpotActionModal;
