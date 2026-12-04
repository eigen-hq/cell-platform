import type { Page } from "@playwright/test";

export function env(name: string): string {
  const v = process.env[name];
  if (!v) throw new Error(`${name} is not set`);
  return v;
}

// Every error in the console's own pages fails the test: CSP refusals show
// up only there. The identity's pages are not ours to judge.
export function watchErrors(page: Page, origin: string): string[] {
  const errors: string[] = [];
  page.on("console", (m) => m.type() === "error" && m.location().url.startsWith(origin) && errors.push(m.text()));
  page.on("pageerror", (e) => page.url().startsWith(origin) && errors.push(e.message));
  return errors;
}

export async function signIn(page: Page, username: string, password: string, start = "/") {
  await page.goto(start);
  await page.waitForURL(/\/realms\/cell\//);
  await page.locator('input[name="username"]').fill(username);
  const pw = page.locator('input[name="password"]');
  await pw.fill(password);
  await pw.press("Enter");
  // Back at the console once the identity let the user in (or refused).
  const origin = new URL(env("CONSOLE_URL")).origin;
  await page.waitForURL((u) => u.origin === origin && !u.searchParams.has("code"), { timeout: 30_000 });
}
