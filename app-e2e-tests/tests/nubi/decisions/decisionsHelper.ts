// Not for OSS
import { Page, expect } from "@playwright/test";
import { LoginPage } from "../../../pages/LoginPage";
import { NubiLocators } from "../nubiLocators";
import { memoryGql } from "../memoryFixtures";
import { closeSeeAllModal, isMemoryUiV2, openBCortexMemory, openSeeAllModal } from "../memoryUi";
import { DecisionsLocators } from "./decisionsLocators";
import { CONTROL_TIMEOUT, LOAD_TIMEOUT, MOUNT_TIMEOUT } from "./decisionsConstants";

// The two labels the history button carries, in the order it toggles through them.
export const HISTORY_OFF_LABEL = "Show all history";
export const HISTORY_ON_LABEL = "Show current only";

// DecisionsTab renders no spinner: while the fetch is in flight it renders the row
// card with no rows in it, which is indistinguishable from a genuinely empty list.
// In Personal scope readOnly is always false, so every row carries an Edit button —
// "an Edit button or the empty state" is the only end-of-load signal there is, and
// it is why every Personal-scope case below reaches the list through this.
export async function waitForPersonalDecisionsLoaded(locators: DecisionsLocators): Promise<void> {
  await expect(locators.editBtns.first().or(locators.emptyState)).toBeVisible({ timeout: LOAD_TIMEOUT });
}

// Current (non-superseded) personal decisions, the same read the v2 overview counts for its "See all" button.
async function currentPersonalDecisions(page: Page): Promise<any[]> {
  const data = await memoryGql(page, "ai_memory_list", { layer: "decisions", scope: "user", user_id: "", limit: 100, include_superseded: false });
  return data?.entries ?? [];
}

let seededDecisionId: string | null = null;

// v2 only renders "See the decision" when the user has one, so a user with none gets one disposable row.
async function ensureDecisionForSeeAll(page: Page): Promise<void> {
  if ((await currentPersonalDecisions(page)).length > 0) return;
  const subject = `E2E fixture - Decisions ${Date.now()}`;
  await memoryGql(page, "ai_memory_create_decision", { user_id: "", decision_type: "investigation_result", subject, rationale: "Automated e2e fixture, removed after the case." });
  const row = (await currentPersonalDecisions(page)).find((r) => r?.subject === subject);
  if (!row?.id) throw new Error(`recorded the decision fixture "${subject}" but it is not listed in the personal decisions`);
  seededDecisionId = row.id;
}

// Deletes the row ensureDecisionForSeeAll recorded, if any; called from afterEach.
export async function cleanupSeededDecision(page: Page): Promise<void> {
  if (!seededDecisionId) return;
  const id = seededDecisionId;
  seededDecisionId = null;
  await memoryGql(page, "ai_memory_delete", { layer: "decisions", scope: "user", user_id: "", id });
}

// Logs in, opens b-Cortex and lands on Decisions: the Memory sub-tab in v1, the "See all" modal in v2.
export async function openDecisionsTab(page: Page): Promise<DecisionsLocators> {
  const loginPage = new LoginPage(page);
  const nubi = new NubiLocators(page);

  await loginPage.doFullLogin();
  if (await isMemoryUiV2(page)) await ensureDecisionForSeeAll(page);
  await nubi.openPanel();
  const ui = await openBCortexMemory(page);
  let locators: DecisionsLocators;
  if (ui === "v2") {
    locators = new DecisionsLocators(page, ui, await openSeeAllModal(page, "decisions"));
  } else {
    locators = new DecisionsLocators(page, ui);
    await locators.decisionsTab.click();
  }

  // A tenant with the b-Cortex module off renders the placeholder instead of the tab,
  // which would otherwise surface as every control below being absent. Raced rather
  // than asserted straight away: checking for the placeholder on its own right after
  // the click passes against the not-yet-rendered tab and proves nothing, so wait
  // until whichever of the two rendered, then name which it was.
  await expect(locators.personalHeader.or(locators.bCortexDisabledPanel).first()).toBeVisible({ timeout: LOAD_TIMEOUT });
  await expect(locators.bCortexDisabledPanel).toHaveCount(0);
  await waitForPersonalDecisionsLoaded(locators);
  return locators;
}

// Switches the Memory scope and waits until the toggle has committed the new value.
// aria-checked is what makes this a real barrier rather than a race: ds/ToggleGroup
// derives it from the same `scope` state DecisionsTab's header and its readOnly
// resolution read, so React commits the checked option and the re-scoped tab in one
// pass. Callers that go on to read the list still wait for it themselves.
export async function selectScope(locators: DecisionsLocators, label: string): Promise<void> {
  await locators.scopeOption(label).click();
  await expect(locators.scopeOption(label)).toHaveAttribute("aria-checked", "true", { timeout: CONTROL_TIMEOUT });
}

// Clicks the history toggle and waits for it to relabel. The button's label IS the
// state it holds (showSuperseded), so the relabel is the commit signal; the list
// refetch it triggers is waited for separately by the caller, since only Personal
// scope renders the button at all.
export async function toggleHistory(locators: DecisionsLocators, expectedLabel: string): Promise<void> {
  await locators.historyToggleBtn.click();
  await expect(locators.historyToggleBtn).toHaveText(expectedLabel, { timeout: CONTROL_TIMEOUT });
}

// Remounts DecisionsTabContent so it refetches: v1 leaves for Patterns, v2 closes and reopens the "See all" modal.
export async function remountDecisionsTab(page: Page, locators: DecisionsLocators): Promise<void> {
  if (locators.ui === "v2") {
    await closeSeeAllModal(page, locators.bCortexDialog);
    await locators.immutabilityDescription.waitFor({ state: "detached", timeout: MOUNT_TIMEOUT });
    await openSeeAllModal(page, "decisions");
  } else {
    await locators.patternsTab.click();
    await locators.immutabilityDescription.waitFor({ state: "detached", timeout: MOUNT_TIMEOUT });
    await locators.decisionsTab.click();
  }
  await locators.immutabilityDescription.waitFor({ state: "visible", timeout: LOAD_TIMEOUT });
  await waitForPersonalDecisionsLoaded(locators);
}
