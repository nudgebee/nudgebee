import { Page, Locator } from "@playwright/test";
import { OptimizeLocators } from "../OptimizeLocators";

// LLM Analyser — the Cost Analyser tab on the tenant Optimize page
// (app/src/components/llm/cost-analyser/CostAnalyser.tsx), mounted by
// app/src/pages/optimise/index.jsx as filterOptions id 'llm-analyser', fragment
// 'llm-analyser'. Its own screens are a CustomTabs strip that writes
// #llm-analyser/<screen> into the URL.
//
// Rung choices below follow the qa-automation-code-check ladder against what the
// module actually renders, measured rather than assumed:
//   CostAnalyser.tsx 0   FilterBar.tsx 0   OverviewView.tsx 0   ConversationsView.tsx 0
//   ModelsView.tsx   0   UsersView.tsx 0   ToolsView.tsx    0   AgentsView.tsx      0
// (`grep -c data-testid` over every file under components/llm/cost-analyser returns 0.)
// Rung 1 is therefore unavailable everywhere in this module — role leads wherever the
// element carries an accessible name, and the ids the module does render are the rest.

// Screens on the inner strip. `critiques` is last on the strip but is listed here in
// strip order so a caller iterating this reads the same left-to-right order a user does.
// 'cost-report' is deliberately absent: CostAnalyser.tsx renders it only for
// isTenantWideRole(), so a suite that asserted it would pass or fail on the run user's
// role rather than on the module.
export const ANALYSER_SCREENS = ["overview", "conversations", "models", "agents", "tools", "users", "critiques"] as const;

// cost-report stays out of ANALYSER_SCREENS above; it is only a valid target for specs that check the role gate themselves.
export type AnalyserScreen = (typeof ANALYSER_SCREENS)[number] | "cost-report";

// CustomTable renders `${id}` on the table, `${id}-body` on the tbody, and — through
// EmptyData — `${id}-no-data` on the empty-state heading.
const DATA_ROW = "tr:has(td:nth-child(2))";

export const CONVERSATIONS_TABLE = "conversations-table";

export class LlmAnalyserLocators extends OptimizeLocators {
  // Outer Optimize strip.
  readonly llmAnalyserTab: Locator;

  // Module root and inner strip.
  readonly root: Locator;
  readonly screenStrip: Locator;

  // Shared filter bar.
  readonly filterBar: Locator;
  readonly agentFilter: Locator;
  readonly userFilter: Locator;
  readonly resetButton: Locator;
  readonly granularityGroup: Locator;

  // Overview screen.
  readonly kpiRow: Locator;
  readonly costOverTime: Locator;
  readonly costChart: Locator;
  readonly breakdowns: Locator;
  readonly topConversationsTable: Locator;

  // Conversations screen.
  readonly conversationPresets: Locator;
  readonly conversationsRows: Locator;
  readonly conversationsEmpty: Locator;

  // Shared across screens.
  readonly errorBanner: Locator;
  readonly costReportEmpty: Locator;
  readonly costReportDisabled: Locator;
  readonly dateRange: Locator;
  readonly rangeFrom: Locator;
  readonly rangeTo: Locator;
  readonly applyRange: Locator;
  readonly pagerSummary: Locator;
  readonly nextPage: Locator;

  // Critiques screen.
  readonly critiqueRoot: Locator;
  readonly firstCritique: Locator;
  readonly critiqueConversationLink: Locator;

  // The conversation and tool-call drawers both open as a MUI modal.
  readonly dialogs: Locator;
  readonly dialog: Locator;

