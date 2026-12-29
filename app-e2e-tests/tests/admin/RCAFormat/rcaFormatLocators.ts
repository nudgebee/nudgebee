import { Page, Locator, expect } from "@playwright/test";
import { CommonLocators } from "../../GlobalLocators";
import { registerWelcomeTourAutoDismiss } from "../../utils/helpers";
import {
  ACCOUNT_SELECT_ID,
  AI_TOOLS_TAB_ID,
  BUDGETS_LIMITS_TAB_ELEMENT_ID,
  BUDGETS_LIMITS_TAB_NAME,
  CLUSTER_ACCOUNT,
  RCA_FORMAT_TAB_ELEMENT_ID,
  EMPTY_STATE_TITLE,
  OVERLAY_SEARCH_PLACEHOLDER,
  RCA_FORMAT_PATH,
  RCA_FORMAT_TAB_NAME,
  RCA_HEADER,
  RCA_SUBHEADER,
  REPLACE_CANCEL_TESTID,
  REPLACE_DIALOG_TITLE,
  REPLACE_LOAD_TESTID,
  SAVE_BUTTON,
  SAVE_BUTTON_TESTID,
  TEMPLATE_PICKER_LABEL,
  TEMPLATE_PICKER_TESTID,
} from "./rcaFormatConstants";

// Page object for Admin -> AI & Tools -> Postmortem Format (RCAFormatAdminTab.jsx + RCAFormatTab.jsx).
export class RCAFormatLocators extends CommonLocators {
  readonly aiToolsTab: Locator;
  readonly rcaFormatTab: Locator;
  readonly budgetsLimitsTab: Locator;

  readonly accountSelect: Locator;
  readonly emptyState: Locator;

  readonly rcaHeader: Locator;
  // Not named saveBtn: CommonLocators already uses that name for a different control.
  readonly saveChangesBtn: Locator;
  readonly editor: Locator;
  readonly editorFirstLine: Locator;

  readonly templatePickerBtn: Locator;
  readonly replaceDialog: Locator;
  readonly replaceCancelBtn: Locator;
  readonly replaceLoadBtn: Locator;
  readonly templateMenu: Locator;
  readonly templateMenuItems: Locator;

  readonly optionList: Locator;
  readonly optionSearch: Locator;

  readonly notificationsRegion: Locator;

  constructor(page: Page) {
    super(page);

    // Id-only: the sidebar flyout renders a second "AI & Tools" link, so role+name is ambiguous.
    this.aiToolsTab = page.locator(`#${AI_TOOLS_TAB_ID}`);

    // Not exact: some tab icons render an <img alt> that repeats the label in the accessible name.
    this.rcaFormatTab = page
      .getByRole("tab", { name: RCA_FORMAT_TAB_NAME })
      .or(page.locator(`#${RCA_FORMAT_TAB_ELEMENT_ID}`))
      .first();
    this.budgetsLimitsTab = page
      .getByRole("tab", { name: BUDGETS_LIMITS_TAB_NAME })
      .or(page.locator(`#${BUDGETS_LIMITS_TAB_ELEMENT_ID}`))
      .first();

    // Id-only: the trigger has no accessible name, and a page-wide fallback would hit the header's cluster picker first.
    this.accountSelect = page.locator(`#${ACCOUNT_SELECT_ID}`).first();

    // Filtered on its title because toasts share role="status".
    this.emptyState = page.getByRole("status").filter({ hasText: EMPTY_STATE_TITLE }).first();

    // The sub-tab label reads "Postmortem Format" too, so the header is anchored on the subheader it sits directly above.
    this.rcaHeader = page
      .getByText(RCA_SUBHEADER, { exact: true })
      .locator("xpath=preceding-sibling::*[1]")
      .and(page.getByText(RCA_HEADER, { exact: true }));

    this.saveChangesBtn = page
      .getByTestId(SAVE_BUTTON_TESTID)
      .or(page.getByRole("button", { name: SAVE_BUTTON, exact: true }))
      .first();

    // CodeMirror gets no id or testid, so its own contenteditable is the only handle.
    this.editor = page.locator(".cm-content").first();
    // Line 1 is always inside CodeMirror's rendered viewport, so it is a stable read of which template is loaded.
    this.editorFirstLine = this.editor.locator(".cm-line").first();

    this.templatePickerBtn = page
      .getByTestId(TEMPLATE_PICKER_TESTID)
      .or(page.getByRole("button", { name: TEMPLATE_PICKER_LABEL }))
      .first();

    // Matched on the modal title element, since the dialog body repeats words from the page.
    this.replaceDialog = page
      .getByRole("dialog")
      .filter({ has: page.locator("#alert-dialog-title").getByText(REPLACE_DIALOG_TITLE, { exact: true }) })
      .first();
    this.replaceCancelBtn = page
      .getByTestId(REPLACE_CANCEL_TESTID)
      .or(this.replaceDialog.getByRole("button", { name: "Cancel", exact: true }))
      .first();
    this.replaceLoadBtn = page
      .getByTestId(REPLACE_LOAD_TESTID)
      .or(this.replaceDialog.getByRole("button", { name: "Load template", exact: true }))
      .first();

    // MUI keeps a closed menu mounted, so :visible is what tells an open one apart.
    this.templateMenu = page.locator('[role="menu"]:visible').first();
    this.templateMenuItems = this.templateMenu.locator('[role="menuitem"]');

    // :visible keeps a closed but still mounted popover from matching.
    this.optionList = page.locator('[role="listbox"]:visible').first();
    this.optionSearch = this.optionList
      .getByPlaceholder(OVERLAY_SEARCH_PLACEHOLDER)
      .or(this.optionList.getByRole("textbox"))
      .first();

    // Matched by attribute: an open popover marks the rest of the app aria-hidden, hiding toasts from role queries.
    this.notificationsRegion = page.locator('[aria-label="Notifications"]');
  }

