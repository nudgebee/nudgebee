import { Page, expect } from "@playwright/test";
import { RCAFormatLocators } from "./rcaFormatLocators";
import { NAMED_TEMPLATES, SIMULATED_FAILURE } from "./rcaFormatConstants";

export async function openRCAFormat(page: Page): Promise<RCAFormatLocators> {
  const locators = new RCAFormatLocators(page);
  await locators.open();
  return locators;
}

// The reload remounts RCAFormatTab, which refetches the stored template.
export async function reloadRCAFormat(page: Page): Promise<RCAFormatLocators> {
  await page.reload({ waitUntil: "domcontentloaded" });
  const locators = new RCAFormatLocators(page);
  await locators.waitForTabShell();
  return locators;
}

// Letters, digits and hyphens only: CodeMirror auto-closes quotes and brackets as they are typed.
export function uniqueMarker(): string {
  return `E2E-RCA-MARKER-${Date.now()}-${Math.floor(Math.random() * 100000)}`;
}

// Line 1 on purpose: CodeMirror only renders lines inside its viewport.
export async function insertMarkerLine(locators: RCAFormatLocators, marker: string): Promise<void> {
  await locators.editor.click();
  await locators.editor.press("ControlOrMeta+Home");
  await locators.editor.pressSequentially(marker, { delay: 10 });
  await locators.editor.press("Enter");
  await expect(locators.editor).toContainText(marker, { timeout: 30000 });
}

// Deletes only line 1; retyping the whole template would truncate lines CodeMirror has not rendered.
export async function deleteFirstLine(locators: RCAFormatLocators): Promise<void> {
  await locators.editor.click();
  await locators.editor.press("ControlOrMeta+Home");
  await locators.editor.press("Shift+ArrowDown");
  await locators.editor.press("Delete");
}

// Save re-disables only after the mutation returned data, so the disabled button proves the write, not just the toast.
export async function saveTemplate(locators: RCAFormatLocators, toastText: string): Promise<void> {
  await expect(locators.saveChangesBtn).toBeEnabled({ timeout: 30000 });
  await locators.saveChangesBtn.click();
  await expect(locators.toastWithText(toastText)).toBeVisible({ timeout: 60000 });
  await expect(locators.saveChangesBtn).toBeDisabled({ timeout: 60000 });
}

// Best-effort teardown so a run that failed midway cannot leave the marker on the shared account.
export async function restoreTemplateIfMarked(
  page: Page,
  accountLabel: string,
  marker: string,
  toastText: string
): Promise<void> {
  try {
    const locators = await reloadRCAFormat(page);
    await locators.chooseAccount(accountLabel);
    // A direct read, not a wait: the marker is usually absent here and waiting would burn the whole timeout.
    const content = (await locators.editor.textContent()) ?? "";
    if (!content.includes(marker)) return;
    await deleteFirstLine(locators);
    await saveTemplate(locators, toastText);
    await expect(locators.editor).not.toContainText(marker, { timeout: 30000 });
  } catch (error) {
    console.warn(`[cleanup] the RCA Format marker line could not be removed: ${error}`);
  }
}

// Fails one GraphQL operation and lets every other request through, so nothing is written.
export async function failOperation(page: Page, operationName: string): Promise<void> {
  await page.route("**/api/graphql", async (route) => {
    const body = route.request().postData() ?? "";
    if (body.includes(operationName)) {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ errors: [{ message: SIMULATED_FAILURE }] }),
      });
      return;
    }
    await route.continue();
  });
}

export async function typeAtStart(locators: RCAFormatLocators, text: string): Promise<void> {
  await locators.editor.click();
  await locators.editor.press("ControlOrMeta+Home");
  await locators.editor.pressSequentially(text, { delay: 10 });
  await expect(locators.saveChangesBtn).toBeEnabled({ timeout: 30000 });
}

// Picks a template whose first line differs from the editor's, so loading it is always a visible change.
export function templateDifferentFrom(firstLine: string): (typeof NAMED_TEMPLATES)[number] {
  return NAMED_TEMPLATES.find((template) => template.firstLine !== firstLine.trim()) ?? NAMED_TEMPLATES[0];
}
