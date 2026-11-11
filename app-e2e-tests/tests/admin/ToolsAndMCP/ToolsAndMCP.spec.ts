
import { test, expect } from "@playwright/test";
import {
  BADGE_SYSTEM_WORD,
  BADGE_USER_CREATED,
  CREATED_BY_SYSTEM,
  CREATED_BY_USER,
  FILTER_SETTLE_MS,
  HEADER_ACCOUNT,
  HEADER_ACTIONS,
  HEADER_DESCRIPTION,
  HEADER_NAME,
  HEADER_NB_TOOL_TYPE,
  HEADER_STATUS,
  MCP_BANNER_ACTION,
  MCP_BANNER_TEXT,
  MCP_HEADER_CONNECTION,
  MCP_HEADER_CREATED_BY,
  MCP_STATUS_DISABLED,
  MCP_STATUS_ENABLED,
  MCP_REFETCH_TIMEOUT_MS,
  SPEC_TIMEOUT_MS,
} from "./toolsAndMcpConstants";
import {
  firstAccountLabel,
  firstSearchableToolWord,
  openToolsAndMcp,
  searchTools,
  visibleMcpStatuses,
  visibleToolNameCells,
  visibleToolStatuses,
} from "./toolsAndMcpHelper";

// Admin -> AI & Tools -> Tools & MCP
// (app/src/components/llm/admin/ToolsAndMCPAdminTab.jsx, which mounts ListTools
// for the Tools sub-view and MCPConfigList for the read-only MCP Servers one).
//
// The tab opens tenant-wide: ToolsAndMCPAdminTab starts with accountId '', which
// puts ListTools in its isTenantWide branch — an Account column instead of
// NB Tool Type. Picking an account in the header filter is what swaps the
// mount, so several cases below turn on that difference.
//
// This runs against a shared tenant, and every case only reads.

