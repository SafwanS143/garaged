import { expect, nowS, signedIn, test } from "./garage";

test.beforeEach(({ page }) => signedIn(page));

const PNG = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";
const id = (at: number) => `d-${Math.round(at * 1000)}`;

test("a cat notification opens its photo", async ({ page, garage }) => {
  const at = nowS() - 60;
  garage.events = [{ at, kind: "cat", photo: id(at) }];
  garage.override = (c) => (c.path === `/doors/1/detections/${id(at)}/photo` ? { body: { url: PNG } } : undefined);
  await page.goto(`${garage.url}#/activity?cat=${id(at)}`);
  const sheet = page.getByRole("dialog", { name: "Cat in the garage" });
  await expect(sheet.getByRole("img")).toHaveAttribute("src", PNG);
  await sheet.getByRole("button", { name: "Close" }).click();
  await expect(sheet).toHaveCount(0);
  expect(page.url()).toBe(`${garage.url}#/activity`);
  await page.getByRole("button", { name: /Photo of the cat/ }).click(); // and from the list
  await expect(sheet.getByRole("img")).toBeVisible();
  await sheet.getByRole("link", { name: "See the camera now" }).click();
  await expect(page.getByRole("region", { name: "Camera" })).toBeVisible();
});

test("a photo that's gone says so, and an old cat has no photo button", async ({ page, garage }) => {
  garage.events = [{ at: nowS() - 60, kind: "cat" }];
  garage.override = (c) =>
    c.path.includes("/detections/") ? { status: 404, body: { error: "no_photo", message: "photos are deleted after 7 days" } } : undefined;
  await page.goto(`${garage.url}#/activity?cat=d-1700000000000`);
  await expect(page.getByText("photos are deleted after 7 days")).toBeVisible();
  await page.getByRole("button", { name: "Close" }).click();
  await expect(page.getByText("Seen by the camera")).toBeVisible();
  await expect(page.getByRole("button", { name: /Photo of the cat/ })).toHaveCount(0);
});

test("anyone turns on their own cat alerts and picks the hours", async ({ page, garage }) => {
  await page.goto(`${garage.url}#/settings`); // family, not an admin
  const cats = page.getByRole("region", { name: "Cat alerts" });
  const on = page.getByRole("switch", { name: "Tell me about cats" });
  await expect(on).toHaveAttribute("aria-checked", "false");
  await expect(page.getByLabel("Start looking at")).toHaveCount(0);
  await on.click();
  await page.getByLabel("Start looking at").fill("23:30");
  await page.getByRole("button", { name: "Cat alerts less often" }).click();
  await expect(cats.getByText("Saved.")).toBeVisible();
  const saved = () => garage.sent("PUT", "/me/cat-alerts").map((c) => c.body);
  expect(saved()).toEqual([{ on: true, hours: "23:30-04:00", cooldown_min: 40 }]);
  expect(garage.sent("PUT", "/doors/1/settings")).toEqual([]);

  await page.getByLabel("Stop looking at").fill("23:30"); // the same time twice: refused here
  await expect(cats.getByText("Pick two different times.")).toBeVisible();
  await expect(page.getByLabel("Stop looking at")).toHaveValue("04:00");

  // Still there after leaving the page and coming back.
  await page.getByRole("link", { name: "Activity" }).click();
  await page.getByRole("link", { name: "Settings" }).click();
  await expect(page.getByLabel("Start looking at")).toHaveValue("23:30");

  await on.click();
  await expect(cats.getByText("Saved.")).toBeVisible();
  await expect(page.getByLabel("Start looking at")).toHaveCount(0);
  expect(saved()[1]).toEqual({ on: false });
});

test("cat alerts say so when this phone can't get them", async ({ page, garage }) => {
  garage.cats.on = true;
  await page.goto(`${garage.url}#/settings`);
  await expect(page.getByText("Notifications are off on this phone.")).toBeVisible();
});

test("a change that couldn't be saved goes back", async ({ page, garage }) => {
  garage.override = (c) =>
    c.path === "/me/cat-alerts" ? { status: 502, body: { error: "store_error", message: "couldn't save your cat alerts; try again" } } : undefined;
  await page.goto(`${garage.url}#/settings`);
  const on = page.getByRole("switch", { name: "Tell me about cats" });
  await on.click();
  await expect(on).toHaveAttribute("aria-checked", "true");
  await expect(page.getByText("couldn't save your cat alerts; try again")).toBeVisible();
  await expect(on).toHaveAttribute("aria-checked", "false");
});

test("the app still works against a cloud without them", async ({ page, garage }) => {
  garage.me.cats = null;
  await page.goto(`${garage.url}#/settings`);
  await expect(page.getByText("Door alerts", { exact: true })).toBeVisible();
  await expect(page.getByRole("region", { name: "Cat alerts" })).toHaveCount(0);
});
