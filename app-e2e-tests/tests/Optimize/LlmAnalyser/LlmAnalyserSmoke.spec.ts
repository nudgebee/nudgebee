import { test, expect } from "@playwright/test";
import { ensureLlmAnalyserFeatureEnabled, openAnalyser } from "./llmAnalyserHelper";

const SPEC_TIMEOUT_MS = 180000;

// Table id and column names come from the views under app/src/components/llm/cost-analyser/views.
const TABLE_SCREENS = [
  { screen: "conversations", name: "Conversations", tableId: "conversations-table", columns: ["Conversation", "Duration", "Cost", "Tokens", "Status"], hasPager: true },
  { screen: "models", name: "Models", tableId: "models-table", columns: ["Model", "Total cost", "Calls", "Convs"], hasPager: false },
  { screen: "agents", name: "Agents", tableId: "agents-leaderboard", columns: ["Agent", "Cost", "Latency", "Status"], hasPager: false },
  { screen: "tools", name: "Tools", tableId: "tools-leaderboard", columns: ["Tool", "Calls", "Errors"], hasPager: false },
  { screen: "users", name: "Users", tableId: "users-leaderboard", columns: ["User", "Cost", "Convs"], hasPager: false },
  { screen: "cost-report", name: "Cost Report", tableId: "accounts-cost-report", columns: ["Account", "MTD"], hasPager: false },
] as const;

test.beforeEach(() => {
  test.setTimeout(SPEC_TIMEOUT_MS);
});

test.describe("LLM Analyser smoke", () => {
  // Only turns the LLM_ANALYSER flag on when it is off; fullyParallel is false, so this runs once per file and is a no-op when the flag is already on.
  test.beforeAll(async ({ browser, baseURL }) => {
    test.setTimeout(300000);
    await ensureLlmAnalyserFeatureEnabled(browser, baseURL);
  });

  test(
    "LLM Analyser smoke - open the Overview screen, verify the Total AI cost and Runs cards, the cost chart and no load error",
    { tag: ["@dev", "@test", "@smoke", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "overview");

      await expect(locators.kpiRow).toContainText("Total AI cost", { timeout: 60000 });
      await expect(locators.kpiRow).toContainText("Runs");
      await expect(locators.costChart).toBeVisible();
      await expect(locators.errorBanner).toHaveCount(0);
    }
  );

  for (const { screen, name, tableId, columns, hasPager } of TABLE_SCREENS) {
    test(
      `LLM Analyser smoke - open the ${name} screen, verify the table shows ${columns.join(", ")} columns and at least one row`,
      { tag: ["@dev", "@test", "@smoke", "@functional", "@oss"] },
      async ({ page }) => {
        const locators = await openAnalyser(page, screen);
        // Cost Report is shown only to tenant-wide roles; asserting it for any other run user would test the user, not the module.
        test.skip(screen === "cost-report" && (await locators.screenTab(screen).count()) === 0, "The run user is not tenant-wide, so the Cost Report screen is not offered");

        await expect(locators.tableRows(tableId).first().or(locators.costReportEmpty).or(locators.costReportDisabled)).toBeVisible({ timeout: 60000 });
        test.skip(screen === "cost-report" && (await locators.costReportEmpty.isVisible()), "No account has AI spend, so Cost Report shows its empty state instead of the table");
        test.skip(screen === "cost-report" && (await locators.costReportDisabled.isVisible()), "The tenant has the AI Cost Report feature off, so Cost Report shows its enable prompt instead of the table");
        await expect(locators.tableRows(tableId).first()).toBeVisible();
        for (const column of columns) {
          await expect(locators.tableHeader(tableId, column)).toBeVisible();
        }
        if (hasPager) {
          await expect(locators.pagerSummary).toBeVisible();
        }
        await expect(locators.errorBanner).toHaveCount(0);
      }
    );
  }

  test(
    "LLM Analyser smoke - open the Critiques screen, verify the Overview, Agents, Themes and Browse sub-tabs with Overview selected and no load error",
    { tag: ["@dev", "@test", "@smoke", "@functional", "@oss"] },
    async ({ page }) => {
      const locators = await openAnalyser(page, "critiques");

      for (const name of ["Overview", "Agents", "Themes", "Browse"]) {
        await expect(locators.critiqueSubTab(name)).toBeVisible({ timeout: 60000 });
      }
      await expect(locators.critiqueSubTab("Overview")).toHaveAttribute("aria-selected", "true");
      await expect(locators.errorBanner).toHaveCount(0);
    }
  );
});
