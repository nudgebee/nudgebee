import { Page, Locator, expect } from "@playwright/test";
import { registerWelcomeTourAutoDismiss } from "../../utils/helpers";

/**
 * Page object for Admin → Roles (dynamic RBAC / custom roles).
 *
 * LOCATOR POLICY — this suite runs against a DEPLOYED environment (BASE_URL),
 * not against the branch under review. So a locator may only depend on DOM that
 * is already live in the target environment; anything that relies on a
 * not-yet-deployed component change will fail every PR run until it ships.
 *
 * Concretely: `ds/Input` and `ds/Checkbox` historically dropped `data-testid`
 * (fixed prop destructure, no rest spread). Both now forward it, but the
 * deployed build may predate that, so:
 *   - the name field is located by its <label> (`htmlFor`/`id` pairing, stable
 *     in both builds) rather than by data-testid;
 *   - matrix cells are located by the `perm-tip-*` wrapper span, which is a MUI
 *     Box and has always forwarded data-testid, rather than by the checkbox's
 *     own `perm-*` testid.
 * Once the target environment carries the DS fixes, both can move to the direct
 * `data-testid` form.
 */
export class RolesLocators {
  readonly page: Page;

  // Listing
  readonly newRoleBtn: Locator;
  readonly rolesSearch: Locator;
  readonly customRolesTable: Locator;
  readonly builtInRolesTable: Locator;
  readonly builtInRolesTab: Locator;

  // Editor modal
  readonly roleEditorDialog: Locator;
  readonly roleNameInput: Locator;
  readonly saveRoleBtn: Locator;
  readonly cancelBtn: Locator;
  readonly tenantScopeTab: Locator;
  readonly accountScopeTab: Locator;
  readonly moduleSearch: Locator;

  // Delete confirm
  readonly deleteConfirmBtn: Locator;

  constructor(page: Page) {
    this.page = page;

    this.newRoleBtn = page.locator("#new-role");
    this.rolesSearch = page.getByRole("textbox", { name: "Search custom roles" }).or(page.locator("#roles-search")).first();
    this.customRolesTable = page.locator("#custom-roles");
    this.builtInRolesTable = page.locator("#built-in-roles");
    this.builtInRolesTab = page.getByRole("tab", { name: "Built-in roles" });

    // Scoped to the dialog so the listing behind the modal can't match, and
    // located by accessible name rather than data-testid — see the locator policy
    // above. Not getByLabel: the field is `required`, so ds/Input appends an
    // aria-hidden "*" INSIDE the <label>, making the label's text "Name*". The
    // accessible name stays "Name" because the asterisk is aria-hidden.
    this.roleEditorDialog = page.getByRole("dialog");
    this.roleNameInput = this.roleEditorDialog.getByRole("textbox", { name: "Name", exact: true });
    this.saveRoleBtn = page.locator('[data-testid="save-role-btn"]');
    this.cancelBtn = page.getByRole("button", { name: "Cancel" }).last();
    this.tenantScopeTab = page.locator("#role-scope-tab-tenant");
    this.accountScopeTab = page.locator("#role-scope-tab-account");
    this.moduleSearch = this.roleEditorDialog
      .getByRole("textbox", { name: "Search modules" })
      .or(this.roleEditorDialog.locator("#role-module-search"))
      .first();

    this.deleteConfirmBtn = page.getByRole("button", { name: "Delete", exact: true }).last();
  }

  /**
   * Admin → Roles, via the hash route the page itself uses. Roles is a
   * sub-tab of Access & Users (AnchorComponent's 2-level hash routing), not
   * its own top-level admin tab.
   */
  async open(): Promise<void> {
    // These specs navigate straight in on the stored auth state rather than
    // going through doFullLogin(), so the first-login tour handler is not yet
    // registered on this page — and its overlay would intercept clicks on the
    // listing. Registration is idempotent per page.
    await registerWelcomeTourAutoDismiss(this.page);
    // waitUntil domcontentloaded: the default "load" waits on every dashboard
    // subresource and times out on a slow dev env. The New role button is the
    // real readiness signal, so wait on that instead.
    await this.page.goto("/user-management#access-users/roles", { waitUntil: "domcontentloaded" });
    await this.newRoleBtn.waitFor({ state: "visible", timeout: 30000 });
  }

  /** Shows the built-in roles table: clicks its tab where the listing has tabs, no-op on builds that stack both tables. */
  async showBuiltInRoles(): Promise<void> {
    if ((await this.builtInRolesTab.count()) > 0) await this.builtInRolesTab.click();
    await this.builtInRolesTable.waitFor({ state: "visible" });
  }

  /** The wrapper span around one module × class checkbox. */
  permCell(module: string, cls: "Read" | "Write" | "Execute"): Locator {
    return this.page.locator(`[data-testid="perm-tip-${module}-${cls}"]`);
  }

  /** The native <input type=checkbox> for that cell, reached via the wrapper. */
  permCheckbox(module: string, cls: "Read" | "Write" | "Execute"): Locator {
    return this.permCell(module, cls).locator('input[type="checkbox"]');
  }

  /**
   * The built-in-role summary table rendered under the editor's matrix. Absent
   * in environments that predate that feature — specs probe before asserting.
   */
  builtInSummary(scope: "tenant" | "account"): Locator {
    return this.page.locator(`#role-editor-builtin-${scope}`);
  }

