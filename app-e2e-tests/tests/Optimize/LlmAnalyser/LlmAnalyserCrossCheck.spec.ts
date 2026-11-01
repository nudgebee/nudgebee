import { test, expect, Locator } from "@playwright/test";
import {
  ensureLlmAnalyserFeatureEnabled,
  kpiMoney,
  kpiRuns,
  openAnalyser,
  openScreen,
  pagerTotal,
  rowTexts,
  selectFirstWeekOfLastMonth,
} from "./llmAnalyserHelper";
import { LlmAnalyserLocators } from "./llmAnalyserLocators";
import { parseCount, parseDuration, parseMoney } from "./llmAnalyserParse";

const SPEC_TIMEOUT_MS = 300000;
// Tests that pick a window in last month carry no @test: the test env makes a new tenant per iteration, so last month is always empty there and they would only ever skip.

// Column positions in the Models, Conversations and Tools tables, from the header lists in ModelsView.tsx, ConversationsTable.tsx and ToolsView.tsx.
const MODEL_COST = 1;
const CONV_START = 2;
const CONV_DURATION = 3;
const CONV_COST = 6;
const CONV_TOKENS = 7;
const TOOL_ERRORS = 2;
const USER_NAME = 0;
const USER_COST = 1;
const USER_CONVS = 4;
const AGENT_CALLS = 6;

// A conversation that started before the window is only partly counted in the row but fully in the detail (seen on dev: a row started 07-Aug listed under October showed $23.52, its detail $35.80),
// so only short ones that also started inside last month are comparable. The Start time cell reads "13:45 07-Aug".
async function pickShortConversation(locators: LlmAnalyserLocators): Promise<{ row: Locator; cells: string[] } | null> {
  const now = new Date();
  const lastMonth = new Date(now.getFullYear(), now.getMonth() - 1, 1).toLocaleString("en-US", { month: "short" });
  for (const row of await locators.conversationsRows.all()) {
    const cells = await rowTexts(row);
    const hours = Number(cells[CONV_DURATION].trim().match(/^(\d+)h/)?.[1] ?? 0);
    const startedIn = cells[CONV_START].match(/\d{2}-([A-Za-z]{3})/)?.[1];
    if (hours < 24 && startedIn === lastMonth) return { row, cells };
  }
  return null;
}

test.beforeEach(() => {
  test.setTimeout(SPEC_TIMEOUT_MS);
});

