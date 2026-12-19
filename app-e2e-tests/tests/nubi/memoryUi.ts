// Not for OSS
import { Locator, Page, expect } from "@playwright/test";
import { NubiLocators } from "./nubiLocators";
import { MemoryOverviewLocators, SeeAllKind, memoryTab } from "./memoryOverviewLocators";

export { memoryTab };

// MEMORY_UI_V2 picks b-Cortex > Memory's shape: v1 = per-layer tabs, v2 = Memories/Soul/Privacy with "See all" modals.
export type MemoryUi = "v1" | "v2";

export const MEMORY_UI_V2_FLAG = "MEMORY_UI_V2";

// Same query the app's hasFeatureAccess() sends, so the test reads the flag the modal will act on.
export async function isMemoryUiV2(page: Page): Promise<boolean> {
  const res = await page.request.post("/api/graphql", {
    data: {
      query:
        "query GetTenantFeatureFlags { featureflags_list(where: { account_id: { _is_null: true } }) { rows { status feature_id } } }",
      operationName: "GetTenantFeatureFlags",
      variables: {},
    },
    headers: { "Content-Type": "application/json" },
    failOnStatusCode: false,
    timeout: 30000,
  });
  const body = await res.json().catch(() => null);
  const rows = body?.data?.featureflags_list?.rows;
  if (!Array.isArray(rows)) {
    throw new Error(`GetTenantFeatureFlags returned no rows (HTTP ${res.status()})`);
  }
  return rows.some((r: any) => r?.feature_id === MEMORY_UI_V2_FLAG && r?.status === "enabled");
}

// The modal renders v1 until its own flag lookup lands, so on v2 the v1-only Patterns tab must be gone first.
export async function openBCortexMemory(page: Page): Promise<MemoryUi> {
  const nubi = new NubiLocators(page);
  const l = new MemoryOverviewLocators(page);
  const ui: MemoryUi = (await isMemoryUiV2(page)) ? "v2" : "v1";
  await nubi.openBCortex(ui === "v2" ? l.memoriesTab : l.patternsTab);
  if (ui === "v2") {
    await expect(l.patternsTab).toHaveCount(0, { timeout: 15000 });
  }
  return ui;
}

// v2 Memories page: the Personal/Team switch that flips the whole page.
export async function selectOverviewScope(page: Page, label: "Personal" | "Team"): Promise<void> {
  const l = new MemoryOverviewLocators(page);
  const option = l.scopeOption(label);
  if ((await option.getAttribute("aria-checked")) !== "true") {
    await option.click();
  }
  await expect(option).toHaveAttribute("aria-checked", "true");
  await expect(l.overview).toHaveAttribute("aria-busy", "false", { timeout: 30000 });
}

export const SEE_ALL_TITLE: Record<SeeAllKind, string> = {
  decisions: "Decisions",
  sessions: "Past chats",
  collective: "Team knowledge",
};

// v2 "See all" modal; its button renders only when the list has rows (Team knowledge only under Team).
export async function openSeeAllModal(page: Page, kind: SeeAllKind): Promise<Locator> {
  const l = new MemoryOverviewLocators(page);
  await l.memoriesTab.click();
  await l.overview.waitFor({ state: "visible", timeout: 30000 });
  await selectOverviewScope(page, kind === "collective" ? "Team" : "Personal");
  const btn = l.seeAllBtn(kind);
  await btn.waitFor({ state: "visible", timeout: 30000 });
  await btn.click();
  const modal = l.seeAllModal(SEE_ALL_TITLE[kind]);
  await modal.waitFor({ state: "visible", timeout: 20000 });
  return modal;
}

// Closes the v2 "See all" modal without touching the b-Cortex dialog behind it.
export async function closeSeeAllModal(page: Page, modal: Locator): Promise<void> {
  await page.keyboard.press("Escape");
  await modal.waitFor({ state: "hidden", timeout: 15000 });
}
