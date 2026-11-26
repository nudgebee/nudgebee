import { clickSidenavRail } from "../../utils/helpers";
import { expect, Page, Locator } from "@playwright/test";
import { LoginPage } from "../../../pages/LoginPage";
import { IntegrationLocators } from "./IntegrationLocators";
import { waitForGraphQLAndValidate } from "../../utils/GraphQLNetworkWatcher";
import { notifyIntegrationMissingOnce } from "../../utils/IntegrationStatusCache";

export function getGcpServiceAccountKey(): string {
  const raw = process.env.GCP_SERVICE_ACCOUNT_KEY?.trim();
  if (!raw) {
    throw new Error("GCP_SERVICE_ACCOUNT_KEY is not set — add it to the E2E_DEV_ENV/E2E_TEST_ENV secret");
  }

  // A key joined onto one line as plain JSON (local .env) is as good as base64 (CI secret): parse it as is first, then fall back to base64.
  let parsed: Record<string, unknown>;
  try {
    parsed = JSON.parse(raw);
  } catch {
    try {
      parsed = JSON.parse(Buffer.from(raw, "base64").toString("utf8"));
    } catch {
      throw new Error(
        "GCP_SERVICE_ACCOUNT_KEY is neither one-line JSON nor base64-encoded JSON. Store the service-account key JSON " +
          "on one line, or as base64 (e.g. `base64 -w 0 key.json`), in the E2E_DEV_ENV/E2E_TEST_ENV secret — a raw multi-line " +
          "value gets truncated when the workflow exports .env.dev into $GITHUB_ENV line by line.",
      );
    }
  }

  if (parsed.type !== "service_account" || !parsed.project_id || !parsed.private_key || !parsed.client_email) {
    throw new Error("GCP_SERVICE_ACCOUNT_KEY decoded but is missing required service_account fields");
  }

  return JSON.stringify(parsed);
}

async function navigateToAdminIntegrationsPage(page: Page, locators: IntegrationLocators): Promise<void> {
  await locators.adminBtn.waitFor({ state: "visible" });
  await clickSidenavRail(locators.adminBtn);

  const tabVisible = await locators.integrationsTab
    .waitFor({ state: "visible", timeout: 15000 })
    .then(() => true)
    .catch(() => false);

  if (!tabVisible) {
    console.log("Admin nav click did not navigate — falling back to direct URL");
    await page.goto(`${process.env.BASE_URL}/user-management`);
    await locators.integrationsTab.waitFor({ state: "visible", timeout: 20000 });
  }

  await locators.integrationsTab.click();
}

async function loginAndGoToIntegrations(page: Page): Promise<IntegrationLocators> {
  const loginPage = new LoginPage(page);
  const locators = new IntegrationLocators(page);
  await loginPage.doFullLogin();
  await navigateToAdminIntegrationsPage(page, locators);
  return locators;
}

export async function navigateToCloudTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.kubernetestcloudTab).toBeVisible({ timeout: 15000 });
  await locators.kubernetestcloudTab.click();
  return locators;
}

export async function navigateToCicdTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.cicdTab).toBeVisible({ timeout: 15000 });
  await locators.cicdTab.click();
  return locators;
}

export async function navigateToDatabaseTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.databaseTab).toBeVisible({ timeout: 15000 });
  await locators.databaseTab.click();
  return locators;
}

export async function navigateToDocsTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.docsTab).toBeVisible({ timeout: 15000 });
  await locators.docsTab.click();
  return locators;
}

export async function navigateToInMemoryTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.inmemoryTab).toBeVisible({ timeout: 15000 });
  await locators.inmemoryTab.click();
  return locators;
}

export async function navigateToMessagingQueueTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.messagingQueueTab).toBeVisible({ timeout: 15000 });
  await locators.messagingQueueTab.click();
  return locators;
}

export async function navigateToServersTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.serversTab).toBeVisible({ timeout: 15000 });
  await locators.serversTab.click();
  return locators;
}

export async function navigateToMessagingTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.messagingTab).toBeVisible({ timeout: 15000 });
  await locators.messagingTab.click();
  return locators;
}

