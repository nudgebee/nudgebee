import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useRouter } from 'next/router';
import { Box, Stack, Typography } from '@mui/material';
import {
  closestCenter,
  DndContext,
  DragOverlay,
  KeyboardSensor,
  PointerSensor,
  useSensor,
  useSensors,
  type DragEndEvent,
  type DragStartEvent,
} from '@dnd-kit/core';
import { arrayMove, rectSortingStrategy, SortableContext, sortableKeyboardCoordinates } from '@dnd-kit/sortable';
import { Button } from '@ui/Button';
import FilterDropdown from '@ui/FilterDropdown';
import { Chip } from '@ui/Chip';
import { Label } from '@ui/Label';
import { DropdownMenu } from '@ui/DropdownMenu';
import { EmptyState } from '@ui/EmptyState';
import { Input } from '@ui/Input';
import { Modal } from '@ui/Modal';
import { snackbar } from '@ui/Toast';
import Tooltip from '@ui/Tooltip';
import AddOutlinedIcon from '@mui/icons-material/AddOutlined';
import DataObjectOutlinedIcon from '@mui/icons-material/DataObjectOutlined';
import DragIndicatorIcon from '@mui/icons-material/DragIndicator';
import InfoOutlinedIcon from '@mui/icons-material/InfoOutlined';
import KeyboardArrowDownIcon from '@mui/icons-material/KeyboardArrowDown';
import LibraryBooksOutlinedIcon from '@mui/icons-material/LibraryBooksOutlined';
import SearchIcon from '@mui/icons-material/Search';
import BackButton from '@shared/buttons/BackButton';
import CustomDateTimeRangePicker from '@shared/widgets/CustomDateTimeRangePicker';
import DashboardVariablesModal from './DashboardVariablesModal';
import { isNudgebeeVariable, sameVariables, useDashboardVariables, variableReach } from './dashboardVariables';
import Datetime from '@shared/format/Datetime';
import SafeIcon from '@shared/icons/SafeIcon';
import { downloadIcon, writeIconLight } from '@assets';
import { ds } from '@utils/colors';
import { getUpstreamStatus } from '@lib/errorMessages';
import apiDashboards, { EMPTY_DEFINITION, type AccountOption, type Dashboard, type DashboardDefinition, type Panel } from '@api1/dashboards';
import SortablePanel from './SortablePanel';
import usePanelResize from './usePanelResize';
import { downloadNodeAsPng, EXPORT_HIDE_ATTR, waitForPanels } from './panelImage';
import EditDashboardJsonModal from './EditDashboardJsonModal';
import type { EditableDashboard } from './dashboardJson';
import PanelEditorModal from './PanelEditorModal';
import PanelLibraryModal from './PanelLibraryModal';
import { blankPanel, panelSpan } from './panelDefaults';
import { resolvePanelAccounts } from './panelAccounts';
import { PANEL_PARAM, withPanelParam } from './panelLink';
import { refreshedRange, savedRangeMs, type DashboardRange } from './dashboardRange';
import { autoRefreshMs, formatRefreshMs, fromRefreshValue, parseRefreshMs, REFRESH_AUTO, refreshOptions, toRefreshValue } from './dashboardRefresh';
import RefreshIntervalButton from './RefreshIntervalButton';
import useAutoRefresh from '@hooks/useAutoRefresh';
import type { VariableValues } from './templating';

interface Props {
  dashboard: Dashboard;
  /** Every account the viewer can see; each panel's scope resolves against it. */
  accounts: AccountOption[];
  /** Values injected by the host page (namespace / workload / pod on a detail page). */
  context?: VariableValues;
  onBack?: () => void;
  /** Hands back the saved dashboard after an in-place edit, so the host restates it. */
  onChange?: (saved: Dashboard) => void;
  canEdit?: boolean;
  /**
   * Opens straight in edit mode. Set by every path that arrives here to author
   * rather than to read — a template, New dashboard, the listing's edit action.
   */
  initialEditing?: boolean;
}

const HOUR_MS = 60 * 60 * 1000;

/** Where the toolbar parks. */
const APP_HEADER_HEIGHT = `calc(${ds.space.mul(0, 28)} + 2px)`;

/** Gap between panels, in px. */
const GRID_GAP = 10;

/** How long a panel stays outlined after a jump lands on it. */
const HIGHLIGHT_MS = 2000;

/**
 * Where the author was headed when the unsaved-changes prompt stopped them.
 * `edit` is the toolbar's own Discard — it leaves edit mode without leaving the
 * screen; the other two leave the screen entirely.
 */
type Exit = { to: 'edit' } | { to: 'back' } | { to: 'route'; url: string; hashOnly?: boolean };

/** The definition's settings beside its panels. */
type DashboardSettings = Pick<DashboardDefinition, 'variables' | 'time_from' | 'refresh'>;

/** What one save writes; anything left out is taken from the saved dashboard. */
type DashboardChange = { title?: string; description?: string; panels?: Panel[]; settings?: DashboardSettings };

/** The answer to "someone else saved this dashboard since you opened it". */
type ConflictChoice = 'reload' | 'overwrite' | 'cancel';

