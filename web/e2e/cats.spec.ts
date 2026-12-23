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

test("an admin changes when and how often", async ({ page, garage }) => {
  garage.me.admin = true;
  await page.goto(`${garage.url}#/settings`);
  await page.getByLabel("Start looking at").fill("23:30");
  await page.getByRole("button", { name: "Cat alerts less often" }).click();
  const cats = page.getByRole("region", { name: "Cat alerts" });
  await expect(cats.getByText("Saved.")).toBeVisible();
  expect(garage.sent("PUT", "/doors/1/settings").map((c) => c.body)).toEqual([{ cat_hours: "23:30-04:00", cat_cooldown_min: 40 }]);
  await page.getByLabel("Stop looking at").fill("23:30"); // the same time twice: refused here
  await expect(cats.getByText("Pick two different times.")).toBeVisible();
  await expect(page.getByLabel("Stop looking at")).toHaveValue("04:00");
  await page.getByRole("switch", { name: "Look for cats" }).click();
  await expect(cats.getByText("Saved.")).toBeVisible();
  await expect(page.getByLabel("Start looking at")).toHaveCount(0);
  expect(garage.sent("PUT", "/doors/1/settings")[1].body).toEqual({ cat_alerts: false });
});