export async function navigateToTicketingTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.ticketingTab).toBeVisible({ timeout: 15000 });
  await locators.ticketingTab.click();
  return locators;
}

export async function navigateToReposTab(page: Page): Promise<IntegrationLocators> {
  const locators = await loginAndGoToIntegrations(page);
  await expect(locators.reposTab).toBeVisible({ timeout: 15000 });
  await locators.reposTab.click();
  return locators;
}

export async function navigateToIntegrationsPage(page: Page): Promise<IntegrationLocators> {
  return loginAndGoToIntegrations(page);
}

// The dropdown only renders a search box for longer option lists, and a grouped
// list arrives with every group collapsed — so the option may be absent from the
// DOM entirely. Search when the box is there; otherwise open groups until the
// account shows up. Never assume which of the two the dropdown gives us.
export async function selectAccountFromDropdown(
  page: Page,
  dropdown: Locator,
  accountName: string,
): Promise<void> {
  // The account field sits low in the form, so on the 720px test window the panel
  // opens at the bottom edge and a group opened inside it grows downward, out of
  // view, inside a panel that clips its overflow — Playwright then cannot scroll the
  // option into reach. Lift the trigger to the top of the form before opening.
  await dropdown.evaluate((el) => el.scrollIntoView({ block: "start" }));
  await dropdown.click();
  const panel = page.locator(".MuiPopover-paper").last();
  await expect(panel).toBeVisible({ timeout: 10000 });

  const option = page
    .locator('[role="option"]')
    .filter({ hasText: new RegExp(`^${accountName}$`) })
    .first();

  // Options are fetched, so the panel renders a skeleton first. Wait for it to
  // settle into one shape or the other before deciding which one we got.
  const search = page.getByPlaceholder("Search...").first();
  await expect(
    search.or(panel.locator('[role="button"], [role="option"]')).first(),
  ).toBeVisible({ timeout: 10000 });

  if (await search.isVisible()) {
    // Searching force-opens every group that matched, so the option renders.
    await search.fill(accountName);
  } else if (!(await option.isVisible().catch(() => false))) {
    // Group headers are the only role=button in the panel while all groups are
    // collapsed, so read their names first, then open them one at a time.
    const headers = panel.locator('[role="button"]');
    const groupNames: string[] = [];
    for (let i = 0; i < (await headers.count()); i++) {
      groupNames.push((await headers.nth(i).innerText()).trim());
    }
    for (const groupName of groupNames) {
      await panel
        .locator('[role="button"]')
        .filter({ hasText: groupName })
        .first()
        .click()
        .catch(() => {});
      if (await option.isVisible().catch(() => false)) break;
    }
  }

  await expect(option).toBeVisible({ timeout: 10000 });
  // On some runner screens the expanded list reaches past the window, where Playwright refuses the click ("outside of the viewport"); the option also takes a plain click event, which picks the same account.
  await option.click({ timeout: 2000 }).catch(() => option.dispatchEvent("click"));
  await expect(option).toHaveAttribute("aria-selected", "true");
  await dropdown.press("Escape");
}

/**
 * Returns true if connection test succeeded (save can proceed).
 * Returns false if backend was unreachable / timed out (skipOnBackendError: true).
 * Throws if connection test explicitly failed and skipOnBackendError is false (default).
 *
 * When skipOnBackendError: true — the watcher still validates the operation and fires
 * a Slack alert on data-level errors (success:false), but the throw is caught so the
 * test continues. This gives accurate Slack alerts without failing the test for known
 * backend issues.
 */