  constructor(page: Page) {
    super(page);

    // AnchorComponent renders every Optimize tab as `#anchor-tab-<opt.id>` and marks the
    // open one with data-tab-selected. "LLM Analyser" is not unique on the page — the
    // sidebar's Optimize flyout carries the same label — and `.or()` resolves in document
    // order, so a page-wide role fallback could return the sidebar link and navigate away.
    // The id is the highest unambiguous rung here.
    this.llmAnalyserTab = page.locator("#anchor-tab-llm-analyser");

    // A bare <Box id> with no role and no accessible name, so rungs 1-2 do not exist and a
    // text or CSS fallback would match the page body just as well. Id-only, deliberately.
    this.root = page.locator("#cost-analyser-root");

    // CustomTabs passes ariaLabel straight to MuiTabs' aria-label, and MUI gives that
    // element role="tablist" — a real accessible name, so this is rung 2 with the module
    // root as the structural fallback. Every screen tab below is scoped to this strip so
    // its own fallback cannot escape into the sidebar or a page heading.
    this.screenStrip = page.getByRole("tablist", { name: "Cost Analyser screens" }).or(this.root.locator('[role="tablist"]')).first();

    // Also a bare <Box id>, and it is the scope every filter locator below narrows to — a
    // wider fallback here would widen all of them at once, so it stays id-only.
    this.filterBar = page.locator("#cost-filter-bar");

    this.agentFilter = this.filterTrigger("cost-filter-agent", "Agent");
    this.userFilter = this.filterTrigger("cost-filter-user", "User");

    // Visible text on a ds/Button, so role leads and the id FilterBar.tsx renders backs
    // it up. Scoped to the filter bar because "Reset" also names controls on the other
    // Optimize tabs, which stay mounted behind this one.
    this.resetButton = this.filterBar.getByRole("button", { name: "Reset" }).or(page.locator("#cost-filter-reset")).first();

    // ds/ToggleGroup renders role="group" with the ariaLabel as its accessible name and
    // one role="radio" per option. No id is passed here, so role is both the primary and
    // the only rung — a structural fallback inside the bar would match the conversation
    // presets on the Conversations screen just as well.
    this.granularityGroup = this.filterBar.getByRole("group", { name: "Chart granularity" });

    // The four Overview widgets are bare <Box id> wrappers (KpiRow, CostOverTime,
    // BreakdownWidgets) and one CustomTable id — none carries a role or an accessible name,
    // and each holds only numbers this suite must not pin, so the id is the only rung.
    this.kpiRow = page.locator("#cost-kpi-row");
    this.costOverTime = page.locator("#cost-over-time");
    // The chart library draws into an svg or a canvas depending on its mode, and nothing inside carries a name.
    this.costChart = this.costOverTime.locator("svg, canvas").first();
    this.breakdowns = page.locator("#cost-breakdowns");
    this.topConversationsTable = page.locator("#top-conversations-table");

    // ds/ToggleGroup again — role="group" with the ariaLabel as its name is the only rung it
    // offers, and a structural fallback would match the granularity toggle just as well.
    this.conversationPresets = page.getByRole("group", { name: "Filter conversations" });

    // A CustomTable id. Every screen renders a table, so role="table" is ambiguous page-wide
    // and a fallback on it could return another screen's table left mounted behind this one.
    this.conversationsRows = page.locator(`#${CONVERSATIONS_TABLE}-body ${DATA_ROW}`);

    // ConversationsTable takes CustomTable's default empty branch, which ids its heading
    // through EmptyData — so this is the other legitimate body when the tenant has no
    // conversations in the window, not a missing element.
    this.conversationsEmpty = page.locator(`#${CONVERSATIONS_TABLE}-no-data`);

    // The Banner in CostAnalyser.tsx has no id or testid; its title is the only handle, and it is unique on the page.
    this.errorBanner = page.getByText("Could not load cost data");

    // Cost Report's empty state has no id or testid; accounts with zero spend are omitted, so a tenant on a free model lands here.
    this.costReportEmpty = page.locator("#cost-analyser-root").getByText("No AI cost activity");
    // Shown instead of the table when the tenant has the AI Cost Report feature off; the apostrophe may be straight or curly.
    this.costReportDisabled = page.locator("#cost-analyser-root").getByText(/AI Cost Report isn.t enabled/);

    // The picker trigger is a button whose accessible name is the full timestamp range; the short "Oct 2 - Oct 8" text is the fallback.
    this.dateRange = this.filterBar
      .getByRole("button", { name: /\d{1,2}\/\d{1,2}\/\d{4}/ })
      .or(this.filterBar.locator("button").filter({ hasText: /\w{3} \d+ - \w{3} \d+/ }))
      // Older builds (OSS) show the preset name instead of the dates once a preset is picked.
      .or(this.filterBar.locator("button").filter({ hasText: "Last Month" }))
      .first();

    // The absolute-range fields are MUI date inputs with only their label to go on; the name must be exact because "From" alone also matches a column tooltip.
    this.rangeFrom = page.getByRole("textbox", { name: "From", exact: true });
    this.rangeTo = page.getByRole("textbox", { name: "To", exact: true });
    this.applyRange = page.getByRole("button", { name: "Apply Time Range" });

    // The "1-10 of 5,145" text of the table footer. One table is mounted per screen, so the first match is the screen's own.
    this.pagerSummary = this.root.getByText(/\d+\s*[-–]\s*\d+\s*of\s*[\d,]+/).first();
    this.nextPage = this.root.getByRole("button", { name: "Go to next page" }).or(this.root.getByLabel("Go to next page")).first();

    // A bare Box id with no role or name, and CritiqueAnalyser.tsx renders no testid, so the id is the only rung.
    this.critiqueRoot = page.locator("#critique-analyser-root");

    // Browse rows are collapsed divs with no id; the "agent · date" title is the only mark, so the filter is on the dot between them.
    this.firstCritique = this.critiqueRoot.locator('[aria-expanded="false"]').filter({ hasText: "·" }).first();
    this.critiqueConversationLink = this.critiqueRoot.locator('[id^="critique-goto-conversation-"]').or(this.critiqueRoot.getByRole("button", { name: "Go to conversation" })).first();

    // MUI Modal renders role=dialog; any wider match would also catch the filter popovers, so it has no fallback.
    this.dialogs = page.getByRole("dialog");
    this.dialog = this.dialogs.first();
  }

