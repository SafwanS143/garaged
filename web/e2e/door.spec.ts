import { expect, nowS, signedIn, test } from "./garage";

test.beforeEach(({ page }) => signedIn(page));

test("a tap on Open sends one open, and shows the door opening", async ({ page, garage }) => {
  await page.goto(garage.url);
  await expect(page.getByRole("heading", { name: "Closed" })).toBeVisible();
  await page.getByRole("button", { name: "Open", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Opening" })).toBeVisible();
  await expect(page.getByText("Reached the garage in 0.09 s")).toBeVisible();
  await expect(page.getByRole("button", { name: "Stop" })).toBeEnabled();
  expect(garage.sent("POST", "/doors/1/commands").map((c) => c.body)).toEqual([{ intent: "open" }]);
  expect(garage.calls.every((c) => c.auth === "Bearer token-1")).toBe(true);
});

test("a double tap sends one command", async ({ page, garage }) => {
  await page.goto(garage.url);
  await page.getByRole("button", { name: "Open", exact: true }).dblclick();
  await expect(page.getByRole("heading", { name: "Opening" })).toBeVisible();
  expect(garage.sent("POST", "/doors/1/commands")).toHaveLength(1);
});

test("a refusal is shown, and nothing is retried", async ({ page, garage }) => {
  garage.ack = { ok: false, code: "cooldown", message: "the button was just pressed" };
  await page.goto(garage.url);
  await page.getByRole("button", { name: "Open", exact: true }).click();
  await expect(page.getByText("The button was just pressed.")).toBeVisible();
  expect(garage.sent("POST", "/doors/1/commands")).toHaveLength(1);
});

test("part-way: a press needs a yes, and says when the camera couldn't check", async ({ page, garage }) => {
  garage.status.state = "PARTIAL";
  garage.ack = { ok: true, code: "pressed", message: "pressed", motion_check: "unavailable" };
  await page.goto(garage.url);
  await page.getByRole("button", { name: "Press the button" }).click();
  const sheet = page.getByRole("dialog");
  await sheet.getByRole("button", { name: "Cancel" }).click();
  expect(garage.sent("POST", "/doors/1/commands")).toHaveLength(0);
  await page.getByRole("button", { name: "Press the button" }).click();
  await sheet.getByRole("button", { name: "Press the button" }).click();
  await expect(page.getByText("The camera couldn't check the door first.")).toBeVisible();
  expect(garage.sent("POST", "/doors/1/commands").map((c) => c.body)).toEqual([{ intent: "press" }]);
});

test("door looks like it's moving: only Press anyway sends the confirmation", async ({ page, garage }) => {
  garage.status.state = "PARTIAL";
  garage.ack = { ok: false, code: "moving", message: "the door looks like it's moving" };
  await page.goto(garage.url);
  await page.getByRole("button", { name: "Press the button" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Press the button" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Press anyway" }).click();
  await expect.poll(() => garage.sent("POST", "/doors/1/commands").map((c) => c.body)).toEqual([
    { intent: "press" }, { intent: "press", confirm_motion: true },
  ]);
});

test("a sheet closes when the door changes underneath it", async ({ page, garage }) => {
  garage.status.state = "PARTIAL";
  await page.goto(garage.url);
  await page.getByRole("button", { name: "Press the button" }).click();
  Object.assign(garage.status, { state: "CLOSED", state_since: nowS() });
  await expect(page.getByText("nothing was pressed")).toBeVisible();
  await expect(page.getByRole("dialog")).toBeHidden();
  expect(garage.sent("POST", "/doors/1/commands")).toHaveLength(0);
});

test("after a reversal, Close asks first", async ({ page, garage }) => {
  Object.assign(garage.status, { state: "OPEN", reason: "reversal", close_paused: true });
  await page.goto(garage.url);
  await page.getByRole("button", { name: "Close", exact: true }).click();
  expect(garage.sent("POST", "/doors/1/commands")).toHaveLength(0);
  await page.getByRole("dialog").getByRole("button", { name: "Close", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Closing" })).toBeVisible();
});

test("garage offline: the last state is shown and the button is off", async ({ page, garage }) => {
  Object.assign(garage.status, { online: false, report_age_s: 1200 });
  await page.goto(garage.url);
  await expect(page.getByText("Can't reach the garage")).toBeVisible();
  await expect(page.getByRole("button", { name: "Open", exact: true })).toBeDisabled();
});

test("an older status answer doesn't overwrite the door's newer state", async ({ page, garage }) => {
  await page.goto(garage.url);
  await expect(page.getByRole("heading", { name: "Closed" })).toBeVisible();
  // Asked before the tap, answered after the Pi's ack.
  const old = { ...garage.status };
  let hold: (() => void) | undefined;
  garage.override = (c) => {
    if (c.path !== "/doors/1/status" || hold) return undefined;
    return new Promise((ok) => (hold = () => ok({ body: old })));
  };
  await expect.poll(() => !!hold, { timeout: 10_000 }).toBe(true);
  await page.getByRole("button", { name: "Open", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Opening" })).toBeVisible();
  const label = page.locator(".door h2");
  await label.evaluate((el) => {
    (window as any).seen = [];
    new MutationObserver(() => (window as any).seen.push(el.textContent)).observe(el, { childList: true, characterData: true, subtree: true });
  });
  hold!();
  await page.waitForTimeout(500);
  expect(await page.evaluate(() => (window as any).seen)).toEqual([]);
});