export async function testConnection(
  page: Page,
  {
    testConnectionBtn,
    successToast,
    serviceName,
    saveBtn,
    operationNames = [],
    timeout = 40000,
    skipOnBackendError = false,
    checkDataErrors = false,
  }: {
    testConnectionBtn: Locator;
    successToast: Locator;
    serviceName: string;
    saveBtn: Locator;
    operationNames?: string[];
    timeout?: number;
    skipOnBackendError?: boolean;
    checkDataErrors?: boolean;
  },
): Promise<boolean> {
  const errorToast = page.locator(
    '[role="alert"].MuiAlert-filledError, [role="alert"].MuiAlert-standardError, .toast-error',
  ).first();

  let succeeded = false;

  // Abort signal: resolves when watcher detects a targeted failure, so the
  // toast wait exits early instead of running to the full timeout.
  let resolveAbort!: () => void;
  const abortPromise = new Promise<void>(resolve => { resolveAbort = resolve; });

  const runWatcher = async () => {
    await waitForGraphQLAndValidate(
      page,
      async () => {
        await testConnectionBtn.click();

        let abortedEarly = false;
        const appeared = await Promise.race([
          successToast
            .or(errorToast)
            .first()
            .waitFor({ state: "visible", timeout })
            .then(() => true)
            .catch(() => false),
          abortPromise.then(() => { abortedEarly = true; return false; }),
        ]);

        if (!appeared || abortedEarly) {
          if (skipOnBackendError) {
            const reason = abortedEarly
              ? "API failure detected by GraphQL watcher"
              : `no toast within ${timeout / 1000}s (backend unreachable or slow)`;
            console.warn(`⚠️  ${serviceName} test connection — ${reason}. Skipping save.`);
            return;
          }
          // abortedEarly: the watcher already captured + logged a targeted API failure — surface that, not a misleading "no toast" timeout.
          throw new Error(
            abortedEarly
              ? `${serviceName} test connection failed — GraphQL watcher detected an API failure (see the logged data-level error above)`
              : `Neither success nor error toast appeared within ${timeout / 1000}s`,
          );
        }

        if (await successToast.isVisible()) {
          console.log(`Test connection SUCCESS: ${await successToast.innerText().catch(() => `${serviceName} connection successful`)}`);
          await expect(saveBtn).toBeEnabled();
          succeeded = true;
        } else if (await errorToast.isVisible()) {
          const errorText = (await errorToast.innerText().catch(() => "Unknown error")).trim();
          if (skipOnBackendError) {
            console.warn(`⚠️  ${serviceName} test connection error (treating as backend issue): ${errorText}. Skipping save.`);
          } else {
            console.error(`Test connection FAILED: ${errorText}`);
            throw new Error(`${serviceName} test connection failed: ${errorText}`);
          }
        }
      },
      {
        testName: `${serviceName} - Test Connection`,
        operationNames,
        checkDataErrors,
        onTargetedFailure: () => resolveAbort(),
      },
    );
  };

  if (skipOnBackendError) {
    // Let the watcher capture + alert on real errors, but don't propagate the throw
    // so the test can skip save gracefully instead of failing.
    try {
      await runWatcher();
    } catch (e) {
      console.warn(`⚠️  ${serviceName} - GraphQL watcher reported an issue (skipOnBackendError=true): ${e}`);
      return false;
    }
  } else {
    await runWatcher();
  }

  return succeeded;
}

// The row with a cell holding exactly `configName`: hasText alone is a case-insensitive substring match, so "MCP-test" also hit an agent-made "pw-mcp-test" row that has no menu.
function configRow(page: Page, configName: string): Locator {
  const escaped = configName.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return page
    .locator("tbody tr")
    .filter({ has: page.locator("td").filter({ hasText: new RegExp(`^\\s*${escaped}\\s*$`) }) })
    .first();
}

/** Returns true if a config row named `configName` is visible in the table. */
async function isRowVisible(page: Page, configName: string, timeout = 8000): Promise<boolean> {
  return configRow(page, configName)
    .waitFor({ state: "visible", timeout })
    .then(() => true)
    .catch(() => false);
}

// Filters the list to `configName` via the "Enter Name" search box so the target row lands on page 1 — row helpers only scan the visible page, so a row on a later page is otherwise missed. No-op when the box is absent.
async function filterListByName(page: Page, configName: string): Promise<void> {
  const search = page.getByPlaceholder("Enter Name").first();
  // Wait for the box to render — disable/enable call this before the list finishes loading; an instant check would skip filtering.
  const appeared = await search
    .waitFor({ state: "visible", timeout: 10000 })
    .then(() => true)
    .catch(() => false);
  if (!appeared) return;
  const refetch = page
    .waitForResponse(
      (r) => r.url().includes("/api/graphql") && !!r.request().postData()?.includes("ListIntegrations"),
      { timeout: 8000 },
    )
    .catch(() => null);
  await search.fill(configName);
  // The box filters on submit, not keystroke — Enter triggers the ListIntegrations refetch.
  await search.press("Enter");
  await refetch;
}

