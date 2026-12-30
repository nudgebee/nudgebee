import React, { useState } from 'react';
import { describeResolution, readableStatusMessage } from '@components/k8s/investigate/resolutionStatus';
import Typography from '@mui/material/Typography';
import { IconButton, Box, Grid, Avatar, Collapse, ListItem } from '@mui/material';
import KeyboardArrowDownIcon from '@mui/icons-material/KeyboardArrowDown';
import Text from '@shared/format/Text';
import { Button } from '@ui/Button';
import SparklesIcon from '@assets/kubernetes/sparkle.svg';
import { SearchOutlined } from '@mui/icons-material';
import { WrenchIconOutline, BetaIcon } from '@assets';
import { hasWriteAccess } from '@lib/auth';
import { useRouter } from 'next/router';
import SafeIcon from '@shared/icons/SafeIcon';
import Label from '@ui/Label';
import { Link } from '@ui/Link';
import { Card } from '@ui/Card';
import { ds } from '@utils/colors';
import { safeJSONParse } from '@utils/common';
import { localizeUtcTimes } from '@utils/localTime';

// Same destination the "Triggered for this event" menu uses, so a card and that
// menu resolve to the identical run. accountId is omitted when the page has none
// rather than sent as "undefined".
export function buildAutomationRunHref(sourceWorkflow, accountId) {
  const params = new URLSearchParams();
  if (accountId) params.set('accountId', accountId);
  if (sourceWorkflow.execution_id) params.set('executionId', sourceWorkflow.execution_id);
  const query = params.toString();
  return `/automation/${sourceWorkflow.workflow_id}${query ? `?${query}` : ''}#executions`;
}

