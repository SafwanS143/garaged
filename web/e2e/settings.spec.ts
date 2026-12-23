import { expect, signedIn, test } from "./garage";

test.beforeEach(({ page }) => signedIn(page));

test("family doesn't see, or ask for, the admin part", async ({ page, garage }) => {
  await page.goto(`${garage.url}#/settings`);
  await expect(page.getByText("Family", { exact: true })).toBeVisible();
  await expect(page.getByRole("heading", { name: "People" })).toHaveCount(0);
  expect(garage.calls.filter((c) => c.path.startsWith("/admin"))).toHaveLength(0);
});

test("alert steppers save once, after the last tap", async ({ page, garage }) => {
  garage.me.admin = true;
  await page.goto(`${garage.url}#/settings`);
  await page.getByRole("button", { name: "Alert later" }).click();
  await page.getByRole("button", { name: "Alert later" }).click();
  await expect(page.getByText("Saved. It applies right away")).toBeVisible();
  expect(garage.sent("PUT", "/doors/1/settings").map((c) => c.body)).toEqual([{ open_alert_min: 120 }]);
});

test("an admin invites, restricts and removes a person", async ({ page, garage }) => {
  garage.me.admin = true;
  garage.people = [{ id: "sub-2", name: "Dad", email: "dad@example.com", role: "family", status: "active", you: false }];
  garage.override = (c) => {
    if (c.method !== "POST" || !c.path.startsWith("/admin/people")) return undefined;
    if (c.path === "/admin/people") return { status: 201, body: { ...c.body, id: "sub-3", message: "invited" } };
    garage.people[0].status = c.path.endsWith("restrict") ? "restricted" : "removed";
    return { body: { status: garage.people[0].status } };
  };
  await page.goto(`${garage.url}#/settings`);
  await page.getByRole("button", { name: "Restrict Dad" }).click();
  await expect(page.getByRole("button", { name: "Allow Dad again" })).toBeVisible();
  await page.getByRole("button", { name: "Remove Dad" }).click();
  await page.getByRole("button", { name: "Remove access" }).click();
  await expect(page.getByText("Dad removed.")).toBeVisible();
  await page.getByRole("button", { name: "Add a person" }).click();
  await page.getByLabel("Name").fill("Aunt");
  await page.getByLabel("Email").fill("aunt@example.com");
  await page.getByRole("button", { name: "Send invite" }).click();
  await expect(page.getByText("Aunt is invited.")).toBeVisible();
  expect(garage.calls.filter((c) => c.method === "POST" && c.path.startsWith("/admin")).map((c) => [c.path, c.body])).toEqual([
    ["/admin/people/sub-2/restrict", undefined],
    ["/admin/people/sub-2/remove", undefined],
    ["/admin/people", { name: "Aunt", email: "aunt@example.com", admin: false }],
  ]);
});