/**
 * Opens an integration's list page (via the caller-supplied `openList`), clears
 * the status filter so BOTH enabled and disabled configs are listed, and returns
 * whether a config named `configName` exists.
 *
 * Showing all statuses matters for idempotency: a config left disabled by a prior
 * run (e.g. an enable step that failed) must still be detected so the delete step
 * can clean it up before re-adding — otherwise the re-add no-ops on "already
 * exists" and the config stays disabled.
 *
 * `openList` performs the navigation to the list — usually a single section-card
 * click, but MCP needs a search step first, so it is injected rather than
 * hard-coded here. `statusFilterId` is the ListIntegrations status-filter id —
 * `${integrationName}-status-filter`.
 */
export async function isIntegrationPresent(
  page: Page,
  {
    openList,
    configName,
    serviceName,
    statusFilterId,
  }: { openList: () => Promise<void>; configName: string; serviceName: string; statusFilterId: string },
): Promise<boolean> {
  // Opening the list fires the ListIntegrations query — validate it so the
  // presence-check step also carries GraphQL network validation.
  await waitForGraphQLAndValidate(
    page,
    async () => {
      await openList();
    },
    {
      testName: `Check ${serviceName} Integration Exists`,
      operationNames: ["ListIntegrations"],
      checkDataErrors: true,
    },
  );

  await showAllStatuses(page, statusFilterId);
  await filterListByName(page, configName);
  const hit = await isRowVisible(page, configName);
  console.log(`${serviceName} integration "${configName}" present: ${hit}`);
  return hit;
}

// For an integration an account can hold only one of (Confluence): the config already on `accountName`, whatever it is called. Call it on the list isIntegrationPresent just filtered; the caller adopts the returned name so delete, add, edit and disable act on the real row instead of tripping over a name the account never had.
export async function findConfigNameOnAccount(
  page: Page,
  { serviceName, accountName }: { serviceName: string; accountName: string },
): Promise<string | null> {
  await filterListByName(page, "");
  // configRow matches any cell holding exactly the text, so the Account column finds the row as well as the Name column does.
  const row = configRow(page, accountName);
  // An account with no integration yet is the normal case, so a missing row must come back as null, not throw.
  const found = await row
    .waitFor({ state: "visible", timeout: 8000 })
    .then(() => true)
    .catch(() => false);
  if (!found) {
    console.log(`${serviceName}: the account has no integration yet`);
    return null;
  }
  const name = (await row.locator("td").first().innerText({ timeout: 5000 })).trim();
  console.log(`${serviceName}: the account already has an integration, adopting its name`);
  return name;
}

// A tolerated "already exists" can turn a save into a silent no-op, so after an Add the integration must be on the list: under its own name, or as the one this account is allowed to hold.
export async function expectIntegrationStored(
  page: Page,
  {
    openList,
    configName,
    serviceName,
    statusFilterId,
    accountName,
  }: { openList: () => Promise<void>; configName: string; serviceName: string; statusFilterId: string; accountName: string },
): Promise<void> {
  const present = await isIntegrationPresent(page, { openList, configName, serviceName, statusFilterId });
  if (present) return;
  const onAccount = await findConfigNameOnAccount(page, { serviceName, accountName });
  expect(onAccount, `${serviceName}: the Add finished but the integration is not on the list, so nothing was stored`).not.toBeNull();
}

/**
 * Live presence check for a config that the suite expects to exist (created by
 * the Add step) — used to gate Disable/Enable. Returns whether the row exists;
 * when it doesn't, fires a SINGLE consolidated `@qa` Slack alert per integration
 * per run (deduped in-memory, so Disable + Enable don't each post a message).
 *
 * The caller is expected to `test.skip(!present, "<Service> integration is not
 * Active — Slack notification sent")` so SlackReporter suppresses the per-test
 * skip spam (its reason matches `/integration is not Active/i`), leaving exactly
 * the one alert this posts.
 *
 * `integrationKey` is the dedup key (lowercase integration name, e.g.
 * "confluence"); presence itself is never cached — it's re-checked every call —
 * because the config is created/deleted within the run.
 */
