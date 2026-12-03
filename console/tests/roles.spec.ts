import { expect, test } from "@playwright/test";
import { env, signIn, watchErrors } from "./helpers";

// The auditor and the manager each see what their role reads, and every view
// they open loads without a refused call: a 403 shows up as a console error.
// Deciding as a manager is left to the API test (TestRoles), which sets up an
// app open only to the manager's department.
test("an auditor reads people and the audit log and changes nothing", async ({ page, baseURL }) => {
  const errors = watchErrors(page, baseURL!);
  await signIn(page, env("CONSOLE_AUDITOR_USER"), env("CONSOLE_ADMIN_PASSWORD"), "/audit");
  await expect(page.getByRole("status").filter({ hasText: "the audit log, and change nothing" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Audit log", level: 1 })).toBeVisible();
  // The run made the test accounts, so the record has entries.
  await expect(page.locator("ul.log li").first()).toBeVisible();
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Export" }).click();
  expect((await download).suggestedFilename()).toMatch(/^audit-.+\.csv$/);

  // Organization and the audit log are in the account menu.
  await page.getByRole("button", { name: `Account of ${env("CONSOLE_AUDITOR_USER")}` }).click();
  await page.getByRole("link", { name: "Organization" }).click();
  await expect(page.getByRole("heading", { name: "People", exact: true })).toBeVisible();
  await expect(page.getByText(env("CONSOLE_AUDITOR_USER")).first()).toBeVisible();
  const main = page.getByRole("main");
  for (const name of ["Add a person", "New group"]) await expect(main.getByRole("button", { name, exact: true })).toHaveCount(0);

  await page.getByRole("navigation").getByRole("link", { name: "Changes", exact: true }).click();
  await expect(page.getByRole("tab", { name: "All" })).toBeVisible();
  for (const name of ["Approve", "Decline"]) await expect(main.getByRole("button", { name, exact: true })).toHaveCount(0);
  expect(errors).toEqual([]);
});

test("a manager sees the cell and the changes, not people or the record", async ({ page, baseURL }) => {
  const errors = watchErrors(page, baseURL!);
  await signIn(page, env("CONSOLE_MANAGER_USER"), env("CONSOLE_ADMIN_PASSWORD"));
  await expect(page.getByRole("status").filter({ hasText: "apps open only to your departments" })).toBeVisible();
  await expect(page.getByRole("heading", { name: /^Your cell/ })).toBeVisible();
  const nav = page.getByRole("navigation");
  await expect(nav.getByRole("link", { name: "Agents" })).toHaveCount(0);
  await page.getByRole("button", { name: `Account of ${env("CONSOLE_MANAGER_USER")}` }).click();
  await expect(page.getByRole("button", { name: "Sign out" })).toBeVisible();
  for (const name of ["Organization", "Audit log"]) await expect(page.getByRole("link", { name })).toHaveCount(0);
  await page.getByRole("button", { name: `Account of ${env("CONSOLE_MANAGER_USER")}` }).click();
  await nav.getByRole("link", { name: "Changes", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Changes", level: 1 })).toBeVisible();
  await expect(page.getByRole("tab", { name: "All" })).toBeVisible();
  expect(errors).toEqual([]);
});
