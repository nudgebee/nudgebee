import React, { useState, useEffect, useMemo } from 'react';
import { Box, Typography, Chip, Avatar, useTheme } from '@mui/material';
import { ErrorOutline, CheckCircleOutline, Commit, CloudQueue, InfoOutlined } from '@mui/icons-material';
import apiKubernetes1 from '@api1/kubernetes1';
import Loader from '@shared/Loader';
import { toast as snackbar } from '@ui/Toast';
import { ds } from 'src/utils/colors';
import { Card } from '@ui/Card';
import CopyButton from '@shared/buttons/CopyButton';
import { ExternalLinkIcon } from '@assets';
import SafeIcon from '@shared/icons/SafeIcon';
import { formatClockCompact } from '@shared/format/Datetime';

interface TimelineMetadata {
  cloud_account_id?: string;
  namespace?: string;
  workload_name?: string;
}

interface TimelineItem {
  timestamp: string;
  ref_type: string;
  ref_id: string;
  action: string;
  summary: string;
  metadata?: TimelineMetadata;
}

interface TimelineResponse {
  event_id: string;
  timeline: TimelineItem[];
}

// The same compact form the investigation panel uses, so one page does not show two date styles.
const formatDate = (isoString: string) => formatClockCompact(isoString);

const getEventProps = (item: TimelineItem) => {
  const { ref_type, action } = item;
  if (ref_type === 'event' && action === 'fired') {
    return { icon: <ErrorOutline sx={{ fontSize: 16 }} />, color: 'error', label: 'Alert Fired' };
  }
  if (ref_type === 'event' && action === 'resolved') {
    return { icon: <CheckCircleOutline sx={{ fontSize: 16 }} />, color: 'success', label: 'Resolved' };
  }
  if (ref_type === 'event' && action === 'first_occurrence') {
    return { icon: <ErrorOutline sx={{ fontSize: 16 }} />, color: 'warning', label: 'First Occurrence' };
  }
  if (ref_type === 'event' && action === 'repeat_fired') {
    return { icon: <ErrorOutline sx={{ fontSize: 16 }} />, color: 'error', label: 'Fired Again' };
  }
  if (ref_type === 'event' && action === 'occurrences_hidden') {
    return { icon: <InfoOutlined sx={{ fontSize: 16, color: ds.blue[500] }} />, color: 'grey', label: 'More Occurrences' };
  }
  // Another alert on the same resource: it can carry the same title as this one, so it is named
  // as a different alert rather than as a generic event.
  if (ref_type === 'event' && action === 'related_resource_event') {
    return { icon: <InfoOutlined sx={{ fontSize: 16, color: ds.blue[500] }} />, color: 'grey', label: 'Other Alert' };
  }
  if (ref_type === 'event' && action === 'alert_fired') {
    return { icon: <ErrorOutline sx={{ fontSize: 16 }} />, color: 'error', label: 'Correlated Alert' };
  }
  if (ref_type === 'event_history') {
    // history_hidden stands in for the history rows older than the ones listed.
    const label = action === 'history_hidden' ? 'Earlier Changes' : 'Status Change';
    return { icon: <InfoOutlined sx={{ fontSize: 16, color: ds.blue[500] }} />, color: 'grey', label };
  }
  if (ref_type === 'config_change') {
    return { icon: <Commit sx={{ fontSize: 16 }} />, color: 'info', label: 'Config Change' };
  }
  if (ref_type === 'git_commit') {
    return { icon: <Commit sx={{ fontSize: 16 }} />, color: 'info', label: 'Commit' };
  }
  if (ref_type === 'workload') {
    return { icon: <CloudQueue sx={{ fontSize: 16 }} />, color: 'secondary', label: 'Workload' };
  }
  return { icon: <InfoOutlined sx={{ fontSize: 16, color: ds.blue[500] }} />, color: 'grey', label: 'Event' };
};

