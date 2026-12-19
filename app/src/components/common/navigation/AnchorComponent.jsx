import { Box, Button, Typography, MenuItem, Popover } from '@mui/material';
import React, { useEffect, useLayoutEffect, useState, useRef } from 'react';
import { useRouter } from 'next/router';
import { Button as DsButton } from '@ui/Button';
import { BetaIcon, MenuArrowDownIcon } from '@assets';
import SafeIcon from '@shared/icons/SafeIcon';
import PropTypes from 'prop-types';
import { Chip } from '@ui/Chip';
import { ds } from '@utils/colors';
import Tabs, { formatTabCount } from './Tabs';
import Tooltip from '@ui/Tooltip';
import Link from 'next/link';
import ErrorBoundary from '@shared/ErrorBoundary';
import PendingAgentInstallBanner, { useClaimPendingAgentInstallBanner } from '@components/integrations/PendingAgentInstallBanner';

const AnchorComponent = ({
  p = `${ds.space.mul(0, 3)} ${ds.space[6]} 0 ${ds.space[6]}`,
  // Cast so TypeScript callers aren't inferred against the empty default's
  // `never[]` — the shape is documented by propTypes below, not by this default.
  filterOptions = /** @type {any[]} */ ([]),
  marginTop = 0,
  onChangeFilter,
  boxShadow = `0px ${ds.space[0]} ${ds.space[5]} ${ds.space[0]} ${ds.gray.alpha[200]}`,
  buttonTitle = '',
  buttonComponent,
  handleButtonAction,
  manageRoute,
  showCustomRounded = false,
  showBorderBottom = false,
  tabPadding = `${ds.space[2]} ${ds.space[3]} 0 ${ds.space[3]}`,
  groupedTabs = false,
  showGroupedTabs = false,
  tooltip = '',
  // When a page has a single top-level tab, that tab pill is pure noise. Setting
  // this drops the tab strip entirely while still rendering the sub-section
  // jump-nav (`options`) below it. Default false keeps every other usage intact.
  hideParentTabs = false,
  // Suppresses the hover popover that lists a tab's sub-tabs. Those sub-tabs
  // already render as an inline row under the tab strip, so the popover is a
  // second, hover-only way to reach the same thing — and it appears on only the
  // few tabs that declare tabOptions, making the strip behave inconsistently
  // tab-to-tab. Opt-in so pages relying on the popover keep it.
  disableHoverSubmenu = false,
  // Query params owned by one tab's content (e.g. filter state a tab syncs to
  // the URL). Dropped when building the other tabs' links, same as the
  // hardcoded `integration`/`dashboard` below, so filters applied on one tab
  // don't leak into the next. Declared by the page because the param names are
  // page-specific.
  tabScopedQueryParams = /** @type {string[]} */ ([]),
}) => {
  const router = useRouter();
  const [currentOpt, setCurrentOpt] = useState([]);

  // --- FIX: Lazy State Initialization ---
  // Calculates the correct tab immediately based on the URL hash.
  // This prevents the component from starting at "0" and triggering a redirect.
  const getInitialState = () => {
    if (typeof window === 'undefined' || !manageRoute) {
      return { tab: 0, subtab: 0 };
    }

    const hashRaw = window.location.hash || '';
    if (!hashRaw) {
      return { tab: 0, subtab: 0 };
    }

    const hash = decodeURIComponent(hashRaw.replace('#', ''));
    const [parentFrag, childFrag] = hash.split('/');

    if (filterOptions && filterOptions.length > 0) {
      // Matches by fragment regardless of disabled -- a disabled tab/sub-tab
      // named directly in the URL still highlights as selected (the page
      // renders a permission-denied placeholder in its content area for it
      // instead of swapping to another tab behind the user's back).
      const parent = filterOptions.find((opt) => opt.fragment === parentFrag);
      if (parent) {
        let subtab = 0;
        if (childFrag && parent.tabOptions) {
          const child = parent.tabOptions.find((opt) => opt.fragment === childFrag);
          if (child) {
            subtab = child.value;
          }
        }
        return { tab: parent.value, subtab };
      }
    }
    // If hash exists but options aren't loaded yet, default to 0 safely
    return { tab: 0, subtab: 0 };
  };

  // Initialize state using the function above
  const [activeDropdownTab, setActiveDropdownTab] = useState(() => getInitialState().tab);
  const [activeDropdownSubtab, setActiveDropdownSubtab] = useState(() => getInitialState().subtab);

  const [range, setRange] = useState([0, 3]);

  // Ref to block the initial "onChange" firing if a hash is present
  const isFirstMount = useRef(true);

  // Sliding-pill indicator: measures the selected button's DOM rect and writes
  // it to CSS custom properties on the tabs row. The ::before pseudo on the
  // container renders the pill and animates via `transform: translateX(...)` +
  // `width`, which is GPU-accelerated and matches the CustomTabs primitive.
  const tabsRootRef = useRef(null);
  useLayoutEffect(() => {
    const root = tabsRootRef.current;
    if (!root) return undefined;

    const update = () => {
      const selected = root.querySelector('[data-tab-selected="true"]');
      if (!selected) {
        root.style.setProperty('--at-indicator-width', '0px');
        return;
      }
      const containerRect = root.getBoundingClientRect();
      const tabRect = selected.getBoundingClientRect();
      root.style.setProperty('--at-indicator-x', `${tabRect.left - containerRect.left}px`);
      root.style.setProperty('--at-indicator-width', `${tabRect.width}px`);
    };

    update();

    if (typeof ResizeObserver === 'undefined') return undefined;
    const ro = new ResizeObserver(update);
    ro.observe(root);
    return () => ro.disconnect();
  });

  const isGroupedTabs = groupedTabs || currentOpt?.groupedTab;

  const groupByTabName = (options) => {
    if (!options) {
      return {};
    }
    return options.reduce((acc, option) => {
      const { tabName = 'undefined' } = option;
      if (!acc[tabName]) {
        acc[tabName] = [];
      }
      acc[tabName].push(option);
      return acc;
    }, {});
  };

  const handleClickScroll = (elementId) => {
    const element = document.getElementById(elementId);
    if (element) {
      element.scrollIntoView({ behavior: 'smooth' });
    }
  };

  const [anchorEl, setAnchorEl] = useState(null);

  const handlePopoverOpen = (event, opt) => {
    if (opt) {
      setCurrentOpt(opt);
    }
    if (anchorEl !== event.currentTarget) {
      setAnchorEl(event.currentTarget);
    }
  };

  const handlePopoverClose = () => {
    setCurrentOpt([]);
    setAnchorEl(null);
  };

  const getBaseUrl = () => {
    const currentPath = router.asPath || '';
    const [pathAndQuery] = currentPath.split('#');
    const [path, queryString] = (pathAndQuery || '').split('?');

    const searchParams = new URLSearchParams(queryString);
    searchParams.delete('tab');
    searchParams.delete('subtab');
    // `integration` is sub-navigation state scoped to the Integrations tab; drop it
    // when building other top-level tab URLs so it doesn't leak across tabs.
    searchParams.delete('integration');
    // Same for `dashboard` — it names the open custom dashboard on the K8s
    // Dashboards tab, and leaving it set would reopen that one on return.
    searchParams.delete('dashboard');
    for (const param of tabScopedQueryParams) {
      searchParams.delete(param);
    }

    return { path, searchParams };
  };

  const getTabUrl = (opt) => {
    const { path, searchParams } = getBaseUrl();
    const hash = opt.fragment || '';
    const cleanQuery = searchParams.toString();
    return `${path}${cleanQuery ? `?${cleanQuery}` : ''}#${hash}`;
  };

  const getTabUrlForDropdown = (opt, tabValue) => {
    const { path, searchParams } = getBaseUrl();
    const parent = filterOptions.find((p) => p.value === tabValue);
    if (!parent) {
      return '#';
    }

    let hash = parent.fragment || '';
    if (opt.fragment) {
      hash = hash ? `${hash}/${opt.fragment}` : opt.fragment;
    }

    const cleanQuery = searchParams.toString();
    return `${path}${cleanQuery ? `?${cleanQuery}` : ''}#${hash}`;
  };

  const getMenuItem = (item, tabValue, anchorActiveTab) => {
    if (item.hidden) return null;
    return (
      <MenuItem
        id={`dropdown-${item.id}`}
        key={item.id}
        component={item.disabled ? 'div' : Link}
        {...(!item.disabled && { href: getTabUrlForDropdown(item, tabValue) })}
        onClick={(e) => {
          if (item.disabled) {
            e.preventDefault();
            return;
          }
          setActiveDropdownTab(currentOpt.value);
          setActiveDropdownSubtab(item.value);
          handlePopoverClose();
        }}
        selected={item.value == activeDropdownSubtab && anchorActiveTab}
        disabled={item.disabled || false}
        sx={{
          padding: 'var(--ds-overlay-item-padding-md)',
          margin: '0 var(--ds-overlay-item-margin-x)',
          borderRadius: 'var(--ds-overlay-item-radius)',
          fontSize: 'var(--ds-text-body)',
          color: 'var(--ds-gray-700)',
          fontWeight: 'var(--ds-font-weight-regular)',
          gap: 'var(--ds-space-2)',
          minWidth: ds.space.mul(0, 94),
          maxWidth: ds.space.mul(0, 120),
          display: 'flex',
          alignItems: 'center',
          textDecoration: 'none',
          transition: 'background var(--ds-motion-micro) var(--ds-motion-ease)',
          '&:hover': { backgroundColor: 'var(--ds-overlay-item-hover-bg)' },
          '&.Mui-selected': {
            color: 'var(--ds-blue-600)',
            backgroundColor: 'var(--ds-overlay-item-selected-bg)',
            fontWeight: 'var(--ds-font-weight-medium)',
          },
          '&.Mui-selected:hover': { backgroundColor: 'var(--ds-overlay-item-selected-bg)' },
          ...(item.disabled
            ? {
                opacity: 0.5,
                cursor: 'not-allowed',
                pointerEvents: 'none',
                color: 'var(--ds-gray-500)',
              }
            : {}),
        }}
      >
        <Box component='span' sx={{ display: 'inline-flex', alignItems: 'center', color: 'inherit', flexShrink: 0 }}>
          <SafeIcon src={item?.icon} height={item?.height || 18} width={item?.width || 18} alt={item.text} />
        </Box>
        <Box component='span' sx={{ flex: 1, fontSize: 'var(--ds-text-body)', color: 'inherit' }}>
          {item.text}
        </Box>
      </MenuItem>
    );
  };

  useEffect(() => {
    if (showGroupedTabs && filterOptions[activeDropdownTab]) {
      const options = filterOptions[activeDropdownTab]?.tabOptions || [];
      const totalLength = options.length;

      // In grouped mode the row is sliced down to the group the active sub-tab
      // belongs to, and Tabs.jsx labels that row from tabOptions[0].tabName.
      // Derive the slice from the active option's own tabName (groups are stored
      // contiguously) instead of hardcoded index windows — those silently fell
      // through to "show every sub-tab under the first group's label" whenever a
      // sub-tab was added past the last window.
      const activeIndex = options.findIndex((option) => option.value === activeDropdownSubtab);
      const activeTabName = activeIndex >= 0 ? options[activeIndex].tabName : undefined;

      if (activeTabName) {
        let start = activeIndex;
        while (start > 0 && options[start - 1].tabName === activeTabName) {
          start -= 1;
        }
        let end = activeIndex + 1;
        while (end < options.length && options[end].tabName === activeTabName) {
          end += 1;
        }
        setRange([start, end]);
      } else {
        setRange([0, totalLength]);
      }
    }
  }, [activeDropdownTab, activeDropdownSubtab, filterOptions, showGroupedTabs]);

  // Next's router leaves router.asPath unchanged when only the hash changes
  // natively (address-bar edit, `location.hash = …`), so re-sync on hashchange too.
  const [hashChangeCount, setHashChangeCount] = useState(0);
  useEffect(() => {
    if (!manageRoute) return undefined;
    const onHashChange = () => setHashChangeCount((n) => n + 1);
    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, [manageRoute]);

  // Sync internal state with URL Hash (Reactive Updates)
  useEffect(() => {
    if (manageRoute) {
      const hashRaw = window.location.hash || '';
      const hash = decodeURIComponent(hashRaw.replace('#', ''));
      const [parentFrag, childFrag] = hash.split('/');

      if (filterOptions.length > 0 && hash) {
        // See getInitialState's matching comment: matches by fragment
        // regardless of disabled, so a permission-gated tab/sub-tab named
        // directly in the URL still highlights as selected.
        const parent = filterOptions.find((opt) => opt.fragment === parentFrag);
        if (parent) {
          // Only update if strictly different to avoid loop
          if (activeDropdownTab !== parent.value) {
            setActiveDropdownTab(parent.value);
          }

          let newSub = 0;
          if (childFrag && parent.tabOptions) {
            const child = parent.tabOptions.find((opt) => opt.fragment === childFrag);
            if (child) {
              newSub = child.value;
            }
          }

          if (activeDropdownSubtab !== newSub) {
            setActiveDropdownSubtab(newSub);
          }
        }
      } else {
        setActiveDropdownTab(getInitialState().tab);
        setActiveDropdownSubtab(getInitialState().subtab);
      }
    }
  }, [router.asPath, filterOptions, manageRoute, hashChangeCount]);

  // Trigger Parent onChange callback
  useEffect(() => {
    if (isFirstMount.current) {
      isFirstMount.current = false;
      // If managing route and hash exists, DO NOT fire the initial callback.
      // This prevents overwriting the URL on load.
      if (manageRoute && window.location.hash && window.location.hash !== '#') {
        return;
      }
    }

    if (onChangeFilter && activeDropdownTab !== undefined) {
      const activeTabOption = filterOptions?.find((opt) => opt.value === activeDropdownTab);
      const activeSubOption = activeTabOption?.tabOptions?.find((opt) => opt.value === (activeDropdownSubtab || 0));
      // The active tab/sub-tab can be disabled (permission-gated) -- either it was
      // named directly in the URL, or it's the index-0 default and that happens to
      // be disabled. Surface it so the page can render a permission-denied
      // placeholder in its content area, in place of that tab's real content,
      // rather than this component silently navigating the user away.
      const blocked = activeTabOption?.disabled ? activeTabOption : activeSubOption?.disabled ? activeSubOption : null;

      onChangeFilter(activeDropdownTab, activeDropdownSubtab || 0, {
        tab: activeDropdownTab,
        subtab: activeDropdownSubtab || 0,
        blocked,
      });
    }
  }, [activeDropdownSubtab, activeDropdownTab, filterOptions]);

  const contentTopMargin = hideParentTabs ? ds.space[4] : ds.space.mul(0, 32);

  // Render the layout's pending-agent reminder below this tab strip, not above it.
  useClaimPendingAgentInstallBanner();

  return (
    <>
      {!hideParentTabs && (
        <Box
          sx={{
            display: 'flex',
            flexDirection: 'column',
            backgroundColor: 'var(--ds-background-100)',
            p,
            boxShadow,
            mt: marginTop,
            position: 'absolute',
            top: 0,
            left: 0,
            right: 0,
            // Higher than the plain "2" a page's own Tabs.jsx active-tab underline
            // uses (e.g. TenantSettings' General/Label Mapping/Features row, which
            // sits below this component as an unrelated sibling stacking context).
            // At equal z-index, later-in-DOM wins ties, so that underline used to
            // paint through this tab strip's own hover dropdown despite the
            // dropdown's local zIndex:3 -- that only wins against z-index'd
            // descendants of *this* Box, not against unrelated page content.
            zIndex: 5,
            borderTop: '0.5px solid var(--ds-gray-200)',
          }}
          onMouseLeave={handlePopoverClose}
        >
          <Box
            sx={{
              display: 'flex',
              justifyContent: 'space-between',
              overflowX: 'auto',
              height: '100%',
              scrollbarWidth: 'thin',
              '&::-webkit-scrollbar': {
                paddingTop: 'var(--ds-space-2)',
                width: '0.4em',
                height: ds.space[1],
              },
              '&::-webkit-scrollbar-track': {
                boxShadow: `inset 0 0 ${ds.space.mul(0, 3)} transparent`,
                webkitBoxShadow: `inset 0 0 ${ds.space.mul(0, 3)} transparent`,
              },
              '&::-webkit-scrollbar-thumb': {
                backgroundColor: ds.gray.alpha[300],
              },
            }}
          >
            <Box>
              {currentOpt?.tabOptions && anchorEl && (
                <Popover
                  sx={{
                    // Explicit local z-index: disablePortal keeps this popover a DOM
                    // descendant of the tab strip (required so onMouseLeave above
                    // doesn't fire while the pointer crosses from the tab button into
                    // the menu), which means it's stacked within the tab strip's own
                    // z-index context rather than at the page's modal layer. Without
                    // this, the active tab's sliding indicator bar (z-index 2 on its
                    // own ::after, see tabsRootRef below) could paint over it.
                    zIndex: 3,
                    '& .MuiPopover-paper': {
                      backgroundColor: 'var(--ds-overlay-bg)',
                      borderRadius: 'var(--ds-overlay-radius)',
                      border: 'none',
                      boxShadow: 'var(--ds-overlay-shadow)',
                      overflow: 'hidden',
                      marginTop: 'var(--ds-overlay-anchor-gap)',
                      padding: 'var(--ds-overlay-padding-y) 0',
                      animation: 'overlaySurfaceEnter var(--ds-overlay-enter-duration) var(--ds-overlay-enter-easing)',
                      '@keyframes overlaySurfaceEnter': {
                        '0%': { opacity: 0, transform: `scaleY(0.9) translateY(${ds.space.mul(0, -4)})` },
                        '100%': { opacity: 1, transform: 'scaleY(1) translateY(0)' },
                      },
                    },
                  }}
                  id='mouse-over-popover'
                  anchorEl={anchorEl}
                  open={Boolean(anchorEl)}
                  onClose={handlePopoverClose}
                  anchorOrigin={{
                    vertical: 'bottom',
                    horizontal: 'left',
                  }}
                  transformOrigin={{
                    vertical: 'top',
                    horizontal: 'left',
                  }}
                  disablePortal={true}
                >
                  <Box onMouseLeave={handlePopoverClose}>
                    {showGroupedTabs ? (
                      <Box
                        sx={{
                          display: isGroupedTabs && 'grid',
                          gridTemplateColumns: isGroupedTabs && '1fr 1fr',
                          columnGap: isGroupedTabs && ds.space[3],
                          maxWidth: isGroupedTabs ? ds.space.mul(0, 245) : '100%',
                        }}
                      >
                        {Object.entries(groupByTabName(currentOpt.tabOptions)).map(([tabName, options]) => (
                          <Box key={tabName}>
                            {tabName && tabName !== 'undefined' && (
                              <Typography
                                sx={{
                                  padding: 'var(--ds-space-2) var(--ds-space-3) var(--ds-space-1)',
                                  fontSize: 'var(--ds-text-caption)',
                                  color: 'var(--ds-gray-700)',
                                  fontWeight: 'var(--ds-font-weight-semibold)',
                                  textTransform: 'uppercase',
                                  letterSpacing: '0.02em',
                                }}
                              >
                                {tabName}
                              </Typography>
                            )}
                            {options.map((item) => getMenuItem(item, currentOpt.value, currentOpt.value === activeDropdownTab))}
                          </Box>
                        ))}
                      </Box>
                    ) : (
                      currentOpt.tabOptions.map((item) => getMenuItem(item, currentOpt.value, currentOpt.value === activeDropdownTab))
                    )}
                  </Box>
                </Popover>
              )}
              {!!filterOptions.length && (
                <Box
                  ref={tabsRootRef}
                  sx={{
                    position: 'relative',
                    display: 'flex',
                    alignItems: 'flex-start',
                    gap: 'var(--ds-space-1)',
                    paddingBottom: 'var(--ds-space-1)',
                    '&::before': {
                      content: '""',
                      position: 'absolute',
                      top: 0,
                      left: 0,
                      height: ds.space.mul(0, 17),
                      width: 'var(--at-indicator-width, 0px)',
                      transform: 'translate3d(var(--at-indicator-x, 0px), 0, 0)',
                      backgroundColor: 'var(--ds-tab-active-bg, var(--ds-blue-200))',
                      borderRadius: 'var(--ds-radius-md)',
                      transition: 'transform 280ms cubic-bezier(0.2, 0.8, 0.2, 1)',
                      willChange: 'transform',
                      zIndex: 0,
                      pointerEvents: 'none',
                    },
                    '&::after': {
                      content: '""',
                      position: 'absolute',
                      bottom: 0,
                      left: 0,
                      height: ds.space[0],
                      width: 'var(--at-indicator-width, 0px)',
                      transform: 'translate3d(var(--at-indicator-x, 0px), 0, 0)',
                      backgroundColor: 'var(--ds-tab-active-indicator, var(--ds-brand-500))',
                      borderRadius: 'var(--ds-radius-sm)',
                      transition: 'transform 280ms cubic-bezier(0.2, 0.8, 0.2, 1)',
                      willChange: 'transform',
                      zIndex: 2,
                      pointerEvents: 'none',
                    },
                  }}
                >
                  {filterOptions.map((opt, _idx) => {
                    if (opt.hidden) return null;
                    const selected = activeDropdownTab === opt.value;
                    const tabButton = (
                      <Button
                        component={Link}
                        href={getTabUrl(opt)}
                        disableRipple
                        disableFocusRipple
                        data-tab-selected={selected ? 'true' : 'false'}
                        data-popover-open={currentOpt?.value === opt.value && Boolean(anchorEl) ? 'true' : 'false'}
                        onClick={() => {
                          setActiveDropdownTab(currentOpt.value);
                          setActiveDropdownSubtab(0);
                        }}
                        id={`anchor-tab-${opt?.id || opt?.name}`}
                        sx={{
                          position: 'relative',
                          width: 'max-content',
                          textTransform: 'none',
                          cursor: 'pointer',
                          fontFamily: 'var(--ds-font-display)',
                          fontSize: 'var(--ds-text-small)',
                          lineHeight: 1,
                          fontWeight: selected ? 'var(--ds-font-weight-semibold)' : 'var(--ds-font-weight-regular)',
                          height: ds.space.mul(0, 17),
                          padding: `0 ${ds.space[2]}`,
                          borderRadius: 'var(--ds-radius-md)',
                          backgroundColor: 'transparent',
                          color: selected ? 'var(--ds-tab-active, var(--ds-brand-700))' : 'var(--ds-gray-700)',
                          transition: 'color 200ms ease, background-color 200ms ease',
                          display: 'inline-flex',
                          alignItems: 'center',
                          gap: 'var(--ds-space-1)',
                          '& .tab-icon': {
                            width: ds.space.mul(0, 11),
                            height: ds.space.mul(0, 11),
                            display: 'inline-flex',
                            alignItems: 'center',
                            justifyContent: 'center',
                            color: selected ? 'var(--ds-gray-700)' : 'var(--ds-gray-600)',
                            filter: selected ? 'grayscale(1) brightness(0.45)' : 'grayscale(1) brightness(0.85)',
                            transition: 'filter 200ms ease, color 200ms ease',
                            '& img': { objectFit: 'contain' },
                            '& svg': { maxWidth: '100%', maxHeight: '100%' },
                            '& svg path, & svg circle, & svg rect, & svg polygon, & svg line': {
                              stroke: selected ? 'var(--ds-gray-700)' : 'var(--ds-gray-600)',
                            },
                          },
                          '&:hover .arrow-icon, &[data-popover-open="true"] .arrow-icon': { transform: 'rotate(180deg)' },
                          '& .arrow-icon': {
                            transition: 'transform 0.3s ease',
                            color: selected ? 'var(--ds-tab-active, var(--ds-brand-700))' : 'var(--ds-gray-500)',
                          },
                          '&:hover:not([data-tab-selected="true"]), &[data-popover-open="true"]:not([data-tab-selected="true"])': {
                            backgroundColor: 'var(--ds-gray-100)',
                            color: 'var(--ds-tab-active, var(--ds-brand-700))',
                          },
                          '&:hover': {
                            // selected tab keeps the sliding pill as its visual; no hover bg
                            backgroundColor: 'transparent',
                          },
                          '&:focus-visible': {
                            outline: 'none',
                            boxShadow: '0 0 0 3px var(--ds-blue-100)',
                          },
                          '&.Mui-disabled': { opacity: 0.5, pointerEvents: 'none' },
                        }}
                        disabled={opt.disabled || false}
                        aria-owns={anchorEl && !disableHoverSubmenu ? 'mouse-over-popover' : undefined}
                        aria-haspopup={disableHoverSubmenu ? undefined : 'true'}
                        aria-current={selected ? 'page' : undefined}
                        {...(!disableHoverSubmenu && {
                          onMouseOver: (e) => {
                            handlePopoverOpen(e, opt);
                          },
                        })}
                      >
                        <SafeIcon
                          src={opt.icon}
                          alt={opt.name}
                          className='tab-icon'
                          {...(opt.iconSize && { width: opt.iconSize, height: opt.iconSize, style: { width: opt.iconSize, height: opt.iconSize } })}
                        />
                        <Box display={'inline-flex'} alignItems={'center'} gap={'var(--ds-space-2)'}>
                          <span>{opt.name}</span>
                          {/* Same formatter and same chip size as Tabs.jsx. This
                              strip and the sub-tab strip below it are rendered by
                              two different code paths, so a count formatted only
                              in one of them shows "99+" above and "3.4k" below on
                              the same page. */}
                          {opt.count && !opt.disabled && (
                            <Chip variant='count' size='2xs' tone={selected ? 'info' : 'neutral'}>
                              {formatTabCount(opt.count)}
                            </Chip>
                          )}
                        </Box>
                        {opt.betaIcon && (
                          <SafeIcon
                            src={BetaIcon}
                            alt='Beta icon'
                            style={{ height: ds.space.mul(0, 10), width: ds.space.mul(0, 10), marginTop: ds.space.mul(0, -5) }}
                          />
                        )}
                        {opt.tabOptions && !disableHoverSubmenu && (
                          <SafeIcon
                            src={MenuArrowDownIcon}
                            alt='down arrow'
                            className='arrow-icon'
                            style={{ height: ds.space[4], width: ds.space[4] }}
                          />
                        )}
                      </Button>
                    );
                    return (
                      <Box key={opt?.name} display='flex' flexDirection='column' zIndex={1} position='relative'>
                        {/* A disabled tab needs a <span> wrapper so the Tooltip still
                          gets hover events (the disabled Button has pointer-events:none). */}
                        {opt.disabled && opt.disabledTooltip ? (
                          <Tooltip title={opt.disabledTooltip}>
                            <span style={{ display: 'inline-flex' }}>{tabButton}</span>
                          </Tooltip>
                        ) : (
                          tabButton
                        )}
                      </Box>
                    );
                  })}
                </Box>
              )}
            </Box>
            {buttonTitle && (
              <Box sx={{ mr: 'var(--ds-space-5)' }}>
                <DsButton onClick={handleButtonAction} size='lg' tone='primary'>
                  {buttonTitle}
                </DsButton>
              </Box>
            )}
            {buttonComponent}
          </Box>
        </Box>
      )}

      {/* flow-root keeps the banner's own top margin from collapsing into this one. */}
      <Box mt={contentTopMargin} sx={{ display: 'flow-root' }}>
        <ErrorBoundary resetKey={router.asPath}>
          <PendingAgentInstallBanner />
        </ErrorBoundary>
        {filterOptions?.[activeDropdownTab]?.options?.length > 0 && !filterOptions[activeDropdownTab]?.disabled ? (
          <Box position={'relative'} mb={ds.space[2]}>
            <Box
              sx={{
                display: 'flex',
                backgroundColor: 'var(--ds-background-100)',
                p: 'var(--ds-space-2) var(--ds-space-5) 0 var(--ds-space-5)',
                boxShadow: `0 1px ${ds.space[0]} ${ds.gray.alpha[100]}`,
                alignItems: 'center',
                border: '1px solid var(--ds-gray-200)',
                borderRadius: 'var(--ds-radius-md)',
                gap: 'var(--ds-space-2)',
              }}
            >
              {filterOptions[activeDropdownTab]?.options.map((opt, _idx) => (
                <React.Fragment key={opt.id}>
                  {_idx > 0 && <Box sx={{ height: ds.space[4], width: '1px', backgroundColor: 'var(--ds-gray-200)' }} />}
                  <Button
                    onClick={() => handleClickScroll(opt.id)}
                    sx={{
                      textTransform: 'unset',
                      fontSize: 'var(--ds-text-body)',
                      fontWeight: 'var(--ds-font-weight-regular)',
                      color: 'var(--ds-gray-700)',
                      px: 'var(--ds-space-3)',
                      py: 'var(--ds-space-2)',
                      mb: 'var(--ds-space-2)',
                      minHeight: 0,
                      minWidth: 0,
                      borderRadius: 'var(--ds-radius-sm)',
                      transition: 'color 120ms ease, background-color 120ms ease',
                      '&:hover': {
                        color: 'var(--ds-gray-700)',
                        backgroundColor: 'var(--ds-brand-100)',
                      },
                    }}
                  >
                    {opt.name}
                  </Button>
                </React.Fragment>
              ))}
            </Box>
          </Box>
        ) : filterOptions[activeDropdownTab]?.tabOptions?.length > 0 ? (
          <Box position={'relative'} mb={ds.space[4]}>
            <Tabs
              options={{
                ...filterOptions[activeDropdownTab],
                tabOptions: (showGroupedTabs
                  ? filterOptions[activeDropdownTab]?.tabOptions?.slice(range[0], range[1])
                  : filterOptions[activeDropdownTab]?.tabOptions
                )?.map((opt) => ({
                  ...opt,
                  // A sub-tab with no disabled/tooltip of its own inherits its parent's --
                  // otherwise a permission-gated parent (e.g. Optimize) renders every one
                  // of its sub-tabs (Right Sizing, Configuration, ...) as fully enabled.
                  disabled: opt.disabled ?? filterOptions[activeDropdownTab]?.disabled,
                  disabledTooltip: opt.disabledTooltip ?? filterOptions[activeDropdownTab]?.disabledTooltip,
                  ...(!showGroupedTabs && { showBottomMargin: true }),
                })),
              }}
              value={activeDropdownSubtab}
              smallSize={true}
              onChange={(v) => {
                setActiveDropdownSubtab(v);
              }}
              showBorderBottom={showBorderBottom}
              showCustomRounded={showCustomRounded}
              p={tabPadding}
              showGroupedTabs={showGroupedTabs}
              tooltip={tooltip}
              tabScopedQueryParams={tabScopedQueryParams}
            />
          </Box>
        ) : (
          <Box mb={ds.space[2]} position={'relative'} />
        )}
      </Box>
    </>
  );
};

AnchorComponent.propTypes = {
  p: PropTypes.string,
  filterOptions: PropTypes.array,
  marginTop: PropTypes.oneOfType([PropTypes.number, PropTypes.string]),
  onChangeFilter: PropTypes.func,
  boxShadow: PropTypes.string,
  buttonTitle: PropTypes.string,
  handleButtonAction: PropTypes.func,
  buttonComponent: PropTypes.element,
  manageRoute: PropTypes.bool,
  showCustomRounded: PropTypes.bool,
  showBorderBottom: PropTypes.bool,
  tabPadding: PropTypes.string,
  groupedTabs: PropTypes.bool,
  showGroupedTabs: PropTypes.bool,
  disableHoverSubmenu: PropTypes.bool,
  tabScopedQueryParams: PropTypes.arrayOf(PropTypes.string),
  tooltip: PropTypes.string,
  hideParentTabs: PropTypes.bool,
};

export default AnchorComponent;
