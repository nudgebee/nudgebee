import { test, expect } from "@playwright/test";
import {
  BUDGETS_LIMITS_TAB_NAME,
  CLUSTER_ACCOUNT,
  DEFAULT_TEMPLATE_ITEM_ID,
  EMPTY_STATE_DESCRIPTION,
  EMPTY_STATE_TITLE,
  GET_RCA_FORMAT_OP,
  MAX_SAMPLED_ACCOUNTS,
  NAMED_TEMPLATES,
  NO_RESULTS_TEXT,
  RCA_SUBHEADER,
  SPEC_TIMEOUT_MS,
  SIMULATED_FAILURE,
  TOAST_LOAD_FAILED,
  TOAST_SAVED,
  TOAST_SAVE_FAILED,
  UPDATE_RCA_FORMAT_OP,
  WRITE_TIMEOUT_MS,
} from "./rcaFormatConstants";
import {
  deleteFirstLine,
  failOperation,
  insertMarkerLine,
  openRCAFormat,
  reloadRCAFormat,
  restoreTemplateIfMarked,
  saveTemplate,
  templateDifferentFrom,
  typeAtStart,
  uniqueMarker,
} from "./rcaFormatHelper";

// Shared tenant: only the persistence case writes, and it restores the template in a finally.

test.describe("Admin AI & Tools RCA Format", () => {
  test(
    "RCA Format sanity - deep-link to Admin AI & Tools RCA Format, verify the AI & Tools tab and the RCA Format sub-tab are both selected and the account picker renders",
    { tag: ["@dev", "@test", "@oss", "@sanity", "@functional"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);

      await expect(locators.aiToolsTab).toHaveAttribute("data-tab-selected", "true", { timeout: 30000 });
      await expect(locators.rcaFormatTab).toHaveAttribute("aria-selected", "true", { timeout: 30000 });
      await expect(locators.accountSelect).toBeVisible({ timeout: 30000 });
      await expect(locators.accountSelect).toBeEnabled();
    }
  );

  test(
    "RCA Format sanity - open RCA Format without picking an account, verify the Select an account empty state explains the per-account storage and no editor or Save Changes control is mounted",
    { tag: ["@dev", "@test", "@oss", "@sanity", "@functional"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);

      await expect(locators.emptyState).toBeVisible({ timeout: 30000 });
      await expect(locators.emptyState).toContainText(EMPTY_STATE_TITLE);
      await expect(locators.emptyState).toContainText(EMPTY_STATE_DESCRIPTION);

      await expect(locators.editor).toHaveCount(0);
      await expect(locators.saveChangesBtn).toHaveCount(0);
      await expect(locators.rcaHeader).toHaveCount(0);
    }
  );

  test(
    "RCA Format - pick the cluster account, verify the template header and editor replace the empty state and Save Changes starts disabled on the freshly loaded template",
    { tag: ["@dev", "@test", "@oss", "@smoke", "@functional"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.chooseClusterAccount();

      await expect(locators.rcaHeader).toBeVisible({ timeout: 30000 });
      await expect(page.getByText(RCA_SUBHEADER, { exact: true }).first()).toBeVisible({ timeout: 30000 });
      await expect(locators.emptyState).toHaveCount(0, { timeout: 30000 });

      // The backend falls back to its built-in default, so an empty editor means the load never painted.
      await expect(locators.editor).not.toBeEmpty({ timeout: 30000 });

      await expect(locators.saveChangesBtn).toBeVisible();
      await expect(locators.saveChangesBtn).toBeDisabled();

      // A failed load still renders an empty editor, so the toast's absence is what proves it loaded.
      await expect(locators.toastWithText(TOAST_LOAD_FAILED)).toHaveCount(0);
    }
  );

  test(
    "RCA Format - pick the cluster account, type a character into the template, verify Save Changes becomes enabled, then delete the character and verify it goes disabled again",
    { tag: ["@dev", "@test", "@oss", "@regression", "@functional", "@validation"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.chooseClusterAccount();
      await expect(locators.saveChangesBtn).toBeDisabled();

      await locators.editor.click();
      await locators.editor.press("ControlOrMeta+Home");
      await locators.editor.pressSequentially("X", { delay: 10 });
      await expect(locators.saveChangesBtn).toBeEnabled({ timeout: 30000 });

      await locators.editor.press("Backspace");
      await expect(locators.saveChangesBtn).toBeDisabled({ timeout: 30000 });

      await expect(locators.toastWithText(TOAST_SAVED)).toHaveCount(0);
      await expect(locators.toastWithText(TOAST_SAVE_FAILED)).toHaveCount(0);
    }
  );

  test(
    "RCA Format - pick the cluster account, prepend a run-unique marker line, save, reload and re-pick the account, verify the marker survived the reload, then delete it and verify the restored template saves clean",
    { tag: ["@dev", "@test", "@oss", "@regression", "@crud"] },
    async ({ page }) => {
      test.setTimeout(WRITE_TIMEOUT_MS);
      const marker = uniqueMarker();
      const locators = await openRCAFormat(page);
      const accountLabel = await locators.chooseClusterAccount();
      let marked = false;

      try {
        await insertMarkerLine(locators, marker);
        marked = true;
        await saveTemplate(locators, TOAST_SAVED);

        const reloaded = await reloadRCAFormat(page);
        await reloaded.chooseAccount(accountLabel);
        await expect(reloaded.editor).toContainText(marker, { timeout: 60000 });
        await expect(reloaded.saveChangesBtn).toBeDisabled();

        await deleteFirstLine(reloaded);
        await saveTemplate(reloaded, TOAST_SAVED);
        marked = false;

        // A fresh reload proves the marker is gone from storage, not just from the DOM.
        const afterRestore = await reloadRCAFormat(page);
        await afterRestore.chooseAccount(accountLabel);
        await expect(afterRestore.editor).not.toContainText(marker, { timeout: 60000 });
      } finally {
        if (marked) await restoreTemplateIfMarked(page, accountLabel, marker, TOAST_SAVED);
      }
    }
  );

  test(
    "RCA Format - pick the cluster account and edit its template, switch the picker to a second account without saving, verify the editor reloads that account's own template and Save Changes is disabled again",
    { tag: ["@dev", "@test", "@oss", "@regression", "@functional"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      const labels = await locators.accountOptionLabels();
      const secondAccount = labels.find((label) => label !== CLUSTER_ACCOUNT);
      test.skip(!secondAccount, "this tenant offers no account besides CLUSTER, so there is no second account to switch to");

      await locators.chooseClusterAccount();
      await locators.editor.click();
      await locators.editor.press("ControlOrMeta+Home");
      await locators.editor.pressSequentially("X", { delay: 10 });
      await expect(locators.saveChangesBtn).toBeEnabled({ timeout: 30000 });

      await locators.chooseAccount(secondAccount!);

      await expect(locators.saveChangesBtn).toBeDisabled({ timeout: 60000 });
      await expect(locators.editor).not.toBeEmpty({ timeout: 30000 });

      await expect(locators.toastWithText(TOAST_SAVED)).toHaveCount(0);
      await expect(locators.toastWithText(TOAST_SAVE_FAILED)).toHaveCount(0);
    }
  );

  test(
    "RCA Format - open the account picker and search for the cluster account by its exact name, verify that account is listed and the other offered accounts are filtered out",
    { tag: ["@dev", "@test", "@oss", "@regression", "@search"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      expect(CLUSTER_ACCOUNT, "CLUSTER is not set in the .env file for this environment").not.toBe("");
      const locators = await openRCAFormat(page);
      const labels = await locators.accountOptionLabels();
      expect(labels.length, "the account picker offered no accounts to search").toBeGreaterThan(0);

      const target = CLUSTER_ACCOUNT;
      await locators.openAccountOptions();
      await locators.optionSearch.fill(target);

      await expect(locators.option(target)).toBeVisible({ timeout: 30000 });

      // Search expands every group, so a filtered-out account is truly absent, not hidden in a collapsed group.
      const others = labels
        .filter((label) => label !== target && !label.includes(target))
        .slice(0, MAX_SAMPLED_ACCOUNTS - 1);
      for (const other of others) {
        await expect(locators.option(other)).toHaveCount(0);
      }
    }
  );

  test(
    "RCA Format sanity - search the account picker for a name no account uses, verify the No results found message replaces the option rows and the editor stays unmounted",
    { tag: ["@dev", "@test", "@oss", "@regression", "@negative", "@search"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.openAccountOptions();

      await locators.optionSearch.fill(uniqueMarker());

      await expect(locators.optionList.getByText(NO_RESULTS_TEXT, { exact: true })).toBeVisible({ timeout: 30000 });
      await expect(locators.optionList.locator('[role="option"]')).toHaveCount(0);

      await page.keyboard.press("Escape");
      await expect(locators.emptyState).toBeVisible({ timeout: 30000 });
      await expect(locators.editor).toHaveCount(0);
    }
  );

  test(
    "RCA Format sanity - navigate from RCA Format to the Budgets & Limits sub-tab and back, verify each sub-tab is selected in turn and RCA Format returns to its unpicked empty state",
    { tag: ["@dev", "@test", "@oss", "@sanity", "@functional"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await expect(locators.emptyState).toBeVisible({ timeout: 30000 });

      await locators.budgetsLimitsTab.click();
      await expect(locators.budgetsLimitsTab).toHaveAttribute("aria-selected", "true", { timeout: 30000 });
      await expect(locators.emptyState).toHaveCount(0, { timeout: 60000 });
      await expect(page.getByRole("group", { name: BUDGETS_LIMITS_TAB_NAME })).toBeVisible({ timeout: 90000 });

      await locators.rcaFormatTab.click();
      await expect(locators.rcaFormatTab).toHaveAttribute("aria-selected", "true", { timeout: 30000 });
      await expect(locators.accountSelect).toBeVisible({ timeout: 60000 });
      await expect(locators.emptyState).toBeVisible({ timeout: 60000 });
      await expect(locators.rcaHeader).toHaveCount(0);
    }
  );

  test(
    "RCA Format - pick the cluster account, open Start from template, verify it lists the built-in default plus Incident postmortem, Executive summary and ITIL-style problem record with their descriptions, then Escape leaves the template untouched",
    { tag: ["@dev", "@test", "@oss", "@regression", "@functional"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.chooseClusterAccount();
      const originalFirstLine = await locators.editorFirstLine.innerText();

      await locators.openTemplateMenu();
      await expect(locators.templateMenuItems).toHaveCount(NAMED_TEMPLATES.length + 1);
      const defaultItem = locators.templateItem(DEFAULT_TEMPLATE_ITEM_ID, "default");
      await expect(defaultItem).toContainText(/ default/);
      await expect(defaultItem).toContainText(/The built-in .+ template\./);
      for (const template of NAMED_TEMPLATES) {
        const item = locators.templateItem(template.itemId, template.name);
        await expect(item).toContainText(template.name);
        await expect(item).toContainText(template.description);
      }

      await page.keyboard.press("Escape");
      await expect(locators.templateMenu).toBeHidden({ timeout: 30000 });
      await expect(locators.editorFirstLine).toHaveText(originalFirstLine);
      await expect(locators.saveChangesBtn).toBeDisabled();
    }
  );

  test(
    "RCA Format - pick the cluster account with no unsaved edits, load a built-in template, verify no confirmation opens, the editor shows that template and Save Changes enables without saving",
    { tag: ["@dev", "@test", "@oss", "@regression", "@functional"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.chooseClusterAccount();
      await expect(locators.saveChangesBtn).toBeDisabled();
      const template = templateDifferentFrom(await locators.editorFirstLine.innerText());

      await locators.pickTemplate(template.itemId, template.name);

      await expect(locators.editorFirstLine).toHaveText(template.firstLine, { timeout: 30000 });
      await expect(locators.replaceDialog).toHaveCount(0);
      await expect(locators.saveChangesBtn).toBeEnabled();
      await expect(locators.toastWithText(TOAST_SAVED)).toHaveCount(0);
    }
  );

  test(
    "RCA Format - pick the cluster account, type an unsaved edit, pick a template, verify Replace editor contents? names it, then Cancel keeps the typed edit and Save Changes stays enabled",
    { tag: ["@dev", "@test", "@oss", "@regression", "@negative", "@validation"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.chooseClusterAccount();
      const originalFirstLine = await locators.editorFirstLine.innerText();
      await typeAtStart(locators, "X");
      const template = templateDifferentFrom(originalFirstLine);

      await locators.pickTemplate(template.itemId, template.name);
      await expect(locators.replaceDialog).toBeVisible({ timeout: 30000 });
      await expect(locators.replaceDialog).toContainText(template.name);

      await locators.replaceCancelBtn.click();
      await expect(locators.replaceDialog).toBeHidden({ timeout: 30000 });
      await expect(locators.editorFirstLine).toHaveText(`X${originalFirstLine}`);
      await expect(locators.saveChangesBtn).toBeEnabled();
    }
  );

  test(
    "RCA Format - pick the cluster account, type an unsaved edit, pick a template and confirm Load template, verify the editor shows that template and the typed edit is gone",
    { tag: ["@dev", "@test", "@oss", "@regression", "@functional", "@validation"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.chooseClusterAccount();
      const originalFirstLine = await locators.editorFirstLine.innerText();
      await typeAtStart(locators, "X");
      const template = templateDifferentFrom(originalFirstLine);

      await locators.pickTemplate(template.itemId, template.name);
      await expect(locators.replaceDialog).toBeVisible({ timeout: 30000 });
      await locators.replaceLoadBtn.click();

      await expect(locators.replaceDialog).toBeHidden({ timeout: 30000 });
      await expect(locators.editorFirstLine).toHaveText(template.firstLine, { timeout: 30000 });
      await expect(locators.editor).not.toContainText(`X${originalFirstLine}`);
      await expect(locators.saveChangesBtn).toBeEnabled();
    }
  );

  test(
    "RCA Format sanity - pick the cluster account, load a template, pick the same template again, verify no confirmation opens and the editor still shows that template",
    { tag: ["@dev", "@test", "@oss", "@regression", "@negative", "@validation"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.chooseClusterAccount();
      const template = templateDifferentFrom(await locators.editorFirstLine.innerText());
      await locators.pickTemplate(template.itemId, template.name);
      await expect(locators.editorFirstLine).toHaveText(template.firstLine, { timeout: 30000 });

      await locators.pickTemplate(template.itemId, template.name);
      // The dialog would mount in the same render as the menu closing, so a closed menu makes its absence meaningful.
      await expect(locators.templateMenu).toHaveCount(0, { timeout: 30000 });
      await expect(locators.replaceDialog).toHaveCount(0);
      await expect(locators.editorFirstLine).toHaveText(template.firstLine);
    }
  );

  test(
    "RCA Format - pick the cluster account, load a template without saving, reload and re-pick the account, verify the editor shows the stored template again and Save Changes is disabled",
    { tag: ["@dev", "@test", "@oss", "@regression", "@negative"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      const accountLabel = await locators.chooseClusterAccount();
      const originalFirstLine = await locators.editorFirstLine.innerText();
      const template = templateDifferentFrom(originalFirstLine);
      await locators.pickTemplate(template.itemId, template.name);
      await expect(locators.editorFirstLine).toHaveText(template.firstLine, { timeout: 30000 });

      const reloaded = await reloadRCAFormat(page);
      await reloaded.chooseAccount(accountLabel);
      await expect(reloaded.editorFirstLine).toHaveText(originalFirstLine, { timeout: 60000 });
      await expect(reloaded.saveChangesBtn).toBeDisabled();
    }
  );

  test(
    "RCA Format - fail the template load request, pick the cluster account, verify the toast shows the backend's message and Save Changes stays disabled",
    { tag: ["@dev", "@test", "@oss", "@regression", "@negative"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await failOperation(page, GET_RCA_FORMAT_OP);

      await locators.chooseClusterAccount();

      await expect(locators.toastWithText(SIMULATED_FAILURE)).toBeVisible({ timeout: 60000 });
      await expect(locators.saveChangesBtn).toBeDisabled();
    }
  );

  test(
    "RCA Format - fail the save request, pick the cluster account, type an edit and click Save Changes, verify the toast shows the backend's message, no success toast, and Save Changes stays enabled for a retry",
    { tag: ["@dev", "@test", "@oss", "@regression", "@negative"] },
    async ({ page }) => {
      test.setTimeout(SPEC_TIMEOUT_MS);
      const locators = await openRCAFormat(page);
      await locators.chooseClusterAccount();
      await failOperation(page, UPDATE_RCA_FORMAT_OP);
      await typeAtStart(locators, "X");

      await locators.saveChangesBtn.click();

      await expect(locators.toastWithText(SIMULATED_FAILURE)).toBeVisible({ timeout: 60000 });
      await expect(locators.toastWithText(TOAST_SAVED)).toHaveCount(0);
      await expect(locators.saveChangesBtn).toBeEnabled();
    }
  );
});
