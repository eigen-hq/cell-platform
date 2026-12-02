import { expect, test } from "@playwright/test";
import { env, signIn, watchErrors } from "./helpers";

// The agents, their work and one task with every step. The local cell may
// have no tasks yet; with one, the test opens its page from the board and
// goes back through the breadcrumb.
test("the admin sees the crew and the work board and opens a task", async ({ page, baseURL }) => {
  const errors = watchErrors(page, baseURL!);
  await signIn(page, env("CONSOLE_ADMIN_USER"), env("CONSOLE_ADMIN_PASSWORD"), "/agents");
  await expect(page.getByRole("heading", { name: "Agents", level: 1 })).toBeVisible();
  await expect(page.getByRole("heading", { name: "The crew" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Work board" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Edit Ops" })).toBeVisible();
  await expect(page.getByRole("form", { name: "Hand off to an agent" })).toBeVisible();

  const tasks = page.locator('a.row[href^="/agents/"]');
  if ((await tasks.count()) > 0) {
    await tasks.first().click();
    await expect(page).toHaveURL(/\/agents\/[a-z0-9-]+$/);
    await expect(page.getByRole("heading", { level: 1 })).toBeVisible();
    // The page opens at Summary; Evidence adds every step, Raw the
    // conversation (E-107), and the pick stays for the next task.
    const depth = page.getByRole("group", { name: "Depth" });
    await expect(depth.getByRole("button", { name: "Summary" })).toHaveAttribute("aria-pressed", "true");
    await expect(page.getByRole("heading", { name: /^Every step/ })).toHaveCount(0);
    await depth.getByRole("button", { name: "Evidence" }).click();
    await expect(page.getByRole("heading", { name: /^Every step/ })).toBeVisible();
    await expect(page.getByRole("heading", { name: /^The conversation/ })).toHaveCount(0);
    await depth.getByRole("button", { name: "Raw" }).click();
    await expect(page.getByRole("heading", { name: /^The conversation/ })).toBeVisible();
    await page.reload();
    await expect(depth.getByRole("button", { name: "Raw" })).toHaveAttribute("aria-pressed", "true");
    await page.getByRole("navigation", { name: "Breadcrumb" }).getByRole("link", { name: "Agents" }).click();
    await expect(page).toHaveURL(/\/agents$/);
    await expect(page.getByRole("heading", { name: "Work board" })).toBeVisible();
  }
  expect(errors).toEqual([]);
});

// Stop (E-101): the admin hands off a question, follows it and stops it.
// The e2e pauses Ops, so the task still waits for it when the click lands.
// The task shows who stopped it and offers no second stop.
test("the admin stops a task", async ({ page, baseURL }) => {
  const errors = watchErrors(page, baseURL!);
  const user = env("CONSOLE_ADMIN_USER");
  await signIn(page, user, env("CONSOLE_ADMIN_PASSWORD"), "/agents");
  await page
    .getByRole("textbox", { name: "What should Ops do?" })
    .fill("Check the pods and the logs of every app in detail and tell me whether anything looks off.");
  await page.getByRole("button", { name: "Hand off" }).click();
  await page.getByRole("link", { name: "Follow Ops" }).click();
  await expect(page).toHaveURL(/\/agents\/[a-z0-9-]+$/);
  await page.getByRole("button", { name: "Stop", exact: true }).click();
  await expect(page.getByText(`Stopped by ${user}`, { exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Stop", exact: true })).toHaveCount(0);
  expect(errors).toEqual([]);
});

// Memory (E-105): the admin keeps a note about the cell, forgets it,
// restores it and deletes it for good. While the save is held on its way,
// the drawer neither closes nor reopens, so the answer cannot close a newer
// form.
test("the admin keeps, forgets, restores and deletes a note", async ({ page, baseURL }) => {
  const errors = watchErrors(page, baseURL!);
  const text = `Console test ${Date.now()}: backups go to the office NAS.`;
  let release!: () => void;
  const held = new Promise<void>((r) => (release = r));
  await page.route("**/v0/notes", async (route) => {
    if (route.request().method() === "POST") await held;
    await route.continue();
  });
  await signIn(page, env("CONSOLE_ADMIN_USER"), env("CONSOLE_ADMIN_PASSWORD"), "/agents");
  await expect(page.getByRole("heading", { name: "Memory", exact: true })).toBeVisible();
  const add = page.getByRole("button", { name: "Add a note" });
  await add.click();
  const drawer = page.getByRole("dialog", { name: "Add a note" });
  await drawer.getByRole("textbox", { name: /^Note/ }).fill(text);
  await drawer.getByRole("button", { name: "Keep the note" }).click();
  await expect(drawer.getByRole("button", { name: "Cancel" })).toBeDisabled();
  await expect(add).toBeDisabled();
  await page.keyboard.press("Escape");
  await expect(drawer).toBeVisible();
  release();
  await expect(drawer).toHaveCount(0);

  const cell = page.locator(".scope").filter({ hasText: "The whole cell" });
  const live = cell.locator(".notes:not(.old) > li").filter({ hasText: text });
  const old = cell.locator(".old > li").filter({ hasText: text });
  // The retired notes fold away; a details element that stays keeps its state.
  const showOld = async () => {
    const d = cell.locator("details");
    if ((await d.getAttribute("open")) === null) await d.locator("summary").click();
  };
  await live.getByRole("button", { name: "Forget" }).click();
  await expect(live).toHaveCount(0);
  await showOld();
  await old.getByRole("button", { name: "Restore" }).click();
  await expect(live).toBeVisible();
  await live.getByRole("button", { name: "Forget" }).click();
  await expect(live).toHaveCount(0);
  await showOld();
  await old.getByRole("button", { name: "Delete for good", exact: true }).click();
  await old.getByRole("button", { name: "Yes, delete for good" }).click();
  await expect(page.getByText(text)).toHaveCount(0);
  expect(errors).toEqual([]);
});