// Get navigation URL based on item type, returns null if not navigable
const getNavigationUrl = (item: TimelineItem, currentEventId: string): string | null => {
  const { ref_type, ref_id, metadata } = item;

  // Don't navigate to self (current event), or from a row with no record behind it
  if (!ref_id || ref_id === currentEventId) {
    return null;
  }

  // Event history entries are not navigable (they're status changes on current event)
  if (ref_type === 'event_history') {
    return null;
  }

  // Workload entries should navigate to workload page
  if (ref_type === 'workload' && metadata?.cloud_account_id && metadata?.workload_name && metadata?.namespace) {
    return `/kubernetes/details/${metadata.cloud_account_id}?workloadName=${metadata.workload_name}&namespace=${metadata.namespace}#kubernetes/applications`;
  }

  // Events and config_changes navigate to investigate page
  if (ref_type === 'event' || ref_type === 'config_change') {
    return `/investigate?id=${ref_id}`;
  }

  return null;
};

// --- Main Component ---
// `prefetched` is the timeline the caller already loaded for this event; with it the widget shows
// that and does not fetch again. It is read on every render, not copied into state, so a caller
// that moves to another event is never shown the previous event's timeline.
const DevOpsTimelineMUI = ({ eventId, prefetched }: { eventId: string; prefetched?: TimelineResponse | null }) => {
  const theme = useTheme();

  const [fetchedData, setFetchedData] = useState<TimelineResponse | null>(null);
  const timelineData = prefetched || fetchedData;
  const [isLoading, setIsLoading] = useState<boolean>(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;

    const fetchTimelineData = async () => {
      setIsLoading(true);
      setError(null);
      try {
        const response: any = await apiKubernetes1.getTimelineData(eventId);
        if (cancelled) {
          return;
        }
        setFetchedData(response?.data?.data?.event_get_timeline || {});
      } catch (err) {
        if (cancelled) {
          return;
        }
        console.error(err);
        setError('Failed to load timeline data.');
      } finally {
        if (!cancelled) {
          setIsLoading(false);
        }
      }
    };

    if (eventId && !prefetched) {
      fetchTimelineData();
    }

    return () => {
      cancelled = true;
    };
  }, [eventId, prefetched]);

  // Memoize sorted timeline to prevent re-sorting on every render
  const sortedTimeline = useMemo(() => {
    if (!timelineData?.timeline) {
      return [];
    }
    return [...timelineData.timeline].sort((a, b) => new Date(a.timestamp).getTime() - new Date(b.timestamp).getTime());
  }, [timelineData]);

  if (isLoading) {
    return (
      <Box display='flex' justifyContent='center' p={ds.space.mul(0, 20)}>
        <Loader style={{ position: 'static', width: ds.space.mul(0, 50), height: ds.space.mul(0, 150) }} />
      </Box>
    );
  }

  if (error) {
    snackbar.error(error);
  }

  if (!timelineData?.timeline || timelineData.timeline.length === 0) {
    return (
      <Card sx={{ mt: 'var(--ds-space-5)', padding: 'var(--ds-space-4) var(--ds-space-5)', width: '100%' }}>
        <Typography>No timeline events found.</Typography>
      </Card>
    );
  }

  return (
    <Box sx={{ margin: 'var(--ds-space-2) var(--ds-space-5) 0px var(--ds-space-5)' }}>
      {/* Header */}
      <Box
        sx={{
          mb: ds.space[5],
          pb: ds.space[4],
          borderBottom: 1,
          borderColor: 'divider',
          display: 'flex',
          alignItems: 'center',
          gap: 'var(--ds-space-1)',
        }}
      >
        <Typography sx={{ fontSize: 'var(--ds-text-body-lg)', fontWeight: 'var(--ds-font-weight-medium)', color: ds.brand[500] }}>
          Event ID:
        </Typography>
        <Box sx={{ display: 'inline-flex', alignItems: 'center', gap: 'var(--ds-space-1)' }}>
          {timelineData.event_id}
          <CopyButton text={timelineData.event_id} />
        </Box>
      </Box>

      {/* Timeline List */}
      <Box component='ul' sx={{ p: 0, m: 0, listStyle: 'none' }}>
        {sortedTimeline.map((item, index) => {
          const styles = getEventProps(item);
          const isLast = index === sortedTimeline.length - 1;
          const navigationUrl = getNavigationUrl(item, eventId);
          const isNavigable = navigationUrl !== null;

          // Dynamic colors
          // @ts-ignore
          const colorMain = styles.color === 'grey' ? theme.palette.grey[500] : theme.palette[styles.color].main;
          // @ts-ignore

          return (
            <Box component='li' key={index} sx={{ display: 'flex', gap: ds.space[4], minHeight: ds.space.mul(0, 30), pb: 0 }}>
              {/* Timestamp */}
              <Box
                display='flex'
                alignItems='flex-start'
                justifyContent='right'
                color='text.secondary'
                minWidth={ds.space.mul(0, 70)}
                pt={ds.space[1]}
              >
                <Typography variant='caption' sx={{ fontFamily: ds.font.mono, fontSize: 'var(--ds-text-small)' }}>
                  {/* A gap row only marks where left-out firings or changes sit; its time is not when anything happened. */}
                  {item.action === 'occurrences_hidden' || item.action === 'history_hidden' ? '' : formatDate(item.timestamp)}
                </Typography>
              </Box>

              {/* ICON + Line */}
              <Box sx={{ display: 'flex', flexDirection: 'column', alignItems: 'center', minWidth: ds.space[5] }}>
                <Avatar
                  sx={{
                    width: ds.space.mul(0, 14),
                    height: ds.space.mul(0, 14),
                    bgcolor: item.ref_type === 'event' && item.action === 'fired' ? colorMain : ds.background[100],
                    boxShadow: `0px ${ds.space[1]} ${ds.space[1]} -1px color-mix(in srgb, ${ds.gray[300]} 40%, transparent), 0px ${ds.space[0]} ${ds.space[1]} 0px ${ds.gray[200]}`,
                    color: item.ref_type === 'event' && item.action === 'fired' ? ds.background[100] : colorMain,
                    border: item.ref_type === 'event' && item.action === 'fired' ? 'none' : `1px solid ${ds.gray[200]}`,
                    zIndex: 1,
                  }}
                >
                  {styles.icon}
                </Avatar>

                {!isLast && <Box sx={{ width: ds.space[0], flexGrow: 1, bgcolor: 'grey.300', my: ds.space[1] }} />}
              </Box>

              {/* Content */}
              <Box
                onClick={() => {
                  if (isNavigable) {
                    window.open(navigationUrl, '_blank');
                  }
                }}
                sx={{
                  flexGrow: 1,
                  mb: 'var(--ds-space-4)',
                  borderRadius: 'var(--ds-radius-lg)',
                  padding: 'var(--ds-space-3) var(--ds-space-4)',
                  border: `1px solid ${ds.gray[200]}`,
                  backgroundColor: ds.background[200],
                  cursor: isNavigable ? 'pointer' : 'default',
                  transition: 'all 0.3s ease',
                  ...(isNavigable && {
                    '&:hover': {
                      boxShadow: `0px ${ds.space[1]} ${ds.space.mul(0, 3)} -1px color-mix(in srgb, ${ds.gray[300]} 10%, transparent), 0px ${
                        ds.space[0]
                      } ${ds.space.mul(0, 3)} 0px ${ds.gray[200]}`,
                      transform: 'translateY(-1px)',
                      '& .timeline-text': {
                        color: ds.blue[500],
                      },
                    },
                  }),
                }}
              >
                <Box display='flex' flexDirection='column'>
                  <Box display='flex' alignItems='center' justifyContent='space-between' marginBottom={ds.space[1]}>
                    <Chip
                      label={styles.label}
                      size='small'
                      sx={{
                        height: ds.space.mul(0, 10),
                        fontSize: 'var(--ds-text-caption)',
                        fontFamily: ds.font.display,
                        fontWeight: 'var(--ds-font-weight-semibold)',
                        color: styles.color === 'grey' ? 'text.primary' : `${styles.color}.dark`,
                        bgcolor: ds.background[100],
                        border: '1px solid',
                        borderColor: styles.color === 'grey' ? 'grey.300' : `${styles.color}.light`,
                        width: 'fit-content',
                      }}
                    />
                    {isNavigable && <SafeIcon src={ExternalLinkIcon} alt='redirect' width={16} height={16} />}
                  </Box>
                  <Typography
                    className='timeline-text'
                    sx={{ fontSize: 'var(--ds-text-body)', fontWeight: 'var(--ds-font-weight-regular)', color: ds.brand[500] }}
                  >
                    {item.summary}
                  </Typography>
                </Box>
              </Box>
            </Box>
          );
        })}
      </Box>
    </Box>
  );
};

export default DevOpsTimelineMUI;