test.describe("Admin AI & Tools - Tools & MCP", () => {
  test(
    "Tools & MCP sanity - deep-link to Admin AI & Tools Tools & MCP, verify the Tools toggle is selected and the tenant-wide listing renders Name, Description, Status and Account columns with Actions",
    { tag: ["@dev", "@test", "@sanity", "@functional", "@oss"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openToolsAndMcp(page);

      // The hash carries both levels, so landing on the right sub-tab is itself
      // part of what this asserts — a broken child fragment silently falls back
      // to the first sub-tab (Agents), which renders none of the below.
      await expect(locators.aiToolsTab).toHaveAttribute("data-tab-selected", "true", { timeout: 30000 });
      await expect(locators.toolsMcpTab).toHaveAttribute("aria-selected", "true", { timeout: 30000 });
      await expect(locators.mcpToggle).toHaveAttribute("aria-checked", "false", { timeout: 30000 });

      await expect(locators.toolsHeader(HEADER_NAME)).toBeVisible({ timeout: 60000 });
      await expect(locators.toolsHeader(HEADER_DESCRIPTION)).toBeVisible();
      await expect(locators.toolsHeader(HEADER_STATUS)).toBeVisible();
      // The Account column exists only in the tenant-wide read, and the two
      // per-account columns exist only outside it — so this pair is what pins
      // which branch of ListTools actually mounted.
      await expect(locators.toolsHeader(HEADER_ACCOUNT)).toBeVisible();
      await expect(locators.toolsHeader(HEADER_NB_TOOL_TYPE)).toHaveCount(0);
      // Tenant-wide rows keep Edit / Delete (run against the row's own account), so Actions stays.
      await expect(locators.toolsHeader(HEADER_ACTIONS)).toBeVisible();
    }
  );

  test(
    "Tools & MCP sanity - switch the toggle to MCP Servers and back to Tools, verify the read-only banner and MCP columns replace the tools listing and the tools search box comes back",
    { tag: ["@dev", "@test", "@sanity", "@functional", "@oss"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openToolsAndMcp(page);

      await locators.showMcpServers();
      // ToolsAndMCPAdminTab renders one branch or the other, never both, so the
      // tools search going away is what proves the body actually swapped rather
      // than the toggle merely repainting. showMcpServers already asserts the
      // tools listing container is gone.
      await expect(locators.toolSearch).toHaveCount(0, { timeout: 30000 });
      await expect(locators.mcpBanner).toBeVisible({ timeout: 30000 });
      await expect(locators.mcpBanner).toContainText(MCP_BANNER_TEXT);
      await expect(locators.mcpHeader(MCP_HEADER_CONNECTION)).toBeVisible({ timeout: 60000 });
      await expect(locators.mcpHeader(MCP_HEADER_CREATED_BY)).toBeVisible();

      await locators.showTools();
      await expect(locators.toolSearch).toBeVisible({ timeout: 30000 });
      await expect(locators.toolsHeader(HEADER_ACCOUNT)).toBeVisible({ timeout: 60000 });
      // The banner belongs to the MCP branch only, so it has to be gone once the
      // Tools sub-view is back.
      await expect(locators.mcpBanner).toHaveCount(0, { timeout: 30000 });
    }
  );

  test(
    "Tools & MCP sanity - open the MCP Servers sub-view, verify the account filter is hidden and the read-only banner offers the Manage in Integrations action",
    { tag: ["@dev", "@test", "@sanity", "@functional", "@oss"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openToolsAndMcp(page);

      // The account filter narrows the Tools sub-view only, so ToolsAndMCPAdminTab
      // renders it beside the toggle on that branch and drops it on the MCP one.
      await expect(locators.accountFilter).toBeVisible({ timeout: 30000 });
      await locators.showMcpServers();
      await expect(locators.accountFilter).toHaveCount(0, { timeout: 30000 });

      await expect(locators.mcpBanner).toBeVisible({ timeout: 30000 });
      // The banner's action is the tab's one pointer to the surface that can
      // actually manage MCP servers, so its absence would leave the read-only
      // view a dead end.
      await expect(locators.mcpBanner.getByRole("button", { name: MCP_BANNER_ACTION })).toBeVisible({ timeout: 30000 });
      // MCPConfigList defaults its status filter to Enabled rather than to no
      // filter, which is what the listing's row set is scoped by on arrival.
      await expect(locators.mcpStatusFilter).toContainText(MCP_STATUS_ENABLED, { timeout: 30000 });
    }
  );

  test(
    "Tools & MCP - type a tool name word into Search Tool, verify only tools whose name contains that word are listed, then clear the box and verify the full catalogue returns",
    { tag: ["@dev", "@test", "@smoke", "@search", "@oss"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openToolsAndMcp(page);

      const beforeCount = await locators.toolsRows.count();
      expect(beforeCount, "the tenant's tool catalogue is empty, so there is nothing to search").toBeGreaterThan(0);

      // The term is taken from a row that is really there rather than invented,
      // so this asserts filtering rather than the empty state.
      const term = await firstSearchableToolWord(locators);
      expect(term, "no tool name offered a word long enough to search on").not.toBe("");

      await searchTools(locators, term);
      // The filter runs in a useEffect, which React flushes after the paint that
      // already showed the unfiltered rows — so a single read can catch the old
      // set. toPass re-reads until the committed rows agree with the term.
      await expect(async () => {
        const matched = await visibleToolNameCells(locators);
        expect(matched.length).toBeGreaterThan(0);
        // ListTools matches the search against both the stored snake_case name
        // and the title-cased form it renders, so every surviving row has to
        // carry the term in the Name cell.
        for (const cell of matched) {
          expect(cell.toLowerCase()).toContain(term.toLowerCase());
        }
      }).toPass({ timeout: FILTER_SETTLE_MS });

      await searchTools(locators, "");
      await expect(locators.toolsRows).toHaveCount(beforeCount, { timeout: FILTER_SETTLE_MS });
    }
  );

  test(
    "Tools & MCP - filter Created By to User Created, verify every listed tool carries the User Created badge, then switch to System Generated and verify none of them do",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openToolsAndMcp(page);
      await expect(locators.createdByFilter).toBeVisible({ timeout: 60000 });

      await locators.chooseFilterOption(locators.createdByFilter, CREATED_BY_USER);
      await expect(locators.toolsTableBody.or(locators.toolsEmptyState)).toBeVisible({ timeout: FILTER_SETTLE_MS });
      // Same post-paint useEffect race as the search case, so the read retries.
      await expect(async () => {
        const userRows = await visibleToolNameCells(locators);
        // A shared tenant may legitimately hold no custom tools, so an empty
        // result is accepted — what is asserted is that nothing mismatching
        // survived.
        for (const cell of userRows) {
          expect(cell).toMatch(BADGE_USER_CREATED);
        }
      }).toPass({ timeout: FILTER_SETTLE_MS });

      await locators.chooseFilterOption(locators.createdByFilter, CREATED_BY_SYSTEM);
      await expect(locators.toolsTableBody.or(locators.toolsEmptyState)).toBeVisible({ timeout: FILTER_SETTLE_MS });
      await expect(async () => {
        const systemRows = await visibleToolNameCells(locators);
        expect(systemRows.length).toBeGreaterThan(0);
        // OwnerTypeBadge builds the system label as `${brandTitle} System`, so
        // the tenant's branding word is not pinned — only the fixed half is,
        // plus the absence of the custom label that the other branch renders.
        for (const cell of systemRows) {
          expect(cell).not.toMatch(BADGE_USER_CREATED);
          expect(cell).toMatch(BADGE_SYSTEM_WORD);
        }
      }).toPass({ timeout: FILTER_SETTLE_MS });
    }
  );

  test(
    "Tools & MCP - filter Status to the first status the catalogue offers, verify every listed tool reports that status in its Status column",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openToolsAndMcp(page);
      await expect(locators.statusFilter).toBeVisible({ timeout: 60000 });

      // ListTools derives these options from the loaded rows rather than
      // hard-coding them, so the case works whatever statuses this tenant holds.
      const statuses = await locators.statusFilterOptionLabels();
      expect(statuses.length, "the Status filter offered no options, so no tool carried a status").toBeGreaterThan(0);
      const picked = statuses[0];

      await locators.chooseFilterOption(locators.statusFilter, picked);
      await expect(locators.toolsTableBody.or(locators.toolsEmptyState)).toBeVisible({ timeout: FILTER_SETTLE_MS });

      // The filter option's label is snakeToTitleCase(status) while the Status
      // column renders the raw stored value, so the two are compared case- and
      // separator-insensitively rather than as literals.
      const normalise = (value: string) => value.toLowerCase().replace(/[\s_]+/g, "");
      await expect(async () => {
        const shown = await visibleToolStatuses(locators);
        expect(shown.length).toBeGreaterThan(0);
        for (const status of shown) {
          expect(normalise(status)).toBe(normalise(picked));
        }
      }).toPass({ timeout: FILTER_SETTLE_MS });
    }
  );

  test(
    "Tools & MCP - narrow the account filter from All accounts to a single account, verify the listing swaps the Account column for NB Tool Type and Actions",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openToolsAndMcp(page);

      await expect(locators.toolsHeader(HEADER_ACCOUNT)).toBeVisible({ timeout: 60000 });
      const account = await firstAccountLabel(locators);
      expect(account, "the account filter offered no account beyond the All accounts entry").not.toBe("");

      await locators.chooseAccount(account);
      await locators.waitForToolsBody();

      // ListTools re-fetches on accountId and re-renders in its per-account
      // shape, so these three moving together is what proves the filter reached
      // the mount rather than only the trigger's own label.
      await expect(locators.toolsHeader(HEADER_NB_TOOL_TYPE)).toBeVisible({ timeout: 60000 });
      await expect(locators.toolsHeader(HEADER_ACTIONS)).toBeVisible();
      await expect(locators.toolsHeader(HEADER_ACCOUNT)).toHaveCount(0);
    }
  );

  test(
    "Tools & MCP - switch the MCP Servers status filter from Enabled to Disabled, verify every listed server reports Disabled or the listing shows its no-data state",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openToolsAndMcp(page);
      await locators.showMcpServers();

      await locators.chooseFilterOption(locators.mcpStatusFilter, MCP_STATUS_DISABLED);
      // MCPConfigList refetches rather than filtering in place, and the trigger
      // repaints before the effect that starts the fetch — so the pre-filter rows
      // are still mounted and readable for a moment. While the refetch is in
      // flight CustomTable swaps in a skeleton TableBody that carries no id, so
      // neither terminal shape resolves; retrying the whole read is what waits
      // out both windows.
      await expect(async () => {
        const rowCount = await locators.mcpRows.count();
        if (rowCount === 0) {
          // A tenant with every MCP server enabled is a legitimate state, and the
          // empty state is what the listing owes us for it — a silently blank
          // table would be the bug.
          expect(await locators.mcpEmptyState.count()).toBe(1);
          return;
        }
        const statuses = await visibleMcpStatuses(locators);
        expect(statuses.length).toBe(rowCount);
        for (const status of statuses) {
          expect(status).toMatch(new RegExp(MCP_STATUS_DISABLED, "i"));
        }
      }).toPass({ timeout: MCP_REFETCH_TIMEOUT_MS });
    }
  );
});