export async function ensureIntegrationPresent(
  page: Page,
  {
    openList,
    configName,
    serviceName,
    statusFilterId,
    integrationKey,
  }: {
    openList: () => Promise<void>;
    configName: string;
    serviceName: string;
    statusFilterId: string;
    integrationKey: string;
  },
): Promise<boolean> {
  const present = await isIntegrationPresent(page, { openList, configName, serviceName, statusFilterId });
  if (!present) {
    await notifyIntegrationMissingOnce(integrationKey, {
      displayName: serviceName,
      statusLabel: "Not Available",
    });
  }
  return present;
}

/**
 * Deletes the config named `configName` via the row kebab → Delete → confirm
 * flow, validating the DeleteIntegrationConfig mutation. Opens the list via
 * `openList` and clears the status filter so a leftover config of any status —
 * enabled or disabled — is located and deleted.
 *
 * `statusFilterId` is the ListIntegrations status-filter id — `${integrationName}-status-filter`.
 */
/**
 * Opens a config row's kebab ("More actions") menu and clicks the `itemName`
 * menu item. The menu is a portaled MUI Menu whose items mount while it animates
 * open, so Playwright can see the item as attached-but-not-yet-"visible" — a
 * plain click then waits out its timeout. Waiting for the item to be ATTACHED
 * and firing the React onClick via `dispatchEvent` clicks it regardless of the
 * open animation; the menu unmounting (item detached) confirms it registered.
 *
 * Items are located by their stable `id` (`delete` / `disable` / `enable` /
 * `edit`), NOT by role+name: the DS DropdownMenu renders each item's label in a
 * nested span, so the `menuitem`'s accessible name is empty and
 * `getByRole("menuitem", { name })` never matches. Every row's menu stays
 * mounted at once (so `#id` matches one item per row), so the selector is scoped
 * to `:visible` — only the currently-open row's item is visible.
 */
async function clickRowMenuItem(page: Page, row: Locator, itemName: string): Promise<void> {
  const menuItem = page.locator(`[role="menuitem"]#${itemName.toLowerCase()}:visible`);
  for (let attempt = 0; attempt < 4; attempt++) {
    await row.getByRole("button", { name: "More actions" }).click();
    const attached = await menuItem
      .waitFor({ state: "attached", timeout: 4000 })
      .then(() => true)
      .catch(() => false);
    if (attached) {
      await menuItem.dispatchEvent("click").catch(() => {});
      const registered = await menuItem
        .waitFor({ state: "detached", timeout: 3000 })
        .then(() => true)
        .catch(() => false);
      if (registered) return;
    }
    await page.keyboard.press("Escape").catch(() => {});
  }
  await row.getByRole("button", { name: "More actions" }).click();
  await menuItem.waitFor({ state: "attached", timeout: 5000 });
  await menuItem.dispatchEvent("click");
}

export async function deleteIntegration(
  page: Page,
  {
    openList,
    configName,
    serviceName,
    statusFilterId,
  }: { openList: () => Promise<void>; configName: string; serviceName: string; statusFilterId: string },
): Promise<void> {
  await openList();
  await showAllStatuses(page, statusFilterId);
  await filterListByName(page, configName);

  const row = configRow(page, configName);
  await row.waitFor({ state: "visible", timeout: 10000 });

  await clickRowMenuItem(page, row, "Delete");

  const successToast = page.getByText("Deleted the", { exact: false }).first();

  await waitForGraphQLAndValidate(
    page,
    async () => {
      await page
        .getByRole("dialog")
        .getByRole("button", { name: "Delete", exact: true })
        .click();
      await successToast.waitFor({ state: "visible", timeout: 30000 });
    },
    {
      testName: `Delete ${serviceName} Integration`,
      operationNames: ["DeleteIntegrationConfig"],
      checkDataErrors: true,
    },
  );

  console.log(`Deleted ${serviceName} integration "${configName}"`);
}