  // An icon button inside a table row, found by the id prefix its view renders (view-run-<id>, tool-link-<name>).
  rowAction(row: Locator, idPrefix: string): Locator {
    return row.locator(`[id^="${idPrefix}"]`);
  }

  // The "Showing 1-10 of <total> results" footer of a table inside the conversation detail. Searched over every dialog because the detail nests its panels.
  detailResults(total: string): Locator {
    return this.dialogs.getByText(new RegExp(`of ${total} results`)).first();
  }

  // A radio inside the open dialog, e.g. the Errors option of the tool-call status toggle.
  dialogRadio(name: string): Locator {
    return this.toggleOption(this.dialog, name);
  }

  // The body of a page the test did not open itself, such as the chat a link opens in a new tab.
  pageBody(other: Page): Locator {
    return other.locator("body");
  }

  // Header cell of one screen's table. The id is on the <table> itself.
  tableHeader(tableId: string, name: string): Locator {
    const table = this.page.locator(`#${tableId}`);
    return table.getByRole("columnheader", { name }).or(table.locator("th", { hasText: name })).first();
  }

  // Data rows of one screen's table, without the skeleton rows shown while it loads.
  tableRows(tableId: string): Locator {
    return this.page.locator(`#${tableId}-body ${DATA_ROW}`);
  }

  // The clickable label inside a sortable column header. The <th> itself has no handler, so clicking it does nothing.
  // Matched on the start of the header text: "Cost" is also inside "Models (calls · cost)", which a substring match would pick first.
  sortHeader(tableId: string, name: string): Locator {
    // Older builds (OSS) render the clickable header as a plain element with no role, so fall back to the label text inside the th.
    const th = this.page.locator(`#${tableId} th`).filter({ hasText: new RegExp(`^${name}`) });
    return th.locator("[role=button]").or(th.getByText(new RegExp(`^${name}`))).first();
  }

  // One option of the Agents rank toggle (By cost, By latency, By errors); each is a radio with that visible label.
  rankOption(name: string): Locator {
    return this.toggleOption(this.root, name);
  }

  // The line under the Agents toolbar that names how the list is ranked, e.g. "Top 100 agent invocations by latency".
  rankCaption(rank: string): Locator {
    return this.root.getByText(new RegExp(`agent invocations by ${rank}`)).first();
  }

  // A sub-tab of the Critiques screen. Its ids repeat the outer strip's (tab-overview, tab-agents), so it is scoped to the Critiques root.
  critiqueSubTab(name: string): Locator {
    return this.critiqueRoot.getByRole("tab", { name, exact: true }).or(this.critiqueRoot.locator("[role=tab]", { hasText: name })).first();
  }

  // One tab on the inner strip. MUI Tab keeps role="tab" and aria-selected even with
  // component={Link} (CustomTabs' behavior='router' mode), so role scoped to the strip is
  // unambiguous; the id a11yProps derives from the tab value is the fallback.
  screenTab(screen: AnalyserScreen): Locator {
    return this.screenStrip
      .getByRole("tab", { name: SCREEN_LABEL[screen] })
      .or(this.page.locator(`#tab-${screen}`))
      .first();
  }

  // One option inside a ds/ToggleGroup. Each is a ButtonBase with role="radio" and the
  // option's visible label, so role is the only rung the component offers.
  //
  // exact: true is load-bearing, not tidiness. getByRole matches the accessible name as a
  // substring by default, and this group's own labels contain each other — "All" is inside
  // "Top 5 by cALLs", which resolves to two radios and fails on strict mode.
  toggleOption(group: Locator, label: string): Locator {
    return group.getByRole("radio", { name: label, exact: true });
  }

  // FilterDropdown renders its trigger as a <button> whose leading text is the label and
  // gives it `auto-complete-${toKebabCase(id)}`, so role leads and the id backs it up.
  // Scoped to the filter bar so a fallback cannot reach an identically labelled filter on
  // another Optimize tab.
  protected filterTrigger(id: string, label: string): Locator {
    return this.filterBar
      .getByRole("button", { name: new RegExp(`^${label}`) })
      .or(this.page.locator(`#auto-complete-${id}`))
      .first();
  }

  // Waits out the fetch. While `loading` is true CustomTable swaps in a skeleton tbody
  // that carries no id, so the id'd body being attached means the response has landed.
  async waitForTable(tableId: string, emptyState: Locator, timeout = 60000): Promise<void> {
    await this.page.locator(`#${tableId}-body`).or(emptyState).first().waitFor({ state: "attached", timeout });
  }
}

// Tab copy from tabOptions in CostAnalyser.tsx. Kept beside the locator that reads it so a
// renamed tab is one edit, not a hunt through the spec.
const SCREEN_LABEL: Record<AnalyserScreen, string> = {
  overview: "Overview",
  conversations: "Conversations",
  models: "Models",
  agents: "Agents",
  tools: "Tools",
  users: "Users",
  critiques: "Critiques",
  "cost-report": "Cost Report",
};
