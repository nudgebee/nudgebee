import { test, expect, Page } from "@playwright/test";
import {
  navigateToIntegrationsPage,
  saveAndHandleAlreadyExists,
  isIntegrationPresent,
  deleteIntegration,
  disableIntegration,
  enableIntegration,
  selectAccountFromDropdown,
  testConnection,
} from "./util";
import { IntegrationLocators } from "./IntegrationLocators";

const clusterName = process.env.CLUSTER ?? process.env.CLUSTER_NAME ?? "";

const requiredEnv = ["MCP_INTEGRATION_CONFIG_NAME", "MCP_URL"];
const missingEnv = requiredEnv.filter((key) => !process.env[key]);
const configName = process.env.MCP_INTEGRATION_CONFIG_NAME!;

// MCP's section card is only revealed after searching for it, so opening its
// list page needs the search step before the card click.
async function openMcpList(page: Page, locators: IntegrationLocators): Promise<void> {
  const searchToggle = page.locator("#search-toggle-button");
  const isToggleVisible = await searchToggle.isVisible({ timeout: 3000 }).catch(() => false);
  if (isToggleVisible) {
    await searchToggle.click();
  }

  const searchInput = page
    .locator("#search-input-text")
    .or(page.getByPlaceholder("Search integrations..."))
    .first();
  await expect(searchInput).toBeVisible({ timeout: 10000 });
  await searchInput.fill("mcp");

  await locators.mcpBtn.waitFor({ state: "visible", timeout: 10000 });
  await locators.mcpBtn.click();
}

test.describe.serial("MCP Account Integration", () => {
  let integrationExists = false;

  test("Check if MCP integration exists", { tag: ["@test", "@oss", "@regression", "@functional"] }, async ({ page }) => {
    test.skip(
      missingEnv.length > 0,
      `Missing required env vars: ${missingEnv.join(", ")} — add them to the E2E_TEST_ENV secret`,
    );
    const locators = await navigateToIntegrationsPage(page);
    integrationExists = await isIntegrationPresent(page, {
      openList: () => openMcpList(page, locators),
      configName,
      serviceName: "MCP",
      statusFilterId: "mcp-status-filter",
    });
  });

  test("Delete MCP integration if present", { tag: ["@test", "@oss", "@regression", "@functional", "@crud"] }, async ({ page }) => {
    test.skip(
      missingEnv.length > 0,
      `Missing required env vars: ${missingEnv.join(", ")} — add them to the E2E_TEST_ENV secret`,
    );
    test.skip(!integrationExists, "MCP integration not present — nothing to delete");
    const locators = await navigateToIntegrationsPage(page);
    await deleteIntegration(page, {
      openList: () => openMcpList(page, locators),
      configName,
      serviceName: "MCP",
      statusFilterId: "mcp-status-filter",
    });
  });

  test("Add MCP Account Integration", { tag: ["@test", "@oss", "@regression", "@functional", "@crud", "@quarantine"] }, async ({ page }) => {
    test.skip(
      missingEnv.length > 0,
      `Missing required env vars: ${missingEnv.join(", ")} — add them to the E2E_TEST_ENV secret`,
    );
    const locators = await navigateToIntegrationsPage(page);

    await openMcpList(page, locators);

    await locators.addMcpAccountBtn.waitFor({ state: "visible", timeout: 10000 });
    await locators.addMcpAccountBtn.click();

    await locators.mcpConfigNameInput.waitFor({ state: "visible", timeout: 10000 });
    await locators.mcpConfigNameInput.fill(configName);

    await locators.mcpAccountIdDropdown.waitFor({ state: "visible", timeout: 10000 });
    await selectAccountFromDropdown(page, locators.mcpAccountIdDropdown, clusterName);

    await locators.mcpUrlInput.waitFor({ state: "visible", timeout: 10000 });
    await locators.mcpUrlInput.fill(process.env.MCP_URL!);

    if (process.env.MCP_LLM_INSTRUCTIONS) {
      await locators.mcpLlmInstructionsInput.waitFor({ state: "visible", timeout: 10000 });
      await locators.mcpLlmInstructionsInput.fill(process.env.MCP_LLM_INSTRUCTIONS);
    }

    // MCP's schema is `testable`, so the Save button (id="create-integration-acc",
    // shared across all integration types) stays disabled until Test Connection
    // succeeds — see IntegrationDynamicFormModal.jsx's connectionVerified gate.
    const connected = await testConnection(page, {
      testConnectionBtn: locators.mcpTestConnectionBtn,
      successToast: locators.mcpTestConnectionSuccessToast,
      serviceName: "MCP",
      saveBtn: locators.saveBtn,
      operationNames: ["TestIntegrationConnectionConfig"],
      skipOnBackendError: true,
      checkDataErrors: true,
    });
    if (!connected) return;

    await saveAndHandleAlreadyExists(page, {
      saveBtn: locators.saveBtn,
      successToast: locators.mcpSuccessToast,
      testName: "Add MCP Account Integration",
      operationNames: ["AddIntegrations"],
      ignoreErrorMessages: [`integration config name '${configName}' already exists`],
      onSuccess: async () => {
        await expect(locators.getIntegrationByName(configName)).toBeVisible();
      },
    });
  });

  test("Disable MCP integration", { tag: ["@test", "@oss", "@regression", "@functional", "@crud"] }, async ({ page }) => {
    test.skip(
      missingEnv.length > 0,
      `Missing required env vars: ${missingEnv.join(", ")} — add them to the E2E_TEST_ENV secret`,
    );
    const locators = await navigateToIntegrationsPage(page);
    await openMcpList(page, locators);
    await disableIntegration(page, { configName, serviceName: "MCP" });
  });

  test("Enable MCP integration", { tag: ["@test", "@oss", "@regression", "@functional", "@crud"] }, async ({ page }) => {
    test.skip(
      missingEnv.length > 0,
      `Missing required env vars: ${missingEnv.join(", ")} — add them to the E2E_TEST_ENV secret`,
    );
    const locators = await navigateToIntegrationsPage(page);
    await openMcpList(page, locators);
    await enableIntegration(page, {
      configName,
      serviceName: "MCP",
      statusFilterId: "mcp-status-filter",
    });
  });
});