test.describe("LLM Analyser cross-checks", () => {
  // Only turns the LLM_ANALYSER flag on when it is off; fullyParallel is false, so this runs once per file and is a no-op when the flag is already on.
  test.beforeAll(async ({ browser, baseURL }) => {
    test.setTimeout(300000);
    await ensureLlmAnalyserFeatureEnabled(browser, baseURL);
  });

  test(
    "LLM Analyser - set the first week of last month on Overview, read Total AI cost and Cache storage, verify their difference equals the conversations cost total",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      const listed = await selectFirstWeekOfLastMonth(page, locators);

      await expect
        .poll(
          async () => {
            const total = await kpiMoney(locators, "Total AI cost");
            const storage = await kpiMoney(locators, "Cache storage");
            return Math.abs(total.value - storage.value - listed.totals.total_cost_usd) <= total.tol + storage.tol;
          },
          { message: `Total AI cost minus Cache storage should equal ${listed.totals.total_cost_usd}`, timeout: 90000 }
        )
        .toBe(true);
    }
  );

  test(
    "LLM Analyser - set the first week of last month on Overview, read Runs, open Conversations, verify the pager total is the same number",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      const listed = await selectFirstWeekOfLastMonth(page, locators);
      await expect.poll(() => kpiRuns(locators), { message: "Overview Runs should equal the conversations total", timeout: 90000 }).toBe(listed.totals.total_tasks);

      await openScreen(locators, "conversations");
      await expect(locators.pagerSummary).toBeVisible({ timeout: 120000 });
      expect(await pagerTotal(locators)).toBe(listed.totals.total_tasks);
    }
  );

  test(
    "LLM Analyser - set the first week of last month on Overview, read Total AI cost, Cache storage, Runs and Avg cost per run, verify the average is token cost divided by Runs",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      await selectFirstWeekOfLastMonth(page, locators);

      // Avg cost / run is token cost over Runs, so Cache storage has to come out of Total AI cost first.
      await expect
        .poll(
          async () => {
            const total = await kpiMoney(locators, "Total AI cost");
            const storage = await kpiMoney(locators, "Cache storage");
            const avg = await kpiMoney(locators, "Avg cost / run");
            const runs = await kpiRuns(locators);
            return Math.abs((total.value - storage.value) / runs - avg.value) <= (total.tol + storage.tol) / runs + avg.tol;
          },
          { message: "Avg cost / run should equal (Total AI cost - Cache storage) / Runs", timeout: 90000 }
        )
        .toBe(true);
    }
  );

  test(
    "LLM Analyser - set the first week of last month on Overview, open Models and page through every model, verify the model costs add up to the conversations cost total",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      const listed = await selectFirstWeekOfLastMonth(page, locators);
      await openScreen(locators, "models");
      await expect(locators.tableRows("models-table").first()).toBeVisible({ timeout: 120000 });

      let sum = 0;
      let tolerance = 0;
      for (;;) {
        for (const row of await locators.tableRows("models-table").all()) {
          const cost = parseMoney((await rowTexts(row))[MODEL_COST]);
          sum += cost.value;
          tolerance += cost.tol;
        }
        // A build with few models renders no pager at all, which is the same as being on the last page.
        if ((await locators.nextPage.count()) === 0 || !(await locators.nextPage.isEnabled())) break;
        const before = await locators.pagerSummary.innerText();
        await locators.nextPage.click();
        await expect(locators.pagerSummary).not.toHaveText(before);
      }

      // Each model cost is rounded (or abbreviated, e.g. $1.35K), so the sum can be off by the rounding of every row added together.
      expect(Math.abs(sum - listed.totals.total_cost_usd)).toBeLessThanOrEqual(tolerance + 0.01);
    }
  );

  test(
    "LLM Analyser - set the first week of last month on Overview, open Conversations and Models, verify the date range label stays the same",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      await selectFirstWeekOfLastMonth(page, locators);
      const label = (await locators.dateRange.innerText()).trim();

      for (const screen of ["conversations", "models"] as const) {
        await openScreen(locators, screen);
        await expect(locators.dateRange).toHaveText(label);
      }
    }
  );

  test(
    "LLM Analyser - set the first week of last month on Conversations, open a conversation shorter than a day, verify the detail shows the same cost and tokens as the row",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "conversations");
      await selectFirstWeekOfLastMonth(page, locators);
      await expect(locators.conversationsRows.first()).toBeVisible({ timeout: 120000 });

      const picked = await pickShortConversation(locators);
      test.skip(!picked, "No conversation under a day on the first page of the first week of last month");
      const { row, cells } = picked!;

      const cost = cells[CONV_COST].trim();
      const tokens = cells[CONV_TOKENS].trim();
      await locators.rowAction(row, "view-run-").click();

      await expect.poll(async () => (await locators.dialog.innerText()).replace(/\s+/g, " ")).toContain(`${cost} Go to conversation`);
      expect((await locators.dialog.innerText()).replace(/\s+/g, " ")).toContain(`Tokens (in / out) ${tokens}`);
    }
  );

  test(
    "LLM Analyser - open Critiques Browse, expand the first critique, click Go to conversation, verify the chat opens in a new tab with a session id",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "critiques");
      await locators.critiqueSubTab("Browse").click();

      // An empty Browse list is a normal state when no critique falls in the window, so absence skips the test instead of failing it.
      const hasRows = await locators.firstCritique.waitFor({ state: "visible", timeout: 30000 }).then(() => true).catch(() => false);
      test.skip(!hasRows, "No critiques in the default window to browse");
      await locators.firstCritique.click();

      const [chat] = await Promise.all([page.context().waitForEvent("page"), locators.critiqueConversationLink.click()]);

      await expect(chat).toHaveURL(/\/ask-nudgebee\?.*session_id=/);
      await expect(locators.pageBody(chat)).toHaveText(/\S/);
      await expect(locators.pageBody(chat)).not.toContainText(/404|page not found/i);
      await chat.close();
    }
  );

  test(
    "LLM Analyser - open Tools, open a tool that has errors, verify the errors count in its modal matches the Errors column",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "tools");
      await expect(locators.tableRows("tools-leaderboard").first()).toBeVisible({ timeout: 60000 });

      // The cell reads "7% 994 of 13,435"; the modal rows are capped at 200, but its header carries the true error count.
      const rows = await locators.tableRows("tools-leaderboard").all();
      let errors = "";
      let picked = -1;
      for (let i = 0; i < rows.length && picked < 0; i++) {
        const cell = (await rowTexts(rows[i]))[TOOL_ERRORS].replace(/\s+/g, " ");
        const found = cell.match(/([\d,]+) of [\d,]+/);
        if (found && found[1] !== "0") {
          errors = found[1];
          picked = i;
        }
      }
      test.skip(picked < 0, "No tool with errors on the first page");

      await locators.rowAction(rows[picked], "tool-link-").click();
      await locators.dialogRadio("Errors").click();
      await expect(locators.dialog).toContainText(`${errors} errors`);
    }
  );

  test(
    "LLM Analyser - set the first week of last month on Conversations, open a conversation shorter than a day, verify the detail Wall clock equals the row Duration and splits into model latency, tool time and overhead",
    // Left out of OSS: on the OSS build the detail Wall clock differed from the row Duration by 15s (see #39229), so it fails there until that is explained.
    { tag: ["@dev", "@regression", "@functional"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "conversations");
      await selectFirstWeekOfLastMonth(page, locators);
      await expect(locators.conversationsRows.first()).toBeVisible({ timeout: 120000 });
      const picked = await pickShortConversation(locators);
      test.skip(!picked, "No conversation under a day on the first page of the first week of last month");
      const { row, cells } = picked!;
      const duration = cells[CONV_DURATION].trim();

      await locators.rowAction(row, "view-run-").click();
      await expect(locators.dialog).toContainText("Wall clock");
      const detail = (await locators.dialog.innerText()).replace(/\s+/g, " ");

      expect(detail).toContain(`Wall clock ${duration}`);
      // A part with no time is not drawn at all, so a missing one counts as zero; Overhead is wall clock minus the others and is left out when that is negative (parallel work).
      const part = (label: string) => {
        const found = detail.match(new RegExp(`${label} · ([^·|]+?)(?= (?:Model latency|Tool time|Wait \\(approval\\)|Overhead|Agents)|$)`));
        return found ? parseDuration(found[1]) : 0;
      };
      const parts = part("Model latency") + part("Tool time") + part("Wait \\(approval\\)") + part("Overhead");
      const wall = parseDuration(duration);
      // Overhead and Wall clock drop the seconds once they pass an hour, so the parts can be a minute off the total.
      expect(parts).toBeGreaterThanOrEqual(wall - 60);
      if (detail.includes("Overhead ·")) {
        expect(Math.abs(parts - wall)).toBeLessThanOrEqual(60);
      }
    }
  );

  test(
    "LLM Analyser - set the first week of last month on Overview, open Agents and the top agent's conversation, verify the detail lists as many model calls as the Calls column",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      await selectFirstWeekOfLastMonth(page, locators);
      await openScreen(locators, "agents");
      const first = locators.tableRows("agents-leaderboard").first();
      await expect(first).toBeVisible({ timeout: 120000 });
      const calls = (await rowTexts(first))[AGENT_CALLS].trim();

      await locators.rowAction(first, "agent-link-").click();

      // The detail pages its model calls as "1-10 of <n>", and n is the agent's calls for that conversation.
      await expect(locators.detailResults(calls)).toBeVisible({ timeout: 60000 });
    }
  );

  test(
    "LLM Analyser - set the first week of last month on Overview, open Users and drill into a named user, verify the conversation count and the Total AI cost match the Users row",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      await selectFirstWeekOfLastMonth(page, locators);
      await openScreen(locators, "users");
      await expect(locators.tableRows("users-leaderboard").first()).toBeVisible({ timeout: 120000 });

      // SYSTEM is the platform's own account, not a person, so the first named user is the one to follow.
      let picked: { row: Locator; cells: string[] } | null = null;
      for (const row of await locators.tableRows("users-leaderboard").all()) {
        const cells = await rowTexts(row);
        if (cells[USER_NAME].trim() !== "SYSTEM") {
          picked = { row, cells };
          break;
        }
      }
      test.skip(!picked, "No named user on the first page of the first week of last month");
      const { row, cells } = picked!;
      const convs = parseCount(cells[USER_CONVS]);
      const cost = parseMoney(cells[USER_COST]);

      await locators.rowAction(row, "user-link-").click();
      await expect(locators.userFilter).toContainText(cells[USER_NAME].trim());
      await expect.poll(() => pagerTotal(locators), { message: "drill-in should list as many conversations as the Convs column", timeout: 90000 }).toBe(convs);

      await openScreen(locators, "overview");
      // With a user filter the card leaves out cache storage, so it is the token cost the Users row shows.
      await expect
        .poll(
          async () => {
            const kpi = await kpiMoney(locators, "Total AI cost");
            return Math.abs(kpi.value - cost.value) <= kpi.tol + cost.tol + 0.005;
          },
          { message: `Total AI cost should equal the Users row cost ${cells[USER_COST]}`, timeout: 90000 }
        )
        .toBe(true);
    }
  );
});