  async open(): Promise<void> {
    // Specs skip doFullLogin(), so the first-login tour would otherwise intercept clicks.
    await registerWelcomeTourAutoDismiss(this.page);
    await this.page.goto(RCA_FORMAT_PATH, { waitUntil: "domcontentloaded" });
    await this.waitForTabShell();
  }

  async waitForTabShell(): Promise<void> {
    await expect(this.aiToolsTab).toHaveAttribute("data-tab-selected", "true", { timeout: 120000 });
    await expect(this.rcaFormatTab).toHaveAttribute("aria-selected", "true", { timeout: 60000 });
    await this.accountSelect.waitFor({ state: "visible", timeout: 60000 });
  }

  async waitForEditorBody(): Promise<void> {
    await this.rcaHeader.waitFor({ state: "visible", timeout: 90000 });
    await this.editor.waitFor({ state: "visible", timeout: 90000 });
  }

  // Anchored on both ends because account labels share prefixes; getByRole("option", { name }) matches zero on these rows.
  option(label: string): Locator {
    return this.optionList
      .locator('[role="option"]')
      .filter({ hasText: new RegExp(`^${label.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}$`) })
      .first();
  }

  toastWithText(text: string | RegExp): Locator {
    return this.notificationsRegion
      .getByText(text)
      .or(this.page.locator('[role="status"], [role="alert"]').filter({ hasText: text }))
      .first();
  }

  // ds/Select shows group headers only with two or more providers, so both the flat and grouped lists are handled.
  async openAccountOptions(): Promise<void> {
    const headers = this.optionList.locator('[role="button"]');
    const options = this.optionList.locator('[role="option"]');

    // The popover can open on skeleton rows or close itself when the account fetch lands, so it is reopened until rows exist.
    await expect(async () => {
      if (!(await this.optionList.isVisible())) await this.accountSelect.click();
      await this.optionList.waitFor({ state: "visible", timeout: 10000 });
      await expect
        .poll(async () => (await headers.count()) + (await options.count()), {
          timeout: 15000,
          message: "the account picker listed neither a group header nor an account",
        })
        .toBeGreaterThan(0);
    }).toPass({ timeout: 90000, intervals: [1000, 2000, 3000] });

    if ((await headers.count()) === 0) {
      await options.first().waitFor({ state: "visible", timeout: 30000 });
      return;
    }

    const headerCount = await headers.count();
    for (let i = 0; i < headerCount; i += 1) {
      // Headers toggle, so stop as soon as an option is reachable.
      if (await options.first().isVisible()) break;
      await headers.nth(i).click();
      // An empty group is a normal branch, so a short probe moves the loop on instead of failing.
      await options.first().waitFor({ state: "visible", timeout: 2000 }).catch(() => {});
    }

    await options.first().waitFor({ state: "visible", timeout: 30000 });
  }

  async accountOptionLabels(): Promise<string[]> {
    await this.openAccountOptions();
    const labels = await this.optionList.locator('[role="option"]').allInnerTexts();
    await this.page.keyboard.press("Escape");
    // A popover left open would swallow the caller's next click on the trigger.
    await this.optionList.waitFor({ state: "hidden", timeout: 30000 });
    return labels.map((label) => label.trim()).filter((label) => label.length > 0);
  }

  async chooseAccount(label: string): Promise<void> {
    await this.openAccountOptions();
    // Searching expands every group, so an account inside a collapsed provider group is reachable too.
    await this.optionSearch.fill(label);
    await this.option(label).click();
    await expect(this.accountSelect).toContainText(label, { timeout: 30000 });
    await this.waitForEditorBody();
  }

  // getByRole("menuitem", { name }) matches zero on these nested-span rows, so the item id leads.
  templateItem(itemId: string, label: string): Locator {
    return this.page
      .locator(`[role="menuitem"]#${itemId}:visible`)
      .or(this.page.locator('[role="menuitem"]:visible').filter({ hasText: label }))
      .first();
  }

  async openTemplateMenu(): Promise<void> {
    await expect(this.templatePickerBtn).toBeEnabled({ timeout: 60000 });
    await this.templatePickerBtn.click();
    await expect(this.templateMenu).toBeVisible({ timeout: 30000 });
  }

  async pickTemplate(itemId: string, label: string): Promise<void> {
    await this.openTemplateMenu();
    await this.templateItem(itemId, label).click();
  }

  async chooseClusterAccount(): Promise<string> {
    if (!CLUSTER_ACCOUNT) throw new Error("CLUSTER is not set in the .env file for this environment");
    await this.chooseAccount(CLUSTER_ACCOUNT);
    return CLUSTER_ACCOUNT;
  }
}
