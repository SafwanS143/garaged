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

test("the button stays under the finger while it's sent and when the door moves", async ({ page, garage }) => {
  let answer = () => {};
  const answered = new Promise<undefined>((ok) => (answer = () => ok(undefined)));
  garage.override = (c) => (c.path.startsWith("/doors/1/commands/") ? answered : undefined);
  await page.goto(garage.url);
  const button = page.locator(".btn.big");
  await expect(page.getByRole("heading", { name: "Closed" })).toBeVisible();
  const top = () => button.evaluate((e: HTMLElement) => Math.round(e.offsetTop));
  const before = await top();
  await button.click();
  await expect(button).toHaveText("Sending…");
  await expect(button).toBeDisabled(); // held down until the garage answers
  expect(await top()).toBe(before);
  answer();
  await expect(button).toHaveText("Stop");
  expect(Math.abs((await top()) - before)).toBeLessThanOrEqual(1);
});

test("dragging a sheet down closes it, and presses nothing", async ({ page, garage }) => {
  garage.status.state = "PARTIAL";
  await page.goto(garage.url);
  await page.getByRole("button", { name: "Press the button" }).click();
  const sheet = page.getByRole("dialog");
  await sheet.evaluate((e) => Promise.all(e.getAnimations().map((a) => a.finished)));
  const { y, height } = (await sheet.boundingBox())!;
  const drag = async (by: number) => {
    await page.mouse.move(195, y + 45);
    await page.mouse.down();
    await page.mouse.move(195, y + 45 + by, { steps: 5 });
    await page.waitForTimeout(150); // held, so it isn't a flick
    await page.mouse.up();
  };
  await drag(height * 0.2);
  await expect(sheet).toBeVisible();
  await sheet.evaluate((e) => Promise.all(e.getAnimations().map((a) => a.finished)));
  await drag(height * 0.6);
  await expect(sheet).toHaveCount(0);
  await expect(page.locator(".leaving")).toHaveCount(0);
  expect(garage.sent("POST", "/doors/1/commands")).toHaveLength(0);
});

test("installed, the top has the solid strip that stops iOS blurring it", async ({ page, garage }) => {
  await page.goto(garage.url);
  // This browser can't pretend to be installed, so turn that rule on by hand.
  const rules = await page.evaluate(() => [...document.styleSheets].flatMap((s) => [...s.cssRules])
    .filter((r): r is CSSMediaRule => r instanceof CSSMediaRule && r.media.mediaText.includes("display-mode: standalone"))
    .map((r) => { r.media.mediaText = "all"; }).length);
  expect(rules).toBe(1);
  await expect(page.locator("meta[name=apple-mobile-web-app-status-bar-style]")).toHaveCount(0);
  const strip = page.locator("body > .under-clock");
  await expect(strip).toHaveCSS("position", "fixed");
  await expect(strip).toHaveCSS("background-color", "rgb(20, 19, 18)");
  const box = (await strip.boundingBox())!;
  expect(box).toMatchObject({ x: 0, y: 0, width: page.viewportSize()!.width });
  expect(box.height).toBeGreaterThan(10);
  // The strip and its 8 px fade end above the title's letters (16 px padding, 6 px of line above them).
  expect(box.height + 8).toBeLessThan((await page.getByRole("heading", { name: "Garage" }).boundingBox())!.y + 16 + 6);
});