// Opens the config row's "Edit" dialog (prefilled, Save button reads "Update") and
// leaves it open — callers fill/change fields themselves, then submit via
// saveAndHandleAlreadyExists using locators.saveBtn (same #create-integration-acc id).
export async function openEditIntegration(
  page: Page,
  {
    openList,
    configName,
    serviceName,
    statusFilterId,
  }: { openList: () => Promise<void>; configName: string; serviceName: string; statusFilterId: string },
): Promise<void> {
  await openList();
  await showAllStatuses(page, statusFilterId);
  await filterListByName(page, configName);

  const row = configRow(page, configName);
  await row.waitFor({ state: "visible", timeout: 10000 });

  await clickRowMenuItem(page, row, "Edit");
  await page.getByRole("dialog").waitFor({ state: "visible", timeout: 10000 });

  console.log(`Opened edit dialog for ${serviceName} integration "${configName}"`);
}

/**
 * Runs a status-change action ("Disable" or "Enable") on the config row named
 * `configName` from its currently-open list page: row kebab → <action> menu
 * item → confirm dialog, validating the UpdateIntegrationConfig mutation.
 * Assumes the row is visible under the current status filter.
 */
async function changeRowStatus(
  page: Page,
  {
    configName,
    action,
    serviceName,
  }: { configName: string; action: "Disable" | "Enable"; serviceName: string },
): Promise<void> {
  await filterListByName(page, configName);
  const row = configRow(page, configName);
  await row.waitFor({ state: "visible", timeout: 10000 });

  await clickRowMenuItem(page, row, action);

  // Success toast: "Disabled the <name> subscription" / "Enabled the ...".
  const toast = page.getByText(`${action}d the`, { exact: false }).first();

  await waitForGraphQLAndValidate(
    page,
    async () => {
      await page
        .getByRole("dialog")
        .getByRole("button", { name: action, exact: true })
        .click();
      await toast.waitFor({ state: "visible", timeout: 15000 });
    },
    {
      testName: `${action} ${serviceName} Integration`,
      operationNames: ["UpdateIntegrationConfig"],
      checkDataErrors: true,
    },
  );

  console.log(`${action}d ${serviceName} integration "${configName}"`);
}

/**
 * Clears the ListIntegrations status filter (default "Enabled") so the table
 * lists configs of EVERY status — enabled and disabled together. Replaces
 * toggling the filter between "Enabled" and "Disabled": switching options in the
 * popover was flaky (the open popover's backdrop swallowed the retry click), and
 * every caller only needs to find a config regardless of its status.
 *
 * The trigger shows a clear-X while a value is selected; clicking it resets the
 * filter to no status (`status: undefined` → all rows). Idempotent — a no-op
 * once already cleared.
 *
 * `statusFilterId` is the filter's id — `${integrationName}-status-filter`.
 */
async function showAllStatuses(page: Page, statusFilterId: string): Promise<void> {
  const trigger = page.locator(`#auto-complete-${statusFilterId}`);
  // The filter bar is not rendered at all when the tenant has no configs for this
  // integration — the list page swaps it for a "connect your first account" prompt.
  // That IS the answer this helper's callers want ("nothing to find here"), so race
  // the two outcomes and return as soon as the prompt wins. Waiting on the filter
  // alone would burn the full timeout on every not-yet-connected integration.
  // ListIntegrations ids both controls off the integration name, so the prompt's id
  // is the filter's with the suffix swapped — no glob, and no coupling to the other
  // listing pages this helper never visits.
  const emptyPrompt = page.locator(`#${statusFilterId.replace(/-status-filter$/, "")}-no-accounts`);
  await expect(trigger.or(emptyPrompt)).toBeVisible({ timeout: 10000 });
  if (!(await trigger.isVisible())) {
    return;
  }
  const clearIcon = trigger.locator("svg").last();

  for (let attempt = 0; attempt < 4; attempt++) {
    const text = (await trigger.innerText().catch(() => "")).trim();
    if (!/Enabled|Disabled/.test(text)) break;
    // Clearing refetches ListIntegrations with all statuses; wait for that
    // response so the table has finished re-rendering before callers interact
    // with a row — otherwise a menu opened mid-refetch is remounted shut.
    const refetch = page
      .waitForResponse(
        (r) => r.url().includes("/api/graphql") && !!r.request().postData()?.includes("ListIntegrations"),
        { timeout: 8000 },
      )
      .catch(() => null);
    await clearIcon.click({ force: true }).catch(() => {});
    await refetch;
    try {
      await expect(trigger).not.toContainText(/Enabled|Disabled/, { timeout: 2000 });
      return;
    } catch {
      // clear didn't register — retry
    }
  }
}

