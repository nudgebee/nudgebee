import { readFileSync } from "fs";
import { clickSidenavRail } from "../../utils/helpers";
import { TENANT_FILE_PATH } from "../../utils/paths";
import { Page, expect } from "@playwright/test";
import { LoginPage } from "../../../pages/LoginPage";
import { UserLocators } from "./usersLocators";

type TestUser = { first: string; last: string; email: string; role: string };

// SWITCH_TENANT, else the tenant LoginPage recorded; TenantSettings' helper is not for OSS, so not reused.
function currentTenantSlug(): string {
  let name = process.env.SWITCH_TENANT?.trim() || "";
  if (!name) {
    try {
      name = readFileSync(TENANT_FILE_PATH, "utf-8").trim();
    } catch {
      // No recorded tenant (e.g. single-tenant OSS): the fallback below still gives a stable alias.
    }
  }
  return (name || "default").toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "");
}

// Multi-tenant users have a locked status (#43888); the tenant in the email keeps this user in one tenant.
export function singleTenantUser(base: TestUser): TestUser {
  const [local, domain] = base.email.split("@");
  return { ...base, last: `${base.last}Solo`, email: `${local}+e2e-${currentTenantSlug()}@${domain}` };
}

// Creates the user through the Add User modal; a new user lands Inactive.
async function addUser(locators: UserLocators, user: TestUser): Promise<void> {
  // An earlier toast would satisfy the success check below.
  await locators.successMsg.waitFor({ state: "hidden", timeout: 10000 });
  await locators.addNewUserBtn.click();
  await locators.firstNameInput.fill(user.first);
  await locators.lastNameInput.fill(user.last);
  await locators.emailInput.fill(user.email);
  await locators.selectRole(user.role);
  await locators.addUserSubmitBtn.click();
  await expect(locators.successMsg).toBeVisible({ timeout: 15000 });
  await locators.addUserSubmitBtn.waitFor({ state: "hidden", timeout: 5000 });
}

// Shared setup: log in (session reused via global-setup) and land on the user-management page.
export async function setup(page: Page): Promise<UserLocators> {
  const locators = new UserLocators(page);
  await new LoginPage(page).doFullLogin();
  await clickSidenavRail(locators.homeBtn);
  await clickSidenavRail(locators.adminBtn);
  await page.waitForURL("**/user-management**", { timeout: 15000 });
  // Admin defaults to Overview; the Access & Users tab opens on its default Users sub-tab.
  // Dispatched rather than clicked: a real click hovers the tab first, which can open its dropdown, whose backdrop then blocks the click.
  await locators.accessUsersTab.dispatchEvent("click");
  // Not landing is the expected trigger for the URL fallback below.
  const landed = await locators.addNewUserBtn.waitFor({ state: "visible", timeout: 10000 }).then(() => true).catch(() => false);
  if (!landed) {
    // Tab didn't redirect: fall back to the URL; reload because a hash-only goto doesn't re-render the body.
    await page.goto("/user-management#access-users", { waitUntil: "domcontentloaded" });
    await page.reload({ waitUntil: "domcontentloaded" });
  }
  // The tab dropdown opens on hover, so move the mouse off it and let its backdrop close before any click.
  await page.mouse.move(600, 600);
  await page.keyboard.press("Escape");
  // No dropdown was open, so there is no backdrop to wait for.
  await locators.tabMenuBackdrop.waitFor({ state: "detached", timeout: 5000 }).catch(() => {});
  await locators.addNewUserBtn.waitFor({ state: "visible", timeout: 15000 });
  return locators;
}

// Normalize the user to a known baseline: find it under whatever status it is
// currently in (Inactive / Active / Suspended) and restore original name + Inactive.
// Makes the lifecycle self-healing regardless of how a prior run left the user.
//
// altNames: extra name(s) the user might currently be listed under (e.g. a name-edit
// test may have left it renamed). The search box only matches by name, so a stranded
// user must be looked up under those names too. Callers that never rename pass nothing.
export async function ensureUserInactive(
  locators: UserLocators,
  user: { first: string; last: string; email: string; role?: string },
  altNames: string[] = [],
  createIfMissing = false
): Promise<void> {
  const names = [`${user.first} ${user.last}`, ...altNames];
  for (const status of ["Inactive", "Active", "Suspended"] as const) {
    for (const name of names) {
      await locators.selectStatusFilter(status);
      await locators.searchByName(name);
      const found = await locators
        .getUserRow(user.email)
        .waitFor({ state: "visible", timeout: 3000 })
        .then(() => true)
        .catch(() => false);
      if (!found) continue;
      if (status === "Inactive" && name === names[0]) return; // already at baseline
      // Found under a wrong status and/or an edited name -> restore original name + Inactive.
      await locators.getEditBtnForUser(user.email).click();
      await locators.editUserModal.waitFor({ state: "visible", timeout: 15000 });
      await locators.firstNameInput.fill(user.first);
      await locators.lastNameInput.fill(user.last);
      await locators.setUserStatus("Inactive");
      await locators.addUserSubmitBtn.click();
      await locators.successUpdateMsg.waitFor({ state: "visible", timeout: 10000 });
      await locators.editUserModal.waitFor({ state: "hidden", timeout: 10000 });
      return;
    }
  }
  // Not found: the Add step creates it (lands Inactive), or we do here when the caller has no Add step.
  if (createIfMissing) {
    if (!user.role) throw new Error("ensureUserInactive: createIfMissing needs user.role to add the user");
    await addUser(locators, { ...user, role: user.role });
  }
}