function CollapsableCard({
  id,
  icon,
  text,
  highlightsData = [],
  contentComponents,
  idx,
  onCardClick,
  expandedCardIndex,
  collapsedObj,
  resolveButton,
  resolveButtonClick,
  ResolveComponent,
  isBeta = false,
  disabled = false,
  maxWidth = ds.space.mul(0, 750),
  eventResolution = null,
  onCloseResolveComponent,
  sourceWorkflow = null,
  authoredByAutomation = false,
}) {
  // Computed once: the same status is rendered in two places on this card, and describeResolution
  // was being called for each field of each.
  const resolutionOutcome = eventResolution ? describeResolution(eventResolution) : null;
  const [openResolveComponent, setOpenResolveComponent] = useState(false);
  const [showAll, setShowAll] = useState(false);

  const MAX_VISIBLE = 1;
  const visibleItems = showAll ? highlightsData : highlightsData.slice(0, MAX_VISIBLE);
  const router = useRouter();
  const { accountId } = router.query;

  const getResolutionDescription = (resolution) => {
    if (!resolution?.data) return '';
    const d = typeof resolution.data === 'string' ? safeJSONParse(resolution.data) : resolution.data;
    const input = d?.data;
    if (!input) return '';

    // Container resource changes (cpu/memory resize)
    if (input.container_name && input[input.container_name]) {
      const containerData = input[input.container_name];
      const meta = input.cloud_resourse?.meta;
      const lines = [];
      if (meta) {
        const parts = [input.container_name];
        if (meta.controllerKind && meta.controller) parts.push(`${meta.controllerKind}/${meta.controller}`);
        if (meta.namespace) parts.push(meta.namespace);
        lines.push(parts.join(' · '));
      }
      if (containerData.memory) {
        if (containerData.memory.oldLimit && containerData.memory.limit != null)
          lines.push(`Memory Limit: ${containerData.memory.oldLimit} → ${containerData.memory.limit}`);
        if (containerData.memory.oldRequest && containerData.memory.request != null)
          lines.push(`Memory Request: ${containerData.memory.oldRequest} → ${containerData.memory.request}`);
      }
      if (containerData.cpu) {
        if (containerData.cpu.oldLimit && containerData.cpu.limit != null)
          lines.push(`CPU Limit: ${containerData.cpu.oldLimit} → ${containerData.cpu.limit}`);
        if (containerData.cpu.oldRequest != null && containerData.cpu.request != null)
          lines.push(`CPU Request: ${containerData.cpu.oldRequest} → ${containerData.cpu.request}`);
      }
      return lines.join('\n');
    }

    if (input.size) return `Resize to ${input.size}`;
    if (input.increase_replicas) return `Increase replicas to ${input.increase_replicas}`;
    if (input.restart) return 'Restart pod';
    if (input.revert) return 'Revert deployment';
    if (input.imageNameWithTag) return `Change image to ${input.imageNameWithTag}`;
    if (input.cordon) return 'Cordon node';
    if (input.drain) return 'Drain node';
    return '';
  };

  const handleCollapse = () => {
    // If expanded then true else false
    onCardClick(idx);
  };

  const isExpanded = expandedCardIndex == idx;

  const closeResolveComponent = () => {
    setOpenResolveComponent(false);
    onCloseResolveComponent?.();
  };

  return (
    <Box
      id={id}
      sx={{
        background: 'var(--ds-background-100)',
        borderBottom: collapsedObj[idx] ? `${ds.space[0]} solid var(--ds-blue-400)` : '0.5px solid var(--ds-gray-200)',
        borderTop: collapsedObj[idx] ? `${ds.space[0]} solid var(--ds-blue-400)` : 'none',
        transition: 'all ease 0.2s',
        marginBottom: '0.5px',
        opacity: 0,
        transform: `translateY(${ds.space[2]})`,
        animation: `fadeInUp 0.5s ease forwards`,
        '@keyframes fadeInUp': {
          '0%': {
            opacity: 0,
            transform: `translateY(${ds.space[2]})`,
          },
          '100%': {
            opacity: 1,
            transform: 'translateY(0)',
          },
        },
      }}
    >
      {ResolveComponent && <ResolveComponent open={openResolveComponent} onCloseComponent={closeResolveComponent} />}
      <Box sx={{ display: 'flex', flexDirection: 'column' }}>
        <Box
          sx={{
            display: 'grid',
            alignItems: 'center',
            gridTemplateColumns: {
              xs: '1fr',
              sm: `1fr ${ds.space.mul(0, 150)} ${ds.space.mul(0, 42)}`,
              md: `1fr ${ds.space.mul(0, 229)} ${ds.space.mul(0, 42)}`,
            },
            gap: 'var(--ds-space-5)',
            cursor: 'pointer',
            minHeight: ds.space.mul(0, 29),
            padding: 'var(--ds-space-2) var(--ds-space-2)',
            boxSizing: 'border-box',
            backgroundColor: disabled ? 'var(--ds-gray-300)' : 'var(--ds-background-100)',
            overflow: 'hidden',
            '@media (max-width: 1400px)': {
              gridTemplateColumns: `1fr ${ds.space.mul(0, 180)} ${ds.space.mul(0, 50)}`,
            },
            '@media (max-width: 1220px)': {
              gridTemplateColumns: `1fr ${ds.space.mul(0, 110)} ${ds.space.mul(0, 50)}`,
            },
            '@media (max-width: 1100px)': {
              gridTemplateColumns: `1fr ${ds.space.mul(0, 80)} ${ds.space.mul(0, 50)}`,
            },
          }}
          onClick={() => handleCollapse()}
        >
          <Grid item md={5} sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)', minWidth: 0 }}>
            <SafeIcon
              style={{ mixBlendMode: 'multiply', width: ds.space.mul(0, 11), height: ds.space.mul(0, 11), objectFit: 'contain' }}
              src={icon}
              alt='Your Image'
              className='icon'
            />
            {/* The highlight and action tracks beside it are fixed widths keyed off the viewport,
                so a card narrowed by the open event panel squeezes the title's track and the title
                paints over its neighbour. Clamped like the highlights next to it, tooltip and all. */}
            <Text
              value={text}
              defaultVal=''
              showAutoEllipsis
              lineClamp={2}
              sx={{
                fontFamily: 'var(--ds-font-display)',
                fontWeight: 'var(--ds-font-weight-medium)',
                fontSize: 'var(--ds-text-small)',
                color: 'var(--ds-gray-700)',
              }}
            />
            {isBeta && <SafeIcon src={BetaIcon} alt='beta-icon' priority={true} />}
            {/* Present only on evidence an automation attached (stamped server-side by
                event.AddEvidence). Enricher cards carry no stamp and render unchanged.
                Sits in the header rather than the body so the answer to "where did this
                card come from" survives the card being collapsed. */}
            {sourceWorkflow?.workflow_id && sourceWorkflow?.workflow_name ? (
              // The testid sits on the wrapper, not on Link: Link takes a fixed prop
              // list and does not spread the rest, so a data-* passed to it never
              // reaches the DOM. Link also stops click propagation itself, which is
              // what keeps opening the run from collapsing the card behind it.
              <Box component='span' data-testid='card-source-workflow-link' sx={{ display: 'inline-flex', minWidth: 0 }}>
                <Link href={buildAutomationRunHref(sourceWorkflow, accountId)} openInNew secondaryText maxWidth={ds.space.mul(0, 160)}>
                  via {sourceWorkflow.workflow_name}
                </Link>
              </Box>
            ) : (
              // Running one step on its own (the builder's Run Task) has no workflow
              // run to open, so the card says where it came from in plain text
              // rather than leaving the reader to guess.
              authoredByAutomation && (
                <Typography
                  component='span'
                  data-testid='card-source-automation-label'
                  sx={{ fontSize: 'var(--ds-text-caption)', color: ds.gray[600], whiteSpace: 'nowrap' }}
                >
                  added by an automation step
                </Typography>
              )
            )}
          </Grid>

          {highlightsData.length > 0 ? (
            <Grid
              sx={{
                display: 'flex',
                flexDirection: 'column',
                gap: 'var(--ds-space-1)',
                minWidth: 0, // allow child text to shrink and show ellipsis
              }}
            >
              {visibleItems?.map((hobj, index) => (
                <Box key={index} sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)', minWidth: 0 }}>
                  <Avatar sx={{ width: ds.space[4], height: ds.space[4], bgcolor: 'transparent' }}>
                    <SafeIcon src={SparklesIcon} alt='start-icon' priority={true} />
                  </Avatar>
                  <Box component='div' sx={{ flex: 1, minWidth: 0, overflow: 'hidden' }}>
                    {hobj.component ? (
                      <>{hobj.component}</>
                    ) : (
                      <Text
                        // Highlights are written by the server, with their times in UTC: shown in the reader's zone.
                        value={typeof (hobj.message || hobj) === 'string' ? localizeUtcTimes(hobj.message || hobj) : hobj.message || hobj}
                        showAutoEllipsis
                        sx={{
                          gap: 'var(--ds-space-1)',
                          color: hobj?.severity === 'Critical' ? 'var(--ds-red-500)' : 'var(--ds-gray-700)',
                          fontSize: 'var(--ds-text-small)',
                          fontWeight: 'var(--ds-font-weight-regular)',
                          fontStyle: 'italic',
                          wordBreak: 'break-all',
                        }}
                      />
                    )}
                  </Box>
                </Box>
              ))}
              {highlightsData?.length > MAX_VISIBLE && (
                <ListItem
                  alignItems='center'
                  sx={{ p: '0px 0px var(--ds-space-1) var(--ds-space-4)', cursor: 'pointer' }}
                  onClick={(e) => {
                    e.stopPropagation();
                    setShowAll(!showAll);
                  }}
                >
                  <Typography
                    sx={{
                      color: 'var(--ds-blue-600)',
                      fontSize: 'var(--ds-text-small)',
                    }}
                  >
                    {showAll ? 'Show less' : `Show more (${highlightsData?.length - MAX_VISIBLE})`}
                  </Typography>
                </ListItem>
              )}
            </Grid>
          ) : (
            <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-1)', minWidth: 0 }}>
              <SearchOutlined style={{ width: ds.space[4], height: ds.space[4], color: 'var(--ds-gray-400)' }} />
              <Box component='div' sx={{ flex: 1, minWidth: 0, overflow: 'hidden' }}>
                {/* This line is shown when a card produced no highlight, which says nothing about
                    whether the card is empty — several cards hold the root cause and highlight
                    nothing. So it asks the reader to look instead of claiming there is nothing there. */}
                <Text
                  value={'Open the card to see what it holds.'}
                  showAutoEllipsis
                  sx={{
                    gap: 'var(--ds-space-1)',
                    fontWeight: 'var(--ds-font-weight-regular)',
                    color: 'var(--ds-gray-400)',
                    fontSize: 'var(--ds-text-small)',
                    fontStyle: 'italic',
                    wordBreak: 'break-all',
                  }}
                />
              </Box>
            </Box>
          )}
          <Box display='flex' alignItems='center' justifyContent='flex-end' gap={'var(--ds-space-2)'} textAlign={'end'}>
            {resolveButton && eventResolution && <Label tone={resolutionOutcome.tone} text={resolutionOutcome.label} height={ds.space[5]} />}
            {resolveButton &&
              eventResolution &&
              eventResolution.type === 'PullRequest' &&
              typeof eventResolution.type_reference_id === 'string' &&
              /^https?:\/\//.test(eventResolution.type_reference_id) && (
                <Link
                  href={eventResolution.type_reference_id}
                  openInNew
                  style={{
                    fontSize: 'var(--ds-text-small)',
                    fontWeight: 'var(--ds-font-weight-semibold)',
                    whiteSpace: 'nowrap',
                    flexShrink: 0,
                  }}
                >
                  View PR
                </Link>
              )}
            {resolveButton && hasWriteAccess(accountId) && (!eventResolution || eventResolution.status === 'Failed') ? (
              <Box component='span' sx={{ '& button': { width: 'max-content', whiteSpace: 'nowrap' } }}>
                <Button
                  tone='primary'
                  size='xs'
                  icon={
                    <Box component='span' sx={{ display: 'inline-flex', width: ds.space[3], height: ds.space[3], flexShrink: 0 }}>
                      <SafeIcon src={WrenchIconOutline} alt='start-icon' priority={true} />
                    </Box>
                  }
                  onClick={(e) => {
                    if (e) {
                      e.stopPropagation();
                    }
                    if (resolveButtonClick) {
                      resolveButtonClick(id);
                    } else if (ResolveComponent) {
                      setOpenResolveComponent(true);
                    }
                  }}
                >
                  {eventResolution?.status === 'Failed' ? 'Retry to fix it' : 'Fix it'}
                </Button>
              </Box>
            ) : null}
            <IconButton
              onClick={(e) => {
                e.stopPropagation();
                handleCollapse();
              }}
            >
              <KeyboardArrowDownIcon sx={{ transition: 'all ease 0.s', transform: `rotate(${collapsedObj[idx] ? 180 : 0}deg)`, opacity: 0.5 }} />
            </IconButton>
          </Box>
        </Box>
      </Box>
      <Collapse in={collapsedObj[idx]}>
        <Box
          sx={{
            maxHeight: collapsedObj[idx] ? ds.space.mul(0, 600) : 'none', // Set maximum height when collapsed
            overflowY: collapsedObj[idx] ? 'auto' : 'hidden', // Hide overflow or make it scrollable
            borderTop: `0.5px solid var(--ds-gray-200)`,
            padding: 'var(--ds-space-2) var(--ds-space-5) var(--ds-space-5) var(--ds-space-5)',
            maxWidth: maxWidth,
            overflow: 'auto !important',
          }}
        >
          {isExpanded && eventResolution && (
            <Card
              variant='accent'
              tone={eventResolution.status === 'Failed' ? 'danger' : 'info'}
              size='sm'
              elevation='flat'
              sx={{ mb: 'var(--ds-space-3)' }}
            >
              <Box sx={{ display: 'flex', alignItems: 'flex-start', justifyContent: 'space-between', gap: 'var(--ds-space-2)' }}>
                <Box sx={{ display: 'flex', alignItems: 'flex-start', gap: 'var(--ds-space-2)' }}>
                  <Label tone={resolutionOutcome.tone} text={resolutionOutcome.label} height={ds.space.mul(0, 11)} />
                  <Box sx={{ display: 'flex', flexDirection: 'column', gap: 'var(--ds-space-1)' }}>
                    {getResolutionDescription(eventResolution)
                      .split('\n')
                      .filter(Boolean)
                      .map((line, i) => (
                        <Typography key={i} sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-600)' }}>
                          {line}
                        </Typography>
                      ))}
                    {eventResolution.status === 'Failed' && eventResolution.status_message && (
                      <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-red-500)', mt: 'var(--ds-space-1)' }}>
                        {readableStatusMessage(eventResolution.status_message)}
                      </Typography>
                    )}
                  </Box>
                </Box>
                {eventResolution.status === 'Failed' && resolveButton && hasWriteAccess(accountId) && (
                  <Box component='span' sx={{ '& button': { width: 'max-content', whiteSpace: 'nowrap', flexShrink: 0 } }}>
                    <Button
                      tone='secondary'
                      size='xs'
                      icon={<SafeIcon src={WrenchIconOutline} alt='retry-icon' priority={true} />}
                      onClick={() => {
                        if (resolveButtonClick) {
                          resolveButtonClick(id);
                        } else if (ResolveComponent) {
                          setOpenResolveComponent(true);
                        }
                      }}
                    >
                      Retry
                    </Button>
                  </Box>
                )}
              </Box>
            </Card>
          )}
          {isExpanded && contentComponents.map((Component, index) => <Component key={index} />)}
        </Box>
      </Collapse>
    </Box>
  );
}

export default React.memo(CollapsableCard, (prevProps, nextProps) => {
  // Prevent re-render if this card's expanded/collapsed state and resolution haven't changed.
  // Compare per-card isExpanded instead of global expandedCardIndex to avoid all cards
  // re-rendering when a single card is toggled.
  const prevIsExpanded = prevProps.expandedCardIndex === prevProps.idx;
  const nextIsExpanded = nextProps.expandedCardIndex === nextProps.idx;
  return (
    prevIsExpanded === nextIsExpanded &&
    prevProps.collapsedObj[prevProps.idx] === nextProps.collapsedObj[nextProps.idx] &&
    prevProps.eventResolution === nextProps.eventResolution &&
    prevProps.sourceWorkflow === nextProps.sourceWorkflow &&
    prevProps.authoredByAutomation === nextProps.authoredByAutomation
  );
});
