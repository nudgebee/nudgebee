import { test, expect } from "@playwright/test";
import { ensureLlmAnalyserFeatureEnabled, kpiRuns, openAnalyser, openScreen, rowTexts, selectLastMonth } from "./llmAnalyserHelper";
import { parseDuration, parseMoney } from "./llmAnalyserParse";

const SPEC_TIMEOUT_MS = 300000;
// Tests that pick Last Month carry no @test: the test env makes a new tenant per iteration, so last month is always empty there and they would only ever skip.

// Column positions in the Conversations table, from the header list in ConversationsTable.tsx.
const CONV_DURATION = 3;
const CONV_COST = 6;
const CONV_STATUS = 8;

// direction 1 means every value is at least the one before it, -1 at most. Fewer than two values prove nothing, e.g. a table that blanks while it re-sorts.
const isSorted = (values: number[], direction: 1 | -1) => values.length > 1 && values.every((v, i) => i === 0 || (v - values[i - 1]) * direction >= 0);

test.beforeEach(() => {
  test.setTimeout(SPEC_TIMEOUT_MS);
});

test.describe("LLM Analyser filters", () => {
  // Only turns the LLM_ANALYSER flag on when it is off; fullyParallel is false, so this runs once per file and is a no-op when the flag is already on.
  test.beforeAll(async ({ browser, baseURL }) => {
    test.setTimeout(300000);
    await ensureLlmAnalyserFeatureEnabled(browser, baseURL);
  });

  test(
    "LLM Analyser - open Overview, pick Last Month in the date range, verify the range label changes and the Runs card follows it",
    { tag: ["@dev", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      await expect(locators.kpiRow).toContainText("Runs", { timeout: 60000 });
      const labelBefore = (await locators.dateRange.innerText()).trim();
      const runsBefore = await kpiRuns(locators);

      const listed = await selectLastMonth(page, locators);

      await expect(locators.dateRange).not.toHaveText(labelBefore);
      await expect.poll(() => kpiRuns(locators), { message: "Runs should show last month's total", timeout: 90000 }).toBe(listed.totals.total_tasks);
      expect(listed.totals.total_tasks).not.toBe(runsBefore);
    }
  );

  test(
    "LLM Analyser - open Conversations, click the Cost header twice, verify the costs ascend and then descend",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "conversations");
      await expect(locators.conversationsRows.first()).toBeVisible({ timeout: 60000 });
      const firstCosts = async () => {
        const costs: number[] = [];
        for (const row of (await locators.conversationsRows.all()).slice(0, 5)) {
          costs.push(parseMoney((await rowTexts(row))[CONV_COST]).value);
        }
        return costs;
      };

      await locators.sortHeader("conversations-table", "Cost").click();
      await expect.poll(async () => isSorted(await firstCosts(), 1), { message: "first click should sort costs ascending", timeout: 60000 }).toBe(true);
      await locators.sortHeader("conversations-table", "Cost").click();
      await expect.poll(async () => isSorted(await firstCosts(), -1), { message: "second click should sort costs descending", timeout: 60000 }).toBe(true);
    }
  );

  test(
    "LLM Analyser - open Conversations, click the Duration header twice, verify the durations ascend and then descend",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "conversations");
      await expect(locators.conversationsRows.first()).toBeVisible({ timeout: 60000 });
      const firstDurations = async () => {
        const durations: number[] = [];
        for (const row of (await locators.conversationsRows.all()).slice(0, 5)) {
          durations.push(parseDuration((await rowTexts(row))[CONV_DURATION]));
        }
        return durations;
      };

      await locators.sortHeader("conversations-table", "Duration").click();
      await expect.poll(async () => isSorted(await firstDurations(), 1), { message: "first click should sort durations ascending", timeout: 60000 }).toBe(true);
      await locators.sortHeader("conversations-table", "Duration").click();
      await expect.poll(async () => isSorted(await firstDurations(), -1), { message: "second click should sort durations descending", timeout: 60000 }).toBe(true);
    }
  );

  test(
    "LLM Analyser - open Conversations, pick the Show failed preset, verify every listed conversation has the Failed status",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "conversations");
      await expect(locators.conversationsRows.first()).toBeVisible({ timeout: 60000 });

      await locators.toggleOption(locators.conversationPresets, "Show failed").click();
      await expect(locators.toggleOption(locators.conversationPresets, "Show failed")).toHaveAttribute("aria-checked", "true");

      // The preset filters the 200 costliest conversations, so a window with no failures ends on the empty state instead of rows.
      await expect(locators.conversationsRows.first().or(locators.conversationsEmpty)).toBeVisible({ timeout: 60000 });
      for (const row of await locators.conversationsRows.all()) {
        expect((await rowTexts(row))[CONV_STATUS].trim()).toBe("Failed");
      }
    }
  );

  test(
    "LLM Analyser - open Agents, switch the rank from By cost to By latency, verify By latency is selected and the caption names the latency ranking",
    { tag: ["@dev", "@test", "@regression", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");
      await openScreen(locators, "agents");
      await expect(locators.rankOption("By cost")).toHaveAttribute("aria-checked", "true", { timeout: 60000 });

      await locators.rankOption("By latency").click();

      await expect(locators.rankOption("By latency")).toHaveAttribute("aria-checked", "true");
      await expect(locators.rankOption("By cost")).toHaveAttribute("aria-checked", "false");
      await expect(locators.rankCaption("latency")).toBeVisible();
    }
  );
});
