import TraceGanttChart from './TracesChart';
import { useEffect, useState } from 'react';
import apiTrace from '@api1/kubernetes/trace';
import PropTypes from 'prop-types';
import { formatDurationInTrace } from 'src/utils/common';
import { parseTraceTimestamp } from '@components/k8s/dashboards/traceQuery';
import { Label } from '@ui/Label';
import { Card } from '@ui/Card';
import { Box, Typography } from '@mui/material';

const randomColors = [
  'var(--ds-red-300)',
  'var(--ds-blue-400)',
  'var(--ds-yellow-400)',
  'var(--ds-green-400)',
  'var(--ds-purple-400)',
  'var(--ds-amber-400)',
  'var(--ds-gray-400)',
  'var(--ds-teal-400)',
  'var(--ds-pink-500)',
  'var(--ds-green-300)',
  'var(--ds-teal-500)',
  'var(--ds-amber-700)',
  'var(--ds-pink-400)',
  'var(--ds-brand-600)',
  'var(--ds-yellow-500)',
  'var(--ds-yellow-700)',
  'var(--ds-gray-600)',
];

export const KubernetesTraceServiceOperation = ({ accountId, query, traceData, esIndex }) => {
  const [fetchedData, setFetchedData] = useState([]);
  const [loading, setLoading] = useState(false);

  // Spans supplied by the caller win; only fall back to fetching when there are none.
  const hasTraceData = Array.isArray(traceData) && traceData.length > 0;
  const data = hasTraceData ? traceData : fetchedData;

  useEffect(() => {
    if (hasTraceData) {
      return;
    }
    if (!query.trace_id || !accountId) {
      return;
    }
    let cancelled = false;
    setFetchedData([]);
    setLoading(true);
    apiTrace
      .traceServiceAndOperationV2(accountId, query.trace_id, esIndex)
      .then((res) => {
        if (cancelled) {
          return;
        }
        if (res) {
          const traceDataRows = res?.traces_get_heatmap ?? [];
          setFetchedData(traceDataRows);
        }
      })
      .finally(() => {
        if (cancelled) {
          return;
        }
        setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [JSON.stringify(query), accountId, hasTraceData, esIndex]);

  const getHttpStatus = (item) => {
    let httpStatusText = '';
    if (item) {
      if (item.span_name !== 'query') {
        httpStatusText = item.http_status_code ? 'HTTP-' + item.http_status_code : '';
      } else if (item.status_code === 'STATUS_CODE_UNSET') {
        httpStatusText = 'OK';
      } else if (item.status_code === 'STATUS_CODE_ERROR') {
        httpStatusText = 'ERROR';
      }
    }
    return httpStatusText;
  };

  const httpStatusCode = getHttpStatus(query);

  return (
    <Card sx={{ mt: 'var(--ds-space-5)', padding: 'var(--ds-space-4) var(--ds-space-5)' }}>
      <Card variant='outlined' size='md' header={<Typography sx={{ fontWeight: 'bold' }}>Trace Info</Typography>}>
        <div style={{ display: 'flex', flexDirection: 'row', gap: 'var(--ds-space-7)' }}>
          <div
            style={{
              fontWeight: 'var(--ds-font-weight-regular)',
              fontSize: 'var(--ds-text-body)',
              color: 'var(--ds-gray-700)',
              paddingBottom: 'var(--ds-space-1)',
              gap: 'var(--ds-space-1)',
            }}
          >
            Trace ID
            <div
              style={{
                fontWeight: 'var(--ds-font-weight-medium)',
                fontSize: 'var(--ds-text-body-lg)',
                color: 'var(--ds-gray-700)',
                paddingTop: 'var(--ds-space-1)',
              }}
            >
              {query.trace_id}
            </div>
          </div>
          <div
            style={{
              fontWeight: 'var(--ds-font-weight-regular)',
              fontSize: 'var(--ds-text-body)',
              color: 'var(--ds-gray-700)',
              paddingBottom: 'var(--ds-space-1)',
              gap: 'var(--ds-space-1)',
            }}
          >
            Started at
            <div
              style={{
                fontWeight: 'var(--ds-font-weight-medium)',
                fontSize: 'var(--ds-text-body-lg)',
                color: 'var(--ds-gray-700)',
                paddingTop: 'var(--ds-space-1)',
              }}
            >
              {parseTraceTimestamp(query.timestamp).toLocaleString()}
            </div>
          </div>
          <div
            style={{
              fontWeight: 'var(--ds-font-weight-regular)',
              fontSize: 'var(--ds-text-body)',
              color: 'var(--ds-gray-700)',
              paddingBottom: 'var(--ds-space-1)',
              gap: 'var(--ds-space-1)',
            }}
          >
            Duration
            <div
              style={{
                fontWeight: 'var(--ds-font-weight-medium)',
                fontSize: 'var(--ds-text-body-lg)',
                color: 'var(--ds-gray-700)',
                paddingTop: 'var(--ds-space-1)',
              }}
            >
              {formatDurationInTrace(query.duration_ns)}
            </div>
          </div>

          {httpStatusCode && (
            <div
              style={{
                fontWeight: 'var(--ds-font-weight-regular)',
                fontSize: 'var(--ds-text-body)',
                color: 'var(--ds-gray-700)',
                paddingBottom: 'var(--ds-space-1)',
                gap: 'var(--ds-space-1)',
              }}
            >
              Status
              <div style={{ paddingTop: 'var(--ds-space-1)' }}>
                <Label text={httpStatusCode} />
              </div>
            </div>
          )}
        </div>
      </Card>
      <Box sx={{ mt: 'var(--ds-space-3)' }}>
        <TraceGanttChart data={data} loading={loading} randomColors={randomColors} />
      </Box>
    </Card>
  );
};

KubernetesTraceServiceOperation.propTypes = {
  accountId: PropTypes.string,
  query: PropTypes.object,
  traceData: PropTypes.array,
  esIndex: PropTypes.string,
};
