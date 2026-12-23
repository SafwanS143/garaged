import type { Page } from "@playwright/test";
import { installFakePi, piState, setPi } from "./fake-pi";
import { expect, homeAccess, signedIn, test } from "./garage";

/** Open the app once and wait until its service worker looks after the page. */
async function firstVisit(page: Page, url: string) {
  await page.goto(url);
  await page.evaluate(async () => {
    await navigator.serviceWorker.ready;
    if (!navigator.serviceWorker.controller) await new Promise((ok) => (navigator.serviceWorker.oncontrollerchange = ok));
  });
}

test.beforeEach(({ page }) => signedIn(page));

test("the app opens with no internet after a single visit", async ({ page, garage }) => {
  await firstVisit(page, garage.url);
  garage.down = true;
  await page.reload();
  await expect(page.getByText("Can't reach the garage")).toBeVisible();
});

test("a website error is never kept as the app", async ({ page, garage }) => {
  await firstVisit(page, garage.url);
  garage.site = (p) => (p.startsWith("/assets/") ? undefined : 403);
  await page.goto(`${garage.url}nowhere`);
  await page.goto(garage.url);
  garage.site = () => undefined;
  garage.down = true;
  await page.goto(garage.url);
  await expect(page.getByText("Can't reach the garage")).toBeVisible();
});

test("a script that failed to load once is fetched again", async ({ page, garage }) => {
  await firstVisit(page, garage.url);
  garage.site = (p) => (p === "/assets/new.js" ? 403 : undefined);
  const get = () => page.evaluate(() => fetch("/assets/new.js").then((r) => r.status));
  expect(await get()).toBe(403);
  garage.site = () => undefined;
  expect(await get()).toBe(404); // the server's own answer, not the saved 403
});

test("internet down: the tap goes to the Pi, once", async ({ page, garage }) => {
  await homeAccess(page, garage);
  await installFakePi(page);
  await firstVisit(page, garage.url);
  await expect(page.getByRole("heading", { name: "Closed" })).toBeVisible();
  garage.down = true;
  await expect(page.getByText("Internet down: using home Wi-Fi")).toBeVisible();
  await page.getByRole("button", { name: "Open", exact: true }).click();
  await expect(page.getByText(/Done over home Wi-Fi in \d+ ms/)).toBeVisible();
  expect((await piState(page)).commands.map((c) => c.intent)).toEqual(["open"]);
  expect(garage.sent("POST", "/doors/1/commands")).toHaveLength(0);
});

test("the internet coming back mid-tap doesn't cut the tap off", async ({ page, garage }) => {
  await homeAccess(page, garage);
  await installFakePi(page, { commandDelay: 4000 });
  await page.goto(garage.url);
  await expect(page.getByRole("heading", { name: "Closed" })).toBeVisible();
  garage.down = true;
  await expect(page.getByText("Internet down: using home Wi-Fi")).toBeVisible();
  await page.getByRole("button", { name: "Open", exact: true }).click();
  await expect.poll(async () => (await piState(page)).commands.length).toBe(1);
  garage.calls = [];
  garage.down = false;
  await expect.poll(() => garage.sent("GET", "/doors/1/status").length).toBeGreaterThan(0); // the app has noticed
  await expect(page.getByText(/Done over home Wi-Fi/)).toBeVisible();
  await expect(page.getByText("Internet down: using home Wi-Fi")).toBeHidden(); // and then it moves back
});

test("a late status answer isn't taken for the answer to a tap", async ({ page, garage }) => {
  await homeAccess(page, garage);
  await installFakePi(page);
  await page.goto(garage.url);
  await expect(page.getByRole("heading", { name: "Closed" })).toBeVisible();
  garage.down = true;
  await expect(page.getByText("Internet down: using home Wi-Fi")).toBeVisible();
  await page.getByRole("button", { name: "Check the door now" }).click();
  await expect(page.getByRole("button", { name: "Check the door now" })).toBeHidden();
  // The Pi takes 3.4 s over a status (the app gives up at 3 s), then the tap comes.
  await setPi(page, { statusDelay: 3400, commandDelay: 1000 });
  await page.waitForTimeout(5200);
  await page.getByRole("button", { name: "Open", exact: true }).click();
  await expect(page.locator(".feedback")).toHaveText(/Done over home Wi-Fi/, { timeout: 10_000 });
});

test("a connection that hangs doesn't keep the app from opening", async ({ page, garage }) => {
  await firstVisit(page, garage.url);
  garage.hang = true; // the Wi-Fi is up, the internet isn't
  await page.goto(garage.url, { timeout: 6000 });
  await expect(page.locator("#app > *").first()).toBeAttached();
});

test("the first new version online replaces the saved one", async ({ page, garage }) => {
  await firstVisit(page, garage.url);
  garage.page = (html) => html.replace("<title>Garage", "<title>Garage 2");
  await page.goto(garage.url);
  await expect(page).toHaveTitle("Garage 2");
  garage.down = true;
  await page.goto(garage.url);
  await expect(page).toHaveTitle("Garage 2");
});