const DashboardView: React.FC<Props> = ({ dashboard, accounts, context, onBack, onChange, canEdit, initialEditing = false }) => {
  const router = useRouter();
  // Opens on the range the dashboard saved (time_from), else the last hour: a
  // dashboard is read live, and an hour keeps the per-panel provider queries
  // cheap enough to fan out across accounts.
  const [range, setRange] = useState<DashboardRange>(() => {
    const now = Date.now();
    const saved = savedRangeMs(dashboard.definition?.time_from);
    const span = saved ?? HOUR_MS;
    return { startDate: now - span, endDate: now, shortcutClickTime: span, saved: saved !== undefined };
  });

  const [refreshToken, setRefreshToken] = useState(0);

  /**
   * Exporting the whole dashboard as an image. `capturing` overrides every panel's scroll gate —
   * panels below the fold have deliberately not fetched, and would rasterise as skeletons.
   */
  const gridRef = React.useRef<HTMLDivElement | null>(null);
  const [capturing, setCapturing] = useState(false);
  const [exporting, setExporting] = useState(false);

  const exportPng = async () => {
    if (!gridRef.current) return;
    setExporting(true);
    setCapturing(true);
    try {
      // One frame for the panels to re-render with their gate lifted, so the
      // pending markers exist before they are counted.
      await new Promise((resolve) => requestAnimationFrame(() => resolve(null)));
      const settled = await waitForPanels(gridRef.current);
      if (!settled) {
        // Export anyway: fourteen panels and one spinner beats no file at all,
        // as long as the viewer knows which they got.
        snackbar.warning('Some panels were still loading — they appear empty in the image.');
      }
      await downloadNodeAsPng(gridRef.current, dashboard.title, 'dashboard');
    } catch (err) {
      console.error('dashboard export failed', err);
      snackbar.error('Could not export this dashboard as an image.');
    } finally {
      setExporting(false);
    }
  };

  /** Refreshes every panel, moving the range to now only where the range is meant to move — see refreshedRange. */
  const refreshAll = () => {
    setRange((prev) => refreshedRange(prev, Date.now()));
    setRefreshToken((n) => n + 1);
  };

  const savedPanels = dashboard.definition?.panels || [];

  /*
   * One account filter for the whole dashboard. Each panel is still scoped to
   * its own accounts — that is authored — but a viewer comparing clusters wants
   * to narrow every panel to the same ones at once, not pick the same account
   * in each panel's header in turn. Empty means no filter, the toolbar-filter
   * convention, so every panel shows all of its accounts. A panel's own picker
   * survives and narrows further, within this selection.
   */
  const [accountFilter, setAccountFilter] = useState<string[]>([]);
  const clearAccountFilter = useCallback(() => setAccountFilter([]), []);

  /*
   * Editing happens HERE rather than on a separate editor screen: a panel is authored against what the
   * dashboard is currently showing, and bouncing to a form-only page loses that.
   */
  /** A dashboard with no id has never been written. */
  const isNew = !dashboard.id;

  const [draftPanels, setDraftPanels] = useState<Panel[] | null>(initialEditing ? savedPanels.slice() : null);
  // Title and description are edited in the toolbar itself while in edit mode,
  // and committed by the same Save as the layout — there is no separate rename.
  const [titleDraft, setTitleDraft] = useState(dashboard.title);
  const [descriptionDraft, setDescriptionDraft] = useState(dashboard.description || '');
  /**
   * The dashboard's own settings — default time range, refresh — when the draft
   * changes them. Only the JSON editor edits these, so null (the usual case)
   * means "as saved".
   */
  const [draftSettings, setDraftSettings] = useState<DashboardSettings | null>(null);
  const settingsChanged =
    draftSettings !== null &&
    ((draftSettings.time_from || '') !== (dashboard.definition?.time_from || '') ||
      (draftSettings.refresh || '') !== (dashboard.definition?.refresh || '') ||
      !sameVariables(draftSettings.variables, dashboard.definition?.variables));

  const editing = draftPanels !== null;
  const panels = draftPanels ?? savedPanels;

  /*
   * The refresh interval, as the picker shows it. Seeded from the saved
   * definition — which until now nothing read — and it follows that value
   * whenever it changes under this screen: the JSON editor applying one, a
   * conflict reloading a newer copy, the host handing over a different
   * dashboard. A viewer's own pick is session-only; making it the dashboard's
   * default is an edit, and goes through `draftSettings` below.
   */
  const definitionRefresh = toRefreshValue(draftSettings ? draftSettings.refresh : dashboard.definition?.refresh);
  const [refreshValue, setRefreshValue] = useState(definitionRefresh);
  useEffect(() => {
    setRefreshValue(definitionRefresh);
  }, [definitionRefresh]);

  /** Outside edit mode, picking an interval starts the timer. Inside it, the timer is held and the pick is what Save stores. */
  const pickRefresh = (next: string) => {
    setRefreshValue(next);
    if (!editing) return;
    // The other two settings are carried through untouched: this writes the
    // whole settings draft, and dropping them would save them away.
    setDraftSettings((prev) => ({
      variables: prev ? prev.variables : dashboard.definition?.variables,
      time_from: prev ? prev.time_from : dashboard.definition?.time_from,
      refresh: fromRefreshValue(next),
    }));
  };

  /*
   * The grid's drawn width, in 100px steps, which is what Auto divides the time
   * range by. Stepped because a drag-resize would otherwise re-arm the timer on
   * every frame it reports. 0 until the grid has measured, and `autoRefreshMs`
   * reads that as "no width yet" and returns the floor.
   */
  const [gridWidth, setGridWidth] = useState(0);
  useEffect(() => {
    const node = gridRef.current;
    if (!node || typeof ResizeObserver === 'undefined') return undefined;
    const observer = new ResizeObserver(([entry]) => setGridWidth(Math.round(entry.contentRect.width / 100) * 100));
    observer.observe(node);
    return () => observer.disconnect();
  }, []);

  // Worked out whether or not Auto is the current pick, because the picker names it either way: choosing
  // Auto should say what you are about to get rather than leave you watching the network tab.
  const autoMs = autoRefreshMs(range.endDate - range.startDate, gridWidth);
  const refreshMs = refreshValue === REFRESH_AUTO ? autoMs : parseRefreshMs(refreshValue);

  /*
   * The control shows an interval and nothing else, so the tooltip is where the
   * state is spelled out — including that the timer is held while editing,
   * which would otherwise look like a picker that quietly does nothing.
   */
  const refreshTooltip = !refreshMs
    ? 'Auto refresh is off'
    : editing
    ? `Saved as this dashboard's default: every ${formatRefreshMs(refreshMs)}. The timer runs outside edit mode.`
    : refreshValue === REFRESH_AUTO
    ? `Refreshing every ${formatRefreshMs(refreshMs)}, worked out from the time range`
    : `Refreshing every ${formatRefreshMs(refreshMs)}`;

  /*
   * Held while authoring — a tick under the panel editor would move the data
   * the author is working against — and while capturing, because the PNG export
   * lifts every panel's scroll gate and a refetch mid-rasterise lands in the
   * file as blank panels.
   */
  useAutoRefresh(refreshMs, refreshAll, { enabled: !editing && !capturing });

  /*
   * The dropdowns follow the draft, so an author sees a variable work before
   * saving it. The choices come from the accounts on screen. The host page's
   * values win: a dashboard on a detail page is about that page's namespace.
   */
  const declaredVariables = useMemo(
    () => (draftSettings ? draftSettings.variables : dashboard.definition?.variables) || [],
    [draftSettings, dashboard.definition?.variables]
  );
  const variableAccounts = useMemo(() => {
    if (accountFilter.length > 0) return accounts.filter((a) => accountFilter.includes(a.value));
    const scoped = new Map(panels.flatMap((p) => resolvePanelAccounts(p, accounts)).map((a) => [a.value, a]));
    // A dashboard with no scoped panel yet still lists choices, so a variable can be declared before it is used.
    return scoped.size > 0 ? [...scoped.values()].sort((a, b) => a.value.localeCompare(b.value)) : accounts;
  }, [accountFilter, panels, accounts]);
  const dashboardVariables = useDashboardVariables({
    variables: declaredVariables,
    accounts: variableAccounts,
    panels,
    startTime: range.startDate,
    endTime: range.endDate,
    context,
  });
  const variables = useMemo(() => ({ ...dashboardVariables.values, ...(context || {}) }), [dashboardVariables.values, context]);
  // Cheap because a definition is a few dozen small objects, and it compares
  // what actually gets written rather than tracking a dirty flag per gesture.
  const dirty =
    editing &&
    (isNew ||
      titleDraft !== dashboard.title ||
      descriptionDraft !== (dashboard.description || '') ||
      settingsChanged ||
      JSON.stringify(draftPanels) !== JSON.stringify(savedPanels));

  /**
   * Whether leaving right now would lose work. A create counts as `dirty` from
   * the moment it opens — `isNew` forces that so Save always writes — but a
   * blank New dashboard nobody has typed into has nothing to warn about.
   */
  const unsavedWork = editing && (isNew ? Boolean(titleDraft.trim() || descriptionDraft.trim() || panels.length || settingsChanged) : dirty);

  const [editingPanel, setEditingPanel] = useState<Panel | null>(null);
  const [panelModalOpen, setPanelModalOpen] = useState(false);
  const [libraryOpen, setLibraryOpen] = useState(false);
  const [jsonOpen, setJsonOpen] = useState(false);
  const [variablesOpen, setVariablesOpen] = useState(false);
  /** Set when Save refused JSON the author applied: the editor reopens on it, with the reason. */
  const [jsonReopen, setJsonReopen] = useState<{ error: string } | null>(null);
  /** Whether JSON was applied to the draft since it was last saved or discarded. */
  const jsonApplied = useRef(false);
  /** Why the last save was refused, as the server put it. */
  const lastSaveError = useRef('');
  const [saving, setSaving] = useState(false);
  /** Non-null while the leave prompt is up; holds the exit it is holding back. */
  const [pendingExit, setPendingExit] = useState<Exit | null>(null);
  /**
   * One free pass through the route guard, for a navigation this screen asked
   * for: the shallow push the host makes when a create is saved, and the leave
   * the author has just agreed to. Consumed by the first route change it sees.
   */
  const allowNavigation = useRef(false);
  /** The newer saved copy the conflict prompt describes. Kept after it closes so the text holds through the fade. */
  const [conflict, setConflict] = useState<Dashboard | null>(null);
  const [conflictOpen, setConflictOpen] = useState(false);
  /** Settles the save waiting on the conflict prompt with the author's answer. */
  const answerConflict = useRef<((choice: ConflictChoice) => void) | null>(null);
  // A save left waiting on a prompt that unmounted with the screen is abandoned.
  useEffect(() => () => answerConflict.current?.('cancel'), []);
  /** The panel awaiting delete confirmation. Held whole so the prompt can name it. */
  const [pendingDelete, setPendingDelete] = useState<Panel | null>(null);
  /** The panel under the cursor mid-drag; drives the DragOverlay. */
  const [activeId, setActiveId] = useState<number | null>(null);

  /*
   * Jumping to a panel — from the toolbar's picker, or a link carrying the panel parameter. A dashboard of a
   * few dozen panels is several screens tall, and scrolling for one by eye is the slow way to find it.
   */
  const toolbarRef = useRef<HTMLDivElement | null>(null);
  const [highlightedId, setHighlightedId] = useState<number | null>(null);
  const highlightTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  /** The linked panel already scrolled to, so the link is followed once. */
  const followedLink = useRef('');
  useEffect(
    () => () => {
      if (highlightTimer.current) clearTimeout(highlightTimer.current);
    },
    []
  );

  const scrollToPanel = useCallback((id: number) => {
    const node = gridRef.current?.querySelector<HTMLElement>(`[data-testid="sortable-panel-${id}"]`);
    if (!node) return;
    // Lands below the sticky toolbar rather than under it: where the bar sits once stuck (its `top`), plus its
    // height — measured, because it wraps on narrow screens. Not its current edge, which is lower until it sticks.
    const toolbar = toolbarRef.current;
    const stuckBottom = toolbar ? (parseFloat(window.getComputedStyle(toolbar).top) || 0) + toolbar.offsetHeight : 0;
    node.style.scrollMarginTop = `${stuckBottom + GRID_GAP}px`;
    node.scrollIntoView({ behavior: 'smooth', block: 'start' });
    // The outline says which of the panels now on screen was the one asked for.
    setHighlightedId(id);
    if (highlightTimer.current) clearTimeout(highlightTimer.current);
    highlightTimer.current = setTimeout(() => setHighlightedId(null), HIGHLIGHT_MS);
  }, []);

  /** Jumps, and names the panel in the URL so the address bar is a link to it. */
  const jumpToPanel = (id: number) => {
    scrollToPanel(id);
    // Already there — the link effect below must not scroll to it a second time when the URL catches up.
    followedLink.current = String(id);
    // `replace`: a jump is moving around one page, not a step Back should walk through.
    const url = new URL(withPanelParam(window.location.href, String(id)));
    router.replace(`${url.pathname}${url.search}${url.hash}`, undefined, { shallow: true, scroll: false });
  };

  // A link naming a panel scrolls to it once the dashboard has drawn — once, so a later render (a refresh,
  // leaving edit mode) does not yank the viewer back to it.
  const linkedPanel = router.isReady && typeof router.query[PANEL_PARAM] === 'string' ? (router.query[PANEL_PARAM] as string) : '';
  useEffect(() => {
    if (!linkedPanel || editing || followedLink.current === linkedPanel) return undefined;
    const target = savedPanels.find((p) => String(p.id) === linkedPanel);
    if (!target) return undefined;
    followedLink.current = linkedPanel;
    // One frame, so the grid has laid out before it is measured.
    const frame = requestAnimationFrame(() => scrollToPanel(target.id));
    return () => cancelAnimationFrame(frame);
  }, [linkedPanel, editing, savedPanels, scrollToPanel]);

  /**
   * Writes the dashboard back. `expectedVersion` is the revision the write
   * replaces — the one this screen loaded, unless the author chose to overwrite
   * a newer one.
   */
  const persist = async (change: DashboardChange, expectedVersion = dashboard.version): Promise<boolean> => {
    setSaving(true);
    // A create answers with its new id and the host writes it into the URL. That
    // push is this screen's own doing, so the guard below must not hold it.
    allowNavigation.current = true;
    lastSaveError.current = '';
    try {
      const res = await apiDashboards.saveDashboard({
        // Empty on a dashboard that has never been written — `saveDashboard`
        // reads that as a create rather than an update.
        id: dashboard.id,
        // Every save sends the whole definition, so one written over a newer
        // save would silently undo it. The server refuses that with a 409.
        expected_version: dashboard.id ? expectedVersion : undefined,
        title: change.title ?? dashboard.title,
        description: change.description ?? dashboard.description,
        // Falls back to the SAVED panels, never the draft: renaming mid-edit
        // must not smuggle an unsaved layout along with the new title.
        definition: {
          ...EMPTY_DEFINITION,
          ...(dashboard.definition || {}),
          // Written field by field so a setting the draft removed is removed, not left as saved.
          ...(change.settings
            ? { variables: change.settings.variables, time_from: change.settings.time_from, refresh: change.settings.refresh }
            : {}),
          panels: change.panels ?? savedPanels,
        },
        // The server writes whatever arrives, an absent list as empty, and this
        // screen has no tag control — so pass them through or a save erases them.
        tags: dashboard.tags,
      });

      // The gateway reports handler failures in `errors`, not by throwing, so a
      // success toast keyed only on the absence of an exception would lie.
      if (res.errors || !res.data) {
        const message = Array.isArray(res.errors) ? (res.errors[0] as any)?.message : null;
        // Nothing was written and nothing navigates — hand the pass back.
        allowNavigation.current = false;
        if (dashboard.id && getUpstreamStatus({ errors: res.errors }) === 409) {
          return await resolveConflict(change, message);
        }
        lastSaveError.current = message || 'Could not save the dashboard.';
        snackbar.error(lastSaveError.current);
        return false;
      }
      onChange?.(res.data);
      return true;
    } finally {
      // Guarantees the toolbar and every panel control unfreeze on both exits.
      setSaving(false);
    }
  };

  /**
   * Someone saved this dashboard after it was opened. Asks the author whether to
   * load that version or write this one over it, and answers as `persist` does.
   * The toolbar stays frozen until they choose.
   */
  const resolveConflict = async (change: DashboardChange, message: string | null): Promise<boolean> => {
    const latest = (await apiDashboards.getDashboard(dashboard.id)).data?.dashboard;
    if (!latest) {
      // Without the newer copy there is nothing to reload or name — say why the save failed.
      snackbar.error(message || 'This dashboard was saved by someone else after you opened it.');
      return false;
    }
    const choice = await new Promise<ConflictChoice>((resolve) => {
      answerConflict.current = resolve;
      setConflict(latest);
      setConflictOpen(true);
    });
    answerConflict.current = null;
    setConflictOpen(false);
    // Against the version just read, so a third save landing meanwhile asks again.
    if (choice === 'overwrite') return persist(change, latest.version);
    if (choice === 'reload') reloadLatest(latest);
    return false;
  };

  /** Shows the newer copy and drops this screen's unsaved edits — the conflict prompt's Reload. */
  const reloadLatest = (latest: Dashboard) => {
    onChange?.(latest);
    setTitleDraft(latest.title);
    setDescriptionDraft(latest.description || '');
    setDraftSettings(null);
    jsonApplied.current = false;
    setDraftPanels(null);
    setPanelModalOpen(false);
    setEditingPanel(null);
    // The exit a leave prompt was holding is off: the author is looking at a different dashboard now.
    setPendingExit(null);
    snackbar.info('Loaded the latest version of this dashboard.');
  };

  const openNewPanel = () => {
    setEditingPanel(blankPanel(panels));
    setPanelModalOpen(true);
  };

  const openLibraryPanel = (panel: Panel) => {
    setLibraryOpen(false);
    setEditingPanel(panel);
    setPanelModalOpen(true);
  };

  /** Resolves true once the panel is on the dashboard — buffered in edit mode, written otherwise. */
  const savePanel = async (panel: Panel): Promise<boolean> => {
    const isNew = !panels.some((p) => p.id === panel.id);
    const next = isNew ? [...panels, panel] : panels.map((p) => (p.id === panel.id ? panel : p));

    // In edit mode this joins the buffered layout instead of being written on
    // its own — otherwise Discard would revert where a panel sits but keep the
    // content change made in the same sitting, which is a confusing half-undo.
    if (editing) {
      setDraftPanels(next);
      setPanelModalOpen(false);
      setEditingPanel(null);
      return true;
    }

    if (!(await persist({ panels: next }))) return false;
    snackbar.success(isNew ? 'Panel added' : 'Panel updated');
    setPanelModalOpen(false);
    setEditingPanel(null);
    return true;
  };

  /* ---------------------------------------------------------------------- *
   * Edit mode
   * ---------------------------------------------------------------------- */

  const enterEdit = () => {
    setTitleDraft(dashboard.title);
    setDescriptionDraft(dashboard.description || '');
    setDraftSettings(null);
    jsonApplied.current = false;
    setDraftPanels(savedPanels.slice());
  };

  /** What the JSON editor starts from: the draft, exactly as Save would send it. */
  const jsonDraft = useMemo<EditableDashboard>(
    () => ({
      title: titleDraft,
      description: descriptionDraft,
      definition: { ...EMPTY_DEFINITION, ...(dashboard.definition || {}), ...(draftSettings ?? {}), panels },
    }),
    [titleDraft, descriptionDraft, dashboard.definition, draftSettings, panels]
  );

  /** The JSON editor's result replaces the draft; the canvas redraws from it and Save stores it. */
  const applyJson = (next: EditableDashboard) => {
    setTitleDraft(next.title);
    setDescriptionDraft(next.description);
    setDraftPanels(next.definition.panels);
    setDraftSettings({ variables: next.definition.variables, time_from: next.definition.time_from, refresh: next.definition.refresh });
    jsonApplied.current = true;
    setJsonReopen(null);
    setJsonOpen(false);
    snackbar.success('Applied to the draft. Save to keep it.');
  };

  /**
   * Carries out an exit, throwing the edits away. Only ever reached once the
   * author has been asked, or when there was nothing to ask about.
   */
  const discardAndLeave = (exit: Exit) => {
    setPendingExit(null);
    // A never-saved dashboard has nothing to fall back to — leaving edit mode
    // means leaving the screen.
    if (exit.to === 'route' || exit.to === 'back' || isNew) {
      allowNavigation.current = true;
      // A hash change leaves the draft mounted unless the hash names another
      // screen, so the draft is dropped here as Back would drop it.
      if (exit.to === 'route' && exit.hashOnly) onBack?.();
      if (exit.to === 'route') router.push(exit.url);
      else onBack?.();
      return;
    }
    setTitleDraft(dashboard.title);
    setDescriptionDraft(dashboard.description || '');
    setDraftSettings(null);
    jsonApplied.current = false;
    setDraftPanels(null);
  };

  const saveLayout = async (): Promise<boolean> => {
    if (!draftPanels) return false;
    const title = titleDraft.trim();
    // The server rejects an untitled dashboard, and a create started from the
    // blank New dashboard path arrives with nothing in the field.
    if (!title) {
      snackbar.error('Give the dashboard a title.');
      return false;
    }
    // Nothing changed — leaving quietly beats a request and a "saved" toast.
    if (!dirty) {
      setDraftPanels(null);
      return true;
    }
    if (!(await persist({ title, description: descriptionDraft.trim(), panels: draftPanels, settings: draftSettings ?? undefined }))) {
      // Refused after a JSON apply: back to the JSON, where the fix is, rather
      // than a toast about panel 7 over a grid of them.
      // It reopens on the draft as it is now — the applied JSON plus anything
      // edited on the canvas since — never on a stale copy of what was applied,
      // which applied again would undo those edits. A conflict is not about the
      // JSON, so it carries no error and the editor stays shut.
      if (jsonApplied.current && lastSaveError.current) {
        setJsonReopen({ error: lastSaveError.current });
        setJsonOpen(true);
      }
      return false;
    }
    setDraftSettings(null);
    jsonApplied.current = false;
    snackbar.success(isNew ? 'Dashboard created' : 'Dashboard saved');
    // On a create the host swaps this screen for the saved dashboard; dropping
    // the draft here is what returns it to read-only in both cases.
    setDraftPanels(null);
    return true;
  };

  /**
   * Carries out an exit, writing the edits first. A failed save keeps the author
   * where they are — `saveLayout` has already said why.
   */
  const saveAndLeave = async (exit: Exit) => {
    if (!(await saveLayout())) return;
    setPendingExit(null);
    if (exit.to === 'route' || exit.to === 'back') {
      allowNavigation.current = true;
      if (exit.to === 'route') router.push(exit.url);
      else onBack?.();
    }
    // 'edit' needs nothing further: the save already left edit mode.
  };

  /** Leaves edit mode, asking first if there is anything to lose. */
  const requestExit = () => {
    if (unsavedWork) {
      setPendingExit({ to: 'edit' });
      return;
    }
    discardAndLeave({ to: 'edit' });
  };

  /** Leaves the screen, asking first if there is anything to lose. */
  const requestBack = () => {
    if (unsavedWork) {
      setPendingExit({ to: 'back' });
      return;
    }
    onBack?.();
  };

  // A pass granted to a save that turned out not to navigate must not carry
  // into the next edit, which nobody has been asked about yet.
  useEffect(() => {
    if (unsavedWork) allowNavigation.current = false;
  }, [unsavedWork]);

  /*
   * Nothing in edit mode is written until Save, so every way off this screen has
   * to ask first — a click on the nav, the browser's own Back, a reload. The
   * toolbar's Back and Discard route through requestBack / requestExit above;
   * this covers the exits that go around them.
   */
  useEffect(() => {
    if (!unsavedWork) return undefined;

    // A never-saved draft sits at /dashboards with no ?dashboard=, so the nav's
    // /dashboards#groups is only a hash change: Next emits hashChangeStart, not
    // routeChangeStart, and the page swaps this screen out all the same.
    const holdNavigation = (hashOnly: boolean) => (url: string) => {
      if (allowNavigation.current) {
        allowNavigation.current = false;
        return;
      }
      // A popstate has already rewritten the address bar. Put it back, so the
      // URL still names the dashboard the author is being held on.
      const here = router.asPath;
      if (`${window.location.pathname}${window.location.search}${window.location.hash}` !== here) {
        window.history.pushState(null, '', here);
      }
      setPendingExit({ to: 'route', url, hashOnly });
      // Next's own way of cancelling a transition from routeChangeStart: emit
      // the error event the router listens for, then unwind out of the handler.
      // A hash change has no such event; throwing before Next writes the new
      // hash is what stops it.
      if (!hashOnly) router.events.emit('routeChangeError');
      throw 'Route change aborted — the dashboard has unsaved changes. This is not an error.';
    };
    const handleRouteChangeStart = holdNavigation(false);
    const handleHashChangeStart = holdNavigation(true);

    // The tab closing or reloading is the browser's to warn about; it renders
    // its own dialog and ignores any wording we pass.
    const handleBeforeUnload = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      // eslint-disable-next-line deprecation/deprecation -- returnValue is deprecated but still required for cross-browser beforeunload support
      event.returnValue = '';
      return '';
    };

    router.events.on('routeChangeStart', handleRouteChangeStart);
    router.events.on('hashChangeStart', handleHashChangeStart);
    window.addEventListener('beforeunload', handleBeforeUnload);
    return () => {
      router.events.off('routeChangeStart', handleRouteChangeStart);
      router.events.off('hashChangeStart', handleHashChangeStart);
      window.removeEventListener('beforeunload', handleBeforeUnload);
    };
  }, [unsavedWork, router]);

  /*
   * Deleting asks first, even though the change is buffered and Discard would
   * undo it: Discard is all-or-nothing, so recovering one panel deleted by
   * mistake means throwing away every other change made in the same sitting.
   */
  const confirmDeletePanel = () => {
    setDraftPanels((prev) => (prev ? prev.filter((p) => p.id !== pendingDelete?.id) : prev));
    setPendingDelete(null);
  };

  /**
   * Commits one resize step. Called only when the drag crosses into a new legal
   * width, not on every mouse move.
   */
  const handleResize = useCallback((panelId: number, width: number) => {
    setDraftPanels((prev) => (prev ? prev.map((p) => (p.id === panelId ? { ...p, grid_pos: { ...p.grid_pos, w: width } } : p)) : prev));
  }, []);

  const { resizingId, startResize } = usePanelResize({ gridRef, gap: GRID_GAP, onResize: handleResize });

  /*
   * Pointer needs a few px of travel before it counts as a drag, or clicking the handle to focus it would
   * fling the panel.
   */
  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 4 } }),
    useSensor(KeyboardSensor, { coordinateGetter: sortableKeyboardCoordinates })
  );

  const handleDragStart = (event: DragStartEvent) => setActiveId(Number(event.active.id));

  const handleDragEnd = (event: DragEndEvent) => {
    setActiveId(null);
    const { active, over } = event;
    if (!over || active.id === over.id || !draftPanels) return;
    const from = draftPanels.findIndex((p) => p.id === active.id);
    const to = draftPanels.findIndex((p) => p.id === over.id);
    // A panel deleted mid-drag leaves dnd-kit holding an id that no longer
    // resolves; moving to index -1 would drop it off the front of the array.
    if (from === -1 || to === -1) return;
    // Array order IS the layout order — there are no coordinates to rewrite.
    setDraftPanels(arrayMove(draftPanels, from, to));
  };

  const activePanel = activeId === null ? null : panels.find((p) => p.id === activeId) || null;

  /*
   * Stable across renders: every grid cell is memoised on its props, and a fresh
   * closure per panel per render would re-render every chart on the page each
   * time the editor opened or the toolbar took a keystroke.
   */
  const openPanelEditor = useCallback((panel: Panel) => {
    setEditingPanel(panel);
    setPanelModalOpen(true);
  }, []);
  const requestDelete = useCallback((panel: Panel) => setPendingDelete(panel), []);
  // The drag starts from the width the panel currently has, so the snap points
  // are measured from where the user grabbed it.
  const resizeFrom = useCallback((panel: Panel, event: React.MouseEvent) => startResize(panel.id, panelSpan(panel), event), [startResize]);

  /*
   * The panel grid, in both modes — the same elements under the same context,
   * so pressing Edit changes what a panel can do without remounting it, and a
   * panel that is not remounted does not run its query again.
   */
  /*
   * The filter offers only the accounts some panel on this dashboard actually
   * queries — the union of the panels' scopes, resolved against what the viewer
   * can see — rather than every account the viewer has, most of which no panel
   * here would answer for. Hidden when there is only one: nothing to narrow.
   */
  const accountFilterOptions = useMemo(() => {
    const seen = new Set<string>();
    const options: { label: string; value: string; group: string }[] = [];
    for (const panel of panels) {
      for (const a of resolvePanelAccounts(panel, accounts)) {
        if (seen.has(a.value)) continue;
        seen.add(a.value);
        options.push({ label: a.label, value: a.value, group: a.cloud_provider || 'Other' });
      }
    }
    return options;
  }, [panels, accounts]);

  const grid = (
    <Box ref={gridRef} sx={{ display: 'grid', gridTemplateColumns: 'repeat(12, 1fr)', gap: `${GRID_GAP}px`, background: ds.background[300] }}>
      {panels.map((panel) => (
        <SortablePanel
          key={panel.id}
          panel={panel}
          accounts={accounts}
          dashboardAccountIds={accountFilter}
          onClearDashboardFilter={clearAccountFilter}
          variables={variables}
          startTime={range.startDate}
          endTime={range.endDate}
          refreshToken={refreshToken}
          editing={editing}
          forceLoad={capturing}
          resizing={resizingId === panel.id}
          highlighted={highlightedId === panel.id}
          onResizeStart={resizeFrom}
          onEdit={canEdit ? openPanelEditor : undefined}
          onDelete={requestDelete}
        />
      ))}
    </Box>
  );

  /**
   * The dropdowns get a row of their own, inside the sticky bar: what narrows the panels stays on screen
   * while they scroll, and however many there are, the title and the actions keep their space. No row
   * without variables, so a dashboard that has none looks as it did.
   */
  const variableRow = declaredVariables.length > 0 && (
    <Stack
      direction='row'
      flexWrap='wrap'
      alignItems='center'
      gap={ds.space[2]}
      data-testid='dashboard-variables-row'
      {...{ [EXPORT_HIDE_ATTR]: 'true' }}
    >
      {declaredVariables.map((v) => {
        const options = (dashboardVariables.options[v.name] || []).map((o) => ({ value: o, label: o }));
        const picked = dashboardVariables.selected[v.name] || [];
        const dropdown = v.multi ? (
          <FilterDropdown
            id={`dashboard-variable-${v.name}`}
            label={v.label || v.name}
            size='sm'
            multiple
            freeSolo={isNudgebeeVariable(v)}
            isOptionsLoading={Boolean(dashboardVariables.loading[v.name])}
            limitTag={2}
            value={picked}
            options={options}
            onSelect={(_e: unknown, next: (string | { value: string })[]) =>
              dashboardVariables.select(
                v.name,
                (next || []).map((o) => (typeof o === 'string' ? o : o.value))
              )
            }
          />
        ) : (
          <FilterDropdown
            id={`dashboard-variable-${v.name}`}
            label={v.label || v.name}
            size='sm'
            // A row table's list is read from its newest rows, so a value it left out can still be typed.
            freeSolo={isNudgebeeVariable(v)}
            isOptionsLoading={Boolean(dashboardVariables.loading[v.name])}
            value={picked[0] || ''}
            options={options}
            onSelect={(e: { target?: { value?: string } }) => {
              const value = e?.target?.value;
              dashboardVariables.select(v.name, value ? [value] : []);
            }}
          />
        );
        return (
          <Tooltip key={v.name} title={dashboardVariables.errors[v.name] || variableReach(panels, v.name)}>
            <span data-testid={`dashboard-variable-control-${v.name}`}>{dropdown}</span>
          </Tooltip>
        );
      })}
      {Object.values(dashboardVariables.selected).some((picked) => picked.length > 0) && (
        <Button
          tone='ghost'
          size='sm'
          onClick={dashboardVariables.clear}
          id='dashboard-variables-clear-btn'
          data-testid='dashboard-variables-clear-btn'
        >
          Clear
        </Button>
      )}
    </Stack>
  );

  /**
   * One button, two ways to fill it — a blank panel and the library are the same act with a different
   * starting point, and side by side they read as competing choices.
   *
   * Rendered in the toolbar, or inside the empty state instead while the dashboard has nothing on it:
   * an empty dashboard already puts an Add panel in front of you, and a second one in the bar reads as
   * a different action.
   */
  const addPanelMenu = (options: { align: 'start' | 'end'; tone: 'primary' | 'secondary'; size: 'sm' | 'md' }) => (
    <DropdownMenu
      align={options.align}
      trigger={
        <Button
          tone={options.tone}
          size={options.size}
          icon={<KeyboardArrowDownIcon sx={{ fontSize: 18 }} />}
          iconPlacement='end'
          disabled={saving}
          id='dashboard-add-panel-btn'
          data-testid='dashboard-add-panel-btn'
        >
          Add panel
        </Button>
      }
      // Library first: picking a ready-made widget is the commoner answer
      // than authoring a query from nothing, so it leads.
      items={[
        {
          id: 'add-from-library',
          label: 'From library',
          icon: <LibraryBooksOutlinedIcon sx={{ fontSize: 17 }} />,
          onSelect: () => setLibraryOpen(true),
        },
        { id: 'add-blank-panel', label: 'Blank panel', icon: <AddOutlinedIcon sx={{ fontSize: 17 }} />, onSelect: openNewPanel },
      ]}
    />
  );

  /*
   * Refresh and its interval, as one control. It appears in edit mode too: the
   * interval is a saved property of the dashboard, so an author sets it where
   * they set everything else, and the value on screen is the one Save writes.
   */
  const refreshPicker = (
    <RefreshIntervalButton
      value={refreshValue}
      options={refreshOptions(draftSettings ? draftSettings.refresh : dashboard.definition?.refresh)}
      onChange={pickRefresh}
      onRefreshNow={refreshAll}
      // Only Auto has a number the chosen value does not already state.
      resolved={refreshValue === REFRESH_AUTO && refreshMs ? formatRefreshMs(refreshMs) : undefined}
      intervalTooltip={refreshTooltip}
    />
  );

  /*
   * Accounts, then time range, then the actions: the two that change what you are looking at come first,
   * and what adds to the page goes last. None of the reading controls appear in edit mode.
   */
  const actions = (
    <Stack direction='row' gap={1} alignItems='center'>
      {!editing && (
        <>
          {/* A menu, not a filter: picking a panel moves the page to it and leaves every panel showing. */}
          {panels.length > 1 && (
            <DropdownMenu
              align='end'
              searchable
              searchPlaceholder='Search panels…'
              minWidth={280}
              trigger={
                <Button tone='secondary' icon={<SearchIcon sx={{ fontSize: 16 }} />} id='dashboard-jump-btn' data-testid='dashboard-jump-btn'>
                  Jump to panel
                </Button>
              }
              items={panels.map((p) => ({
                id: `jump-to-panel-${p.id}`,
                label: p.title || 'Untitled panel',
                searchText: `${p.title || ''} ${p.description || ''}`,
                onSelect: () => jumpToPanel(p.id),
              }))}
            />
          )}
          {accountFilterOptions.length > 1 && (
            <FilterDropdown
              id='dashboard-account-filter'
              label='Accounts'
              size='sm'
              multiple
              grouped
              limitTag={2}
              value={accountFilter}
              options={accountFilterOptions}
              searchPlaceholder='Search accounts…'
              // Multi-select hands back what was already picked as it was given — ids here — plus the
              // option just ticked; an empty list is the filter cleared.
              onSelect={(_e: unknown, next: (string | { value: string })[]) =>
                setAccountFilter((next || []).map((o) => (typeof o === 'string' ? o : o.value)))
              }
            />
          )}
          <CustomDateTimeRangePicker
            onChange={(ranges: any) =>
              setRange({
                startDate: ranges.selection.startTime,
                endDate: ranges.selection.endTime,
                shortcutClickTime: ranges.selection.shortcutClickTime || 0,
              })
            }
            passedSelectedDateTime={{ startTime: range.startDate, endTime: range.endDate, shortcutClickTime: range.shortcutClickTime }}
          />
          {refreshPicker}
          {/* Loads every panel first, including the ones below the fold, so the
              image is the whole dashboard rather than the part scrolled past. */}
          <Tooltip title='Export the whole dashboard as a PNG' placement='left' disableFlip>
            <Button
              tone='secondary'
              composition='icon-only'
              aria-label='Export dashboard as image'
              icon={<SafeIcon src={downloadIcon} alt='export' width={16} height={16} />}
              onClick={exportPng}
              loading={exporting}
              disabled={exporting || panels.length === 0}
              id='dashboard-export-png-btn'
              data-testid='dashboard-export-png-btn'
            />
          </Tooltip>
        </>
      )}
      {/* Adding a panel is an edit, so both entry points live inside edit mode
          with the rest of them. Outside it the bar carries one button. */}
      {canEdit && !editing && (
        <Button
          onClick={enterEdit}
          icon={<SafeIcon src={writeIconLight} alt='edit' width={16} height={16} />}
          id='dashboard-edit-btn'
          data-testid='dashboard-edit-btn'
        >
          Edit
        </Button>
      )}
      {canEdit && editing && (
        <>
          {refreshPicker}
          {panels.length > 0 && addPanelMenu({ align: 'end', tone: 'secondary', size: 'md' })}
          <Button
            tone='secondary'
            onClick={() => setJsonOpen(true)}
            disabled={saving}
            icon={<DataObjectOutlinedIcon sx={{ fontSize: 18 }} />}
            id='dashboard-edit-json-btn'
            data-testid='dashboard-edit-json-btn'
          >
            Edit JSON
          </Button>
          <Button tone='secondary' onClick={() => setVariablesOpen(true)} id='dashboard-variables-btn' data-testid='dashboard-variables-btn'>
            Variables
          </Button>
          <Button tone='secondary' onClick={requestExit} disabled={saving} id='dashboard-discard-btn' data-testid='dashboard-discard-btn'>
            Discard
          </Button>
          <Button onClick={() => void saveLayout()} loading={saving} disabled={saving} id='dashboard-save-btn' data-testid='dashboard-save-btn'>
            Save
          </Button>
        </>
      )}
    </Stack>
  );

  return (
    <Box>
      {/*
       * The dashboard's own bar, pinned under the app header.
       *
       * It carries what the whole page is scoped by — which dashboard, over
       * what window — so it has to stay reachable through a dashboard that is
       * several screens tall. Parked against the header rather than floating
       * below it so the two read as one piece of chrome.
       */}
      <Box
        ref={toolbarRef}
        id='dashboard-toolbar'
        sx={{
          position: 'sticky',
          top: APP_HEADER_HEIGHT,
          // Over the panels scrolling beneath.
          zIndex: 3,
          /*
           * Out of the page gutters and back in as padding, so the bar spans the full content column and
           * meets the header with no seam: the 24px top gutter comes from pages/dashboards, the 40px sides
           * from the page layout (components/common/layout/index.jsx).
           */
          mt: ds.space.mul(5, -1),
          mx: ds.space.mul(1, -10),
          px: ds.space.mul(1, 10),
          py: ds.space[2],
          mb: ds.space[4],
          display: 'flex',
          flexDirection: 'column',
          gap: ds.space[2],
          backgroundColor: ds.background[100],
          borderBottom: `1px solid ${ds.gray[200]}`,
        }}
      >
        <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
          {onBack && <BackButton id='dashboard-back-btn' onClick={requestBack} />}
          {editing ? (
            /* The name and description are plain fields here rather than a
             separate rename control: edit mode is already a buffered session
             with its own Save, so a second commit step inside it would be a
             save button in front of a save button. */
            <Stack direction='row' alignItems='center' gap={1} sx={{ minWidth: 0 }}>
              <Box sx={{ width: 240 }}>
                <Input
                  value={titleDraft}
                  onChange={setTitleDraft}
                  disabled={saving}
                  placeholder='Dashboard name'
                  required
                  id='dashboard-title-input'
                  data-testid='dashboard-title-input'
                />
              </Box>
              <Box sx={{ width: 320 }}>
                <Input
                  value={descriptionDraft}
                  onChange={setDescriptionDraft}
                  disabled={saving}
                  placeholder='Description (optional)'
                  id='dashboard-description-input'
                  data-testid='dashboard-description-input'
                />
              </Box>
            </Stack>
          ) : (
            <Stack direction='row' alignItems='center' gap={0.5} sx={{ minWidth: 0 }}>
              <Box sx={{ minWidth: 0 }}>
                <Typography sx={{ fontFamily: 'var(--ds-font-display)', fontSize: 18, fontWeight: 650, color: ds.gray[700] }}>
                  {dashboard.title}
                </Typography>
              </Box>
              {/* The description is a tooltip, not a subtitle: it is read once
                when you arrive and then costs a line of the sticky bar on every
                screen after that. Same treatment a panel's description gets. */}
              {dashboard.description && (
                <Tooltip title={dashboard.description}>
                  <Box
                    component='span'
                    sx={{ display: 'inline-flex', alignItems: 'center', color: ds.gray[400], cursor: 'help' }}
                    data-testid='dashboard-description'
                  >
                    <InfoOutlinedIcon sx={{ fontSize: 15 }} />
                  </Box>
                </Tooltip>
              )}
            </Stack>
          )}
          {dashboard.is_builtin && (
            <Chip size='2xs' tone='subtle'>
              Built-in
            </Chip>
          )}
          {!!dashboard.restricted_accounts?.length && (
            <Tooltip title="Some panels use an account you can't access. You can still view what loaded; editing is blocked until you have access to every account it uses.">
              <Box component='span' sx={{ display: 'inline-flex' }}>
                <Label tone='warning' size='sm' text='Restricted' data-testid='dashboard-restricted' />
              </Box>
            </Tooltip>
          )}
          <Box sx={{ flex: 1, minWidth: 0 }} />
          {actions}
        </Box>
        {variableRow}
      </Box>

      {/* No card around the panels: each panel is already a bordered surface,
          and a second one behind them only added a white plate between the
          panels and the page. They sit straight on the page background now. */}
      <Box data-testid='dashboard-view' sx={{ pb: ds.space[5] }}>
        {panels.length === 0 ? (
          <EmptyState
            surface
            size='section'
            illustration='first-time'
            title='No panels yet'
            description='Each panel runs one query against the accounts you scope it to.'
          >
            {/* The menu rather than EmptyState's own `action`: the first panel is the
                one most likely to come from the library, and a plain button offers
                only the blank one. Matches the action slot's own top margin. */}
            {canEdit && <Box sx={{ mt: ds.space[2] }}>{addPanelMenu({ align: 'start', tone: 'primary', size: 'sm' })}</Box>}
          </EmptyState>
        ) : (
          <DndContext
            sensors={sensors}
            // Panels differ in width, so the pointer is regularly inside more than one droppable.
            collisionDetection={closestCenter}
            onDragStart={handleDragStart}
            onDragEnd={handleDragEnd}
            onDragCancel={() => setActiveId(null)}
          >
            <SortableContext items={panels.map((p) => p.id)} strategy={rectSortingStrategy}>
              {grid}
            </SortableContext>
            {/* What follows the cursor. Deliberately NOT the real panel:
                mounting a second DashboardPanel would run its query again for
                the length of the drag. */}
            <DragOverlay>
              {activePanel && (
                <Box
                  sx={{
                    display: 'flex',
                    alignItems: 'center',
                    gap: ds.space[2],
                    px: ds.space[3],
                    py: ds.space[2],
                    borderRadius: ds.radius.lg,
                    border: `1px solid ${ds.blue[500]}`,
                    background: ds.background[100],
                    boxShadow: 'var(--ds-overlay-shadow)',
                    cursor: 'grabbing',
                  }}
                >
                  <DragIndicatorIcon sx={{ fontSize: 16, color: ds.gray[400] }} />
                  <Typography sx={{ fontSize: 13, fontWeight: 620, color: ds.gray[700] }}>{activePanel.title || 'Untitled panel'}</Typography>
                  <Chip size='2xs' tone='subtle'>{`${panelSpan(activePanel)}/12`}</Chip>
                </Box>
              )}
            </DragOverlay>
          </DndContext>
        )}
      </Box>

      <DashboardVariablesModal
        open={variablesOpen}
        variables={declaredVariables}
        panels={panels}
        onClose={() => setVariablesOpen(false)}
        onApply={(next) => {
          setDraftSettings({
            time_from: draftSettings ? draftSettings.time_from : dashboard.definition?.time_from,
            refresh: draftSettings ? draftSettings.refresh : dashboard.definition?.refresh,
            variables: next,
          });
          setVariablesOpen(false);
        }}
      />
      <EditDashboardJsonModal
        open={jsonOpen}
        current={jsonDraft}
        accountOptions={accounts}
        reopen={jsonReopen}
        onClose={() => {
          setJsonOpen(false);
          setJsonReopen(null);
        }}
        onApply={applyJson}
      />
      <PanelLibraryModal
        open={libraryOpen}
        existingPanels={panels}
        accountOptions={accounts}
        // Same window and variables the dashboard is showing, so a widget
        // previews as the panel it is about to become.
        variables={variables}
        startTime={range.startDate}
        endTime={range.endDate}
        onClose={() => setLibraryOpen(false)}
        onConfigure={openLibraryPanel}
      />

      <PanelEditorModal
        open={panelModalOpen}
        panel={editingPanel}
        isEdit={editingPanel ? panels.some((p) => p.id === editingPanel.id) : false}
        accountOptions={accounts}
        // The preview runs against the same window and variables the panels beside it do, so it is not
        // answering a different question from the dashboard the author is looking at.
        variables={variables}
        startTime={range.startDate}
        endTime={range.endDate}
        onClose={() => {
          setPanelModalOpen(false);
          setEditingPanel(null);
        }}
        onSave={savePanel}
      />

      {/* Only reached with unsaved changes — leaving a clean edit session just
          leaves. Nothing here is recoverable afterwards, so it asks, and offers
          the save the author most likely meant rather than only the loss. */}
      <Modal
        open={Boolean(pendingExit)}
        handleClose={() => setPendingExit(null)}
        title='Unsaved changes'
        actionButtons={
          <Stack direction='row' gap={1} justifyContent='flex-end' sx={{ width: '100%' }}>
            <Button
              tone='ghost'
              size='md'
              onClick={() => setPendingExit(null)}
              disabled={saving}
              id='dashboard-exit-cancel-btn'
              data-testid='dashboard-exit-cancel-btn'
            >
              Cancel
            </Button>
            <Button
              tone='secondary'
              size='md'
              onClick={() => pendingExit && discardAndLeave(pendingExit)}
              disabled={saving}
              id='dashboard-exit-discard-btn'
              data-testid='dashboard-exit-discard-btn'
            >
              Discard
            </Button>
            <Button
              tone='primary'
              size='md'
              onClick={() => pendingExit && void saveAndLeave(pendingExit)}
              loading={saving}
              disabled={saving}
              id='dashboard-exit-save-btn'
              data-testid='dashboard-exit-save-btn'
            >
              Save
            </Button>
          </Stack>
        }
      >
        <Typography variant='body2'>
          {isNew ? 'This dashboard has not been saved yet.' : `Your changes to ${dashboard.title} have not been saved.`} Discard them and they are
          gone — this cannot be undone.
        </Typography>
      </Modal>

      {/* A save refused because someone else saved first. Reload is the safe
          answer; Overwrite throws the other person's changes away, so it is the
          one that reads as dangerous. Closing keeps the edits, unsaved. */}
      <Modal
        open={conflictOpen}
        handleClose={() => answerConflict.current?.('cancel')}
        title='Someone else saved this dashboard'
        actionButtons={
          <Stack direction='row' gap={ds.space[2]} justifyContent='flex-end' sx={{ width: '100%' }}>
            <Button
              tone='ghost'
              size='md'
              onClick={() => answerConflict.current?.('cancel')}
              id='dashboard-conflict-cancel-btn'
              data-testid='dashboard-conflict-cancel-btn'
            >
              Cancel
            </Button>
            <Button
              tone='danger'
              size='md'
              onClick={() => answerConflict.current?.('overwrite')}
              id='dashboard-conflict-overwrite-btn'
              data-testid='dashboard-conflict-overwrite-btn'
            >
              Overwrite
            </Button>
            <Button
              tone='primary'
              size='md'
              onClick={() => answerConflict.current?.('reload')}
              id='dashboard-conflict-reload-btn'
              data-testid='dashboard-conflict-reload-btn'
            >
              Reload
            </Button>
          </Stack>
        }
      >
        <Typography variant='body2' component='div' data-testid='dashboard-conflict-message'>
          {conflict?.updated_by_name || 'Another user'} saved {conflict?.title || 'this dashboard'}
          {conflict?.updated_at ? (
            <>
              {' '}
              <Datetime value={conflict.updated_at} />
            </>
          ) : null}{' '}
          after you opened it. Reload to see their version and drop your unsaved changes, or overwrite to replace their changes with yours.
        </Typography>
      </Modal>

      <Modal
        open={Boolean(pendingDelete)}
        handleClose={() => setPendingDelete(null)}
        title='Delete panel?'
        confirmText='Delete'
        confirmTone='danger'
        onConfirm={confirmDeletePanel}
      >
        <Typography variant='body2'>
          {pendingDelete?.title || 'This panel'} will be removed from the dashboard. It is not gone until you save.
        </Typography>
      </Modal>
    </Box>
  );
};

export default DashboardView;
