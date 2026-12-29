import { Box, Typography } from '@mui/material';
import { ds } from 'src/utils/colors';
import { SavingsFooter, SectionTitle, MetricRow } from './evidencePrimitives';
import ArrowForwardIcon from '@mui/icons-material/ArrowForward';
import BarChartIcon from '@mui/icons-material/BarChart';
import TrendingUpIcon from '@mui/icons-material/TrendingUp';
import BoltIcon from '@mui/icons-material/Bolt';
import { safeParseJSON } from '@components/optimise-new/utils';
import { parseDateValue } from '@shared/format/Datetime';

interface ReplicaRightSizingEvidenceProps {
  recommendation: any;
  estimatedSavings?: number;
}

const ReplicaRightSizingEvidence = ({ recommendation, estimatedSavings }: ReplicaRightSizingEvidenceProps) => {
  const parsed = safeParseJSON(recommendation);
  if (!parsed) return null;
  // The payload nests the analysis under a `recommendation` key
  // ({kind, metadata, recommendation}); fall back to the root for older flat recs.
  const rec = parsed.recommendation && typeof parsed.recommendation === 'object' ? parsed.recommendation : parsed;

  const allocatedReplica = rec.allocated_replica ?? rec.allocated?.[rec.allocated?.length - 1]?.replicas;
  const recommendedReplica = rec.recommended_replica ?? rec.recommended?.[rec.recommended?.length - 1]?.replicas;
  const recommendedType = rec.recommended_type || '';
  const duration = rec.duration || '7';
  const errorMsg = rec.error;

  // Extract evidence summary (latest values)
  const evidence = Array.isArray(rec.evidence) ? rec.evidence : [];
  const latestEvidence = evidence.length > 0 ? evidence[evidence.length - 1] : null;

  // Chart data for allocated vs recommended replicas over time
  const allocatedSeries = Array.isArray(rec.allocated) ? rec.allocated : [];
  const recommendedSeries = Array.isArray(rec.recommended) ? rec.recommended : [];

  return (
    <Box sx={{ p: ds.space.mul(0, 7) }}>
      <SectionTitle title='Replica Right-Sizing' muiIcon={<BarChartIcon sx={{ fontSize: ds.text.title }} />} />

      {errorMsg && (
        <Box
          sx={{
            backgroundColor: ds.red[100],
            borderRadius: ds.radius.lg,
            p: ds.space.mul(0, 5),
            border: `1px solid ${ds.red[200]}`,
            mb: ds.space[3],
          }}
        >
          <Typography sx={{ fontSize: ds.text.small, color: ds.red[700] }}>{errorMsg}</Typography>
        </Box>
      )}

      {/* Replica comparison */}
      {allocatedReplica != null && recommendedReplica != null && (
        <Box
          sx={{
            display: 'flex',
            alignItems: 'center',
            gap: ds.space[4],
            p: ds.space.mul(0, 7),
            backgroundColor: ds.blue[100],
            borderRadius: ds.radius.lg,
            border: `1px solid ${ds.blue[200]}`,
            mb: ds.space[3],
            justifyContent: 'center',
          }}
        >
          <Box sx={{ textAlign: 'center' }}>
            <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500], mb: ds.space[0] }}>Current</Typography>
            <Typography sx={{ fontSize: ds.text.display, fontWeight: ds.weight.semibold, color: ds.red[600] }}>{allocatedReplica}</Typography>
            <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500] }}>replicas</Typography>
          </Box>
          <ArrowForwardIcon sx={{ fontSize: ds.text.heading, color: ds.blue[700] }} />
          <Box sx={{ textAlign: 'center' }}>
            <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500], mb: ds.space[0] }}>Recommended</Typography>
            <Typography sx={{ fontSize: ds.text.display, fontWeight: ds.weight.semibold, color: ds.green[600] }}>{recommendedReplica}</Typography>
            <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500] }}>replicas</Typography>
          </Box>
        </Box>
      )}

      {/* Metadata */}
      <Box
        sx={{
          backgroundColor: ds.gray[100],
          borderRadius: ds.radius.lg,
          p: ds.space[3],
          border: `1px solid ${ds.gray[200]}`,
          mb: ds.space[3],
        }}
      >
        {recommendedType && <MetricRow label='Strategy' value={recommendedType.replace(/_/g, ' ')} />}
        <MetricRow label='Observation Duration' value={`${duration} days`} />
        {allocatedReplica != null && <MetricRow label='Current Replicas' value={allocatedReplica} />}
        {recommendedReplica != null && <MetricRow label='Recommended Replicas' value={recommendedReplica} highlight />}
        {rec.usage?.memory_request && <MetricRow label='Memory Request' value={rec.usage.memory_request} />}
        {rec.usage?.memory_usage && <MetricRow label='Memory Usage' value={rec.usage.memory_usage} />}
      </Box>

      {/* Replica trend mini-chart (text-based) */}
      {allocatedSeries.length > 0 && (
        <>
          <SectionTitle
            title={`Replica History (${allocatedSeries.length} data points)`}
            muiIcon={<TrendingUpIcon sx={{ fontSize: ds.text.title }} />}
          />
          <Box
            sx={{
              backgroundColor: ds.gray[100],
              borderRadius: ds.radius.lg,
              p: ds.space.mul(0, 5),
              border: `1px solid ${ds.gray[200]}`,
              mb: ds.space[3],
              maxHeight: '150px',
              overflow: 'auto',
            }}
          >
            <Box sx={{ display: 'grid', gridTemplateColumns: '1fr 80px 80px', gap: ds.space[0] }}>
              <Typography sx={{ fontSize: ds.text.caption, fontWeight: ds.weight.semibold, color: ds.gray[500] }}>Time</Typography>
              <Typography sx={{ fontSize: ds.text.caption, fontWeight: ds.weight.semibold, color: ds.gray[500], textAlign: 'center' }}>
                Allocated
              </Typography>
              <Typography sx={{ fontSize: ds.text.caption, fontWeight: ds.weight.semibold, color: ds.gray[500], textAlign: 'center' }}>
                Recommended
              </Typography>
              {allocatedSeries.slice(-10).map((item: any, idx: number) => {
                const recItem = recommendedSeries[recommendedSeries.length - Math.min(10, allocatedSeries.length) + idx];
                const time = item.timestamp
                  ? parseDateValue(item.timestamp).toLocaleDateString('en-US', { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })
                  : `—`;
                return (
                  <Box key={item.timestamp || `ts-${idx}`} sx={{ display: 'contents' }}>
                    <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500], fontFamily: ds.font.mono }}>{time}</Typography>
                    <Typography sx={{ fontSize: ds.text.caption, color: ds.red[600], textAlign: 'center', fontWeight: ds.weight.medium }}>
                      {item.replicas}
                    </Typography>
                    <Typography sx={{ fontSize: ds.text.caption, color: ds.green[600], textAlign: 'center', fontWeight: ds.weight.medium }}>
                      {recItem?.replicas ?? '—'}
                    </Typography>
                  </Box>
                );
              })}
            </Box>
          </Box>
        </>
      )}

      {/* Evidence metrics */}
      {latestEvidence && (
        <>
          <SectionTitle title='Workload Metrics (Latest)' muiIcon={<BoltIcon sx={{ fontSize: ds.text.title }} />} />
          <Box sx={{ display: 'grid', gridTemplateColumns: '1fr 1fr', gap: ds.space[2], mb: ds.space[3] }}>
            {latestEvidence.cpu != null && (
              <MetricBox label='CPU Usage' value={`${Number(latestEvidence.cpu).toFixed(3)} cores`} color={ds.blue[500]} />
            )}
            {latestEvidence.memory != null && (
              <MetricBox label='Memory Usage' value={`${Number(latestEvidence.memory).toFixed(0)} Mi`} color={ds.purple[500]} />
            )}
            {latestEvidence.rps != null && <MetricBox label='Requests/s' value={`${Number(latestEvidence.rps).toFixed(1)}`} color={ds.amber[500]} />}
            {latestEvidence.latency != null && (
              <MetricBox label='Latency' value={`${Number(latestEvidence.latency).toFixed(3)} s`} color={ds.red[500]} />
            )}
          </Box>
        </>
      )}

      {estimatedSavings != null && estimatedSavings !== 0 && <SavingsFooter savings={estimatedSavings} />}
    </Box>
  );
};

const MetricBox = ({ label, value, color }: { label: string; value: string; color: string }) => (
  <Box
    sx={{
      p: ds.space.mul(0, 5),
      borderRadius: ds.radius.lg,
      backgroundColor: ds.gray[100],
      border: `1px solid ${ds.gray[200]}`,
      borderLeft: `3px solid ${color}`,
    }}
  >
    <Typography sx={{ fontSize: ds.text.caption, color: ds.gray[500], mb: ds.space[0] }}>{label}</Typography>
    <Typography sx={{ fontSize: ds.text.body, fontWeight: ds.weight.semibold, color: ds.gray[700], fontFamily: ds.font.mono }}>{value}</Typography>
  </Box>
);

export default ReplicaRightSizingEvidence;