  /** Whether the deployed build carries the built-in-role summary at all. */
  async hasBuiltInSummary(): Promise<boolean> {
    return (await this.page.locator('[id^="role-editor-builtin-"]').count()) > 0;
  }

  editRoleBtn(roleId: string): Locator {
    return this.page.locator(`[data-testid="edit-role-${roleId}"]`);
  }

  // The listing fetches one page at a time, so a role is found by searching for it, not by paging.
  async revealRole(roleId: string, name: string): Promise<void> {
    await this.rolesSearch.fill(name);
    await this.rolesSearch.press("Enter");
    await expect(this.editRoleBtn(roleId)).toBeVisible({ timeout: 30000 });
  }

  deleteRoleBtn(roleId: string): Locator {
    return this.page.locator(`[data-testid="delete-role-${roleId}"]`);
  }

  viewSystemRoleBtn(systemKey: string): Locator {
    return this.page.locator(`[data-testid="view-system-role-${systemKey}"]`);
  }

  /** Switch the editor's permission matrix between the two scope groups. */
  async selectScope(scope: "tenant" | "account"): Promise<void> {
    const tab = scope === "tenant" ? this.tenantScopeTab : this.accountScopeTab;
    await tab.click();
    // The matrix re-renders with the tab selection, so the selected state is
    // the signal - a fixed sleep here is either too short or pure dead time.
    await this.page
      .locator(`#role-scope-tab-${scope}[aria-selected="true"]`)
      .waitFor({ state: "visible", timeout: 15000 });
    if (scope === "account") await this.expandAccountCategories();
    // The catalog loads after the tab is selected; callers count cells with count(), which does not wait.
    await this.page.locator('[data-testid^="perm-tip-"]').first().waitFor({ state: "visible", timeout: 30000 });
  }

  // Account-level modules are grouped in collapsed categories, and a collapsed one draws no cells.
  async expandAccountCategories(): Promise<void> {
    const collapsed = this.page.locator('[data-testid^="perm-category-account-"][aria-expanded="false"]');
    await this.page.locator('[data-testid^="perm-category-account-"]').first().waitFor({ state: "visible", timeout: 15000 });
    // Each click re-renders the list, so re-query the first still-collapsed header.
    for (let n = await collapsed.count(); n > 0; n = await collapsed.count()) {
      await collapsed.first().click();
      await expect(collapsed).toHaveCount(n - 1);
    }
  }
}

/** Page object for the Users / Groups tabs where a role is ASSIGNED. */
export class AssignmentLocators {
  readonly page: Page;

  readonly usersTab: Locator;
  readonly groupsTab: Locator;
  readonly editUserBtn: Locator;
  readonly editGroupBtn: Locator;

  // User modal
  readonly userCustomRolePicker: Locator;
  readonly userSubmitBtn: Locator;

  // Group modal
  readonly groupCustomRolePicker: Locator;
  readonly groupTenantRolePicker: Locator;
  readonly saveTenantRolesBtn: Locator;
  readonly saveIntegrationGrantsBtn: Locator;

  constructor(page: Page) {
    this.page = page;

    this.usersTab = page.getByText("Users", { exact: true }).first();
    this.groupsTab = page.getByText("Groups", { exact: true }).first();

    // AllUsers.jsx and UserGroup.jsx render zero data-testid, so the accessible
    // name is the highest rung available for these row actions.
    this.editUserBtn = page.getByRole("button", { name: "Edit user" }).or(page.locator("#edit-user-button")).first();
    // No id and no testid on the group row action, so the name stands alone.
    this.editGroupBtn = page.getByRole("button", { name: "Edit group" }).first();

    // The id is on the Select itself; the testid is on its wrapper, so the fallback reaches the combobox inside it.
    this.userCustomRolePicker = page.locator("#user-modal-custom-roles").or(page.getByTestId("user-modal-custom-roles").getByRole("combobox")).first();
    this.userSubmitBtn = page.locator("#user-modal-submit-button");

    // GroupModal renders no testid here, so the id is primary and the placeholder is the fallback.
    this.groupCustomRolePicker = page.locator("#group-custom-roles").or(page.getByRole("dialog").getByText("Select custom role(s)")).first();
    this.groupTenantRolePicker = page.locator("#group-tenant-role").or(page.getByRole("dialog").getByText("Select role")).first();
    this.saveTenantRolesBtn = page.locator('[data-testid="save-tenant-roles"]');
    this.saveIntegrationGrantsBtn = page.locator('[data-testid="save-integration-grants"]');
  }

  /**
   * The group modal's RBAC sub-tab: Tenant and Integrations (K8s Namespace and
   * Account built-in tabs were retired).
   */
  rbacTab(kind: "tenant" | "integrations"): Locator {
    return this.page.getByRole("tab", { name: new RegExp(`^${kind}$`, "i") });
  }

  // One row of an open ds/Select popup, matched by the role name it offers.
  roleOption(name: string): Locator {
    // Not getByRole("option"): ds/Select renders its popup with disablePortal
    // INSIDE the modal, and MUI's ModalManager then marks that whole container
    // aria-hidden while the popup is open — so the accessibility tree holds no
    // options at all and getByRole matches zero. Same trap as the MUI menuitem
    // rows elsewhere in this suite. The CSS role attribute is still there.
    return this.page.locator('[role="listbox"] [role="option"]:visible', { hasText: name }).first();
  }
}
