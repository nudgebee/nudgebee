import { test, expect } from "@playwright/test";
import { AssignmentLocators } from "./rolesLocators";
import { registerWelcomeTourAutoDismiss } from "../../utils/helpers";
import {
  createRole,
  deleteRole,
  listRoles,
  listGroups,
  listUsers,
  listAccounts,
  assignRoleToUsers,
  assignRoleToGroups,
  tryCreateRoleOnAccounts,
  cleanupE2ERoles,
  skipUnlessCustomRoles,
  roleName,
  graphQLErrorMessage,
} from "./rolesHelper";

// A custom role is assigned to users and groups tenant-wide; the accounts it reaches are set on the role itself (#45305).

test.describe.configure({ mode: "serial" });

test.describe("Admin → Roles: assignment", () => {
  test.beforeAll(async ({ browser }) => {
    const page = await browser.newPage();
    await cleanupE2ERoles(page);
    await page.close();
  });

  // Every test below drives the Roles tab, which only exists when the tenant
  // has CUSTOM_ROLES enabled.
  test.beforeEach(async ({ page }) => {
    await skipUnlessCustomRoles(page, test);
  });

  test.afterAll(async ({ browser }) => {
    const page = await browser.newPage();
    await cleanupE2ERoles(page);
    await page.close();
  });

  test("Roles - assign a role to a user then clear the list, verify the tenant-global assignment round-trips", { tag: ["@dev", "@test", "@regression", "@rbac", "@oss"] }, async ({ page }) => {
    const users = await listUsers(page);
    expect(users.length, "tenant must have at least one user").toBeGreaterThan(0);
    const user = users[0];

    const id = await createRole(page, roleName("user-tenant"), [{ module: "audits", class: "Read" }]);
    const res = await assignRoleToUsers(page, id, [user.id]);
    expect(res.body?.errors, JSON.stringify(res.body?.errors)).toBeUndefined();

    const role = (await listRoles(page)).find((r) => r.id === id);
    expect(role?.user_ids).toContain(user.id);

    // Replace-all semantics: an empty list clears it.
    await assignRoleToUsers(page, id, []);
    expect((await listRoles(page)).find((r) => r.id === id)?.user_ids).toEqual([]);
    await deleteRole(page, id);
  });

  test("Roles - assign a role to a group then clear the list, verify the tenant-global group assignment round-trips", { tag: ["@dev", "@test", "@regression", "@rbac", "@oss"] }, async ({ page }) => {
    const groups = await listGroups(page);
    test.skip(groups.length === 0, "tenant has no user groups — run CreateGroups.spec.ts first");
    const group = groups[0];

    const id = await createRole(page, roleName("group-tenant"), [{ module: "audits", class: "Read" }]);
    const res = await assignRoleToGroups(page, id, [group.id]);
    expect(res.body?.errors, JSON.stringify(res.body?.errors)).toBeUndefined();

    const role = (await listRoles(page)).find((r) => r.id === id);
    expect(role?.group_ids).toContain(group.id);

    await assignRoleToGroups(page, id, []);
    expect((await listRoles(page)).find((r) => r.id === id)?.group_ids).toEqual([]);
    await deleteRole(page, id);
  });

  test("Roles - create a role limited to one account, assign it to a group then clear the group, verify the account limit stays on the role", { tag: ["@dev", "@test", "@regression", "@rbac", "@oss"] }, async ({ page }) => {
    const groups = await listGroups(page);
    const accounts = await listAccounts(page);
    test.skip(groups.length === 0 || accounts.length === 0, "needs at least one group and one active account");
    const group = groups[0];
    const account = accounts[0];

    const created = await tryCreateRoleOnAccounts(
      page,
      roleName("group-account"),
      [{ module: "k8s", class: "Read" }, { module: "accounts", class: "Read" }],
      [account.id]
    );
    expect(created.body?.errors, JSON.stringify(created.body?.errors)).toBeUndefined();
    const id = created.body?.data?.customroles_create?.id;
    expect(id, "role limited to one account should be created").toBeTruthy();

    const res = await assignRoleToGroups(page, id, [group.id]);
    expect(res.body?.errors, JSON.stringify(res.body?.errors)).toBeUndefined();

    let role = (await listRoles(page)).find((r) => r.id === id);
    expect(role?.group_ids).toContain(group.id);
    expect(role?.account_scope_mode).toBe("specific");
    expect(role?.account_scope_ids).toEqual([account.id]);

    // Clearing the groups is a change to who holds the role, not to where it applies.
    await assignRoleToGroups(page, id, []);
    role = (await listRoles(page)).find((r) => r.id === id);
    expect(role?.group_ids).toEqual([]);
    expect(role?.account_scope_ids, "clearing the groups must not drop the role's accounts").toEqual([account.id]);
    await deleteRole(page, id);
  });

  test("Roles - create a role limited to an account outside the tenant, verify the API refuses it as not in this tenant", { tag: ["@dev", "@test", "@regression", "@rbac", "@oss", "@negative"] }, async ({ page }) => {
    const res = await tryCreateRoleOnAccounts(
      page,
      roleName("foreign-account"),
      [{ module: "k8s", class: "Read" }, { module: "accounts", class: "Read" }],
      ["00000000-0000-0000-0000-000000000000"]
    );
    const leaked = res.body?.data?.customroles_create?.id;
    if (leaked) await deleteRole(page, leaked);
    // The account floor says the account "is not in this tenant", the handler "no longer in this tenant"; either is the refusal.
    expect(graphQLErrorMessage(res.body) ?? "", "an account outside the tenant must be rejected").toMatch(/in this tenant/i);
    expect(leaked, "no role may be created for an account outside the tenant").toBeFalsy();
  });

  test("Roles - create a role, open the Edit User modal, open the Custom Roles picker, verify the new role is offered", { tag: ["@dev", "@test", "@regression", "@rbac", "@oss"] }, async ({ page }) => {
    const assign = new AssignmentLocators(page);
    const name = roleName("picker-user");
    const id = await createRole(page, name, [{ module: "audits", class: "Read" }]);

    await registerWelcomeTourAutoDismiss(page);
    await page.goto("/user-management#access-users", { waitUntil: "domcontentloaded" });
    // Open the first user's edit modal via its row action. The row action is
    // rendered only after the users query resolves, so wait for it rather than
    // counting immediately — a bare count() here reports 0 on every run and
    // turns a real assertion into a silent skip.
    const rowEdit = assign.editUserBtn;
    // Probe, not an assertion: a tenant whose only user is the logged-in admin
    // renders no Edit button at all, and that is a legitimate skip below.
    const hasEditableUser = await rowEdit
      .waitFor({ state: "visible", timeout: 30000 })
      .then(() => true)
      .catch(() => false);
    if (!hasEditableUser) {
      await deleteRole(page, id);
      test.skip(true, "no editable user rows in this tenant");
      return;
    }
    await rowEdit.click();
    await expect(assign.userCustomRolePicker).toBeVisible({ timeout: 30000 });
    await assign.userCustomRolePicker.click();
    await expect(assign.roleOption(name)).toBeVisible({ timeout: 15000 });
    await page.keyboard.press("Escape");

    await deleteRole(page, id);
  });

  test("Roles - create a role, open the Edit Group modal, verify the new role is offered in Custom Roles and not in the built-in Tenant roles", { tag: ["@dev", "@test", "@regression", "@rbac", "@oss"] }, async ({ page }) => {
    const assign = new AssignmentLocators(page);
    const name = roleName("picker-group");
    const id = await createRole(page, name, [{ module: "k8s", class: "Read" }, { module: "accounts", class: "Read" }]);

    await registerWelcomeTourAutoDismiss(page);
    await page.goto("/user-management#access-users/groups", { waitUntil: "domcontentloaded" });
    const rowEdit = assign.editGroupBtn;
    // Probe, not an assertion: a tenant with no groups renders no Edit button,
    // which is the legitimate skip below rather than a failure.
    const hasEditableGroup = await rowEdit
      .waitFor({ state: "visible", timeout: 30000 })
      .then(() => true)
      .catch(() => false);
    if (!hasEditableGroup) {
      await deleteRole(page, id);
      test.skip(true, "no editable group rows in this tenant");
      return;
    }
    await rowEdit.click();

    // Custom Roles: its own section, whichever built-in tab is open.
    await assign.groupCustomRolePicker.click();
    await expect(assign.roleOption(name)).toBeVisible({ timeout: 15000 });
    await page.keyboard.press("Escape");

    // The Tenant tab lists only built-in roles: custom roles are assigned in the Custom Roles picker above.
    await assign.rbacTab("tenant").click();
    await assign.groupTenantRolePicker.click();
    await expect(assign.roleOption("Tenant Admin")).toBeVisible({ timeout: 15000 });
    await expect(assign.roleOption(name)).toHaveCount(0);
    await page.keyboard.press("Escape");

    await deleteRole(page, id);
  });
});
