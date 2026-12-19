// Not for OSS
import { Locator, expect } from "@playwright/test";
import { MemoryOverviewLocators } from "./memoryOverviewLocators";

// aria-busy flips back to false once every read of a load has settled.
export async function waitForOverviewLoaded(l: MemoryOverviewLocators): Promise<void> {
  await l.overview.waitFor({ state: "visible", timeout: 30000 });
  await expect(l.overview).toHaveAttribute("aria-busy", "false", { timeout: 30000 });
}

// Lands on Memories once b-Cortex is open on the v2 strip, and fails by name if the module is disabled.
export async function landOnMemories(l: MemoryOverviewLocators): Promise<void> {
  await l.memoriesTab.click();
  await expect(l.overview.or(l.bCortexDisabledPanel).first()).toBeVisible({ timeout: 30000 });
  await expect(l.bCortexDisabledPanel).toHaveCount(0);
  await waitForOverviewLoaded(l);
}

// Soul and back unmounts the Memories page, so its search, filter and data all start over.
export async function remountOverview(l: MemoryOverviewLocators): Promise<void> {
  await l.soulTab.click();
  await l.overview.waitFor({ state: "detached", timeout: 20000 });
  await l.memoriesTab.click();
  await waitForOverviewLoaded(l);
}

export async function searchOverview(l: MemoryOverviewLocators, query: string): Promise<void> {
  await l.searchInput.fill(query);
  await expect(l.searchInput).toHaveValue(query, { timeout: 15000 });
}

export async function selectSourceChip(chip: Locator): Promise<void> {
  await chip.click();
  await expect(chip).toHaveAttribute("aria-pressed", "true", { timeout: 15000 });
}

// The list previews six rows; "Show all N" only renders when more match.
export async function expandRelevantList(l: MemoryOverviewLocators): Promise<void> {
  if (await l.showAllBtn.isVisible()) {
    await l.showAllBtn.click();
    await expect(l.showFewerBtn).toBeVisible({ timeout: 15000 });
  }
}

// Blank is rejected: an empty needle would match every row.
export async function readRowText(l: MemoryOverviewLocators, row: Locator): Promise<string> {
  const text = ((await l.rowText(row).textContent()) ?? "").trim();
  if (!text) {
    throw new Error("could not read the text of the memory row under test — the row layout in MemoryOverviewTab.jsx has changed");
  }
  return text;
}

// A search shows every match uncapped, so it is how one row is found again after a refetch.
export async function findRowByText(l: MemoryOverviewLocators, text: string): Promise<Locator> {
  await searchOverview(l, text);
  const row = l.rowWithText(text);
  await expect(row).toBeVisible({ timeout: 20000 });
  return row;
}

// Reads the number on a summary card ("–" while loading).
export async function readCardCount(l: MemoryOverviewLocators, card: Locator): Promise<number> {
  const raw = ((await l.cardCount(card).textContent()) ?? "").trim();
  const n = Number(raw);
  if (!Number.isInteger(n)) {
    throw new Error(`summary card shows "${raw}" instead of a count`);
  }
  return n;
}