/**
 * Disables the config named `configName` via its row three-dot menu, validating
 * the UpdateIntegrationConfig mutation. Assumes the caller has already opened the
 * list page and the row is present under the default "Enabled" filter.
 */
export async function disableIntegration(
  page: Page,
  { configName, serviceName }: { configName: string; serviceName: string },
): Promise<void> {
  await changeRowStatus(page, { configName, action: "Disable", serviceName });
}

/**
 * Enables the config named `configName`: clears the status filter so the
 * disabled config is listed, then enables it via its row three-dot menu —
 * validating the UpdateIntegrationConfig mutation. Assumes the caller has already
 * opened the list page.
 *
 * `statusFilterId` is the ListIntegrations status-filter id — `${integrationName}-status-filter`.
 */
export async function enableIntegration(
  page: Page,
  {
    configName,
    serviceName,
    statusFilterId,
  }: { configName: string; serviceName: string; statusFilterId: string },
): Promise<void> {
  await showAllStatuses(page, statusFilterId);
  await changeRowStatus(page, { configName, action: "Enable", serviceName });
}

export async function saveAndHandleAlreadyExists(
  page: Page,
  {
    saveBtn,
    successToast,
    testName,
    operationNames = ["AddIntegrations"],
    ignoreErrorMessages = [],
    onSuccess,
    inlineError,
  }: {
    saveBtn: Locator;
    successToast: Locator;
    testName: string;
    operationNames?: string[];
    ignoreErrorMessages?: string[];
    onSuccess?: () => Promise<void>;
    inlineError?: Locator;
  },
): Promise<void> {
  const errorToast = page.locator(
    '[role="alert"].MuiAlert-filledError, [role="alert"].MuiAlert-standardError, .toast-error',
  ).first();

  await waitForGraphQLAndValidate(
    page,
    async () => {
      await saveBtn.click();

      if (inlineError) {
        const inlineAppeared = await inlineError
          .waitFor({ state: "visible", timeout: 2000 })
          .then(() => true)
          .catch(() => false);
        if (inlineAppeared) {
          const trimmed = (await inlineError.innerText().catch(() => "Unknown error")).trim();
          const isDuplicate = trimmed.includes("already exists") || trimmed.includes("already has");
          if (isDuplicate) {
            console.log("ALREADY_EXISTS (inline):", trimmed);
            return;
          }
          throw new Error(`Account creation failed (inline): ${trimmed}`);
        }
      }

      const toastAppeared = await successToast
        .or(errorToast)
        .first()
        .waitFor({ state: "visible", timeout: 10000 })
        .then(() => true)
        .catch(() => false);

      if (!toastAppeared) {
        // A caller tolerating duplicates (ignoreErrorMessages set) accepts a silent no-op; otherwise a missing snackbar means the save never succeeded.
        if (ignoreErrorMessages.length > 0) {
          console.log(`${testName}: No toast appeared after save — likely duplicate ignored by backend`);
          return;
        }
        throw new Error(`${testName}: expected a success snackbar after save, but none appeared`);
      }

      if (await successToast.isVisible()) {
        const toastText = await successToast.innerText().catch(() => "Success");
        console.log("SUCCESS:", toastText);
        if (onSuccess) await onSuccess();
      } else if (await errorToast.isVisible()) {
        const trimmed = (await errorToast.innerText().catch(() => "Unknown error")).trim();
        const isDuplicate = trimmed.includes("already exists") || trimmed.includes("already has");
        if (isDuplicate) {
          console.log("ALREADY_EXISTS:", trimmed);
        } else {
          console.error("FAILED:", trimmed);
          throw new Error(`Account creation failed: ${trimmed}`);
        }
      }
    },
    { testName, operationNames: inlineError ? [] : operationNames, ignoreErrorMessages },
  );
}

