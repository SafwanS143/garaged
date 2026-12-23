import { expect, signedIn, test } from "./garage";

const session = () => JSON.parse(localStorage.getItem("garage.session") ?? "null");

test("signed out: only the sign-in button, and no calls to the API", async ({ page, garage }) => {
  await page.goto(garage.url);
  await page.getByRole("button", { name: "Sign in" }).click();
  await page.waitForURL("https://auth.test/oauth2/authorize**");
  const q = new URL(page.url()).searchParams;
  expect([q.get("client_id"), q.get("code_challenge_method"), q.get("redirect_uri")]).toEqual(["test-client", "S256", garage.url]);
  expect(garage.calls).toHaveLength(0);
});

test("coming back from sign-in swaps the code for tokens", async ({ page, garage }) => {
  let body = "";
  await page.route("https://auth.test/oauth2/token", (r) => {
    body = r.request().postData() ?? "";
    return r.fulfill({ json: { access_token: "fresh", refresh_token: "r", expires_in: 3600 } });
  });
  await page.addInitScript(() => localStorage.setItem("garage.signin", JSON.stringify({ verifier: "v", state: "s" })));
  await page.goto(`${garage.url}?code=abc&state=s`);
  await expect(page.getByRole("heading", { name: "Closed" })).toBeVisible();
  expect(Object.fromEntries(new URLSearchParams(body))).toMatchObject({ code: "abc", code_verifier: "v", grant_type: "authorization_code" });
  expect(page.url()).toBe(garage.url); // the code doesn't stay in the address
  expect(garage.calls[0].auth).toBe("Bearer fresh");
});

test("a sign-in link from somewhere else is refused", async ({ page, garage }) => {
  await page.addInitScript(() => localStorage.setItem("garage.signin", JSON.stringify({ verifier: "v", state: "mine" })));
  await page.goto(`${garage.url}?code=abc&state=theirs`);
  await expect(page.getByText("That sign-in link expired. Try again.")).toBeVisible();
  expect(garage.calls).toHaveLength(0);
});

test("the API ending the sign-in goes back to the sign-in screen", async ({ page, garage }) => {
  await signedIn(page);
  await page.goto(garage.url);
  await expect(page.getByRole("heading", { name: "Closed" })).toBeVisible();
  garage.override = () => ({ status: 401, body: { error: "unauthorized", message: "no" } });
  await expect(page.getByRole("button", { name: "Sign in" })).toBeVisible();
  expect(await page.evaluate(session)).toBeNull();
});

test("an outage at Cognito never signs anyone out", async ({ page, garage }) => {
  await signedIn(page, -5); // expired
  await page.route("https://auth.test/oauth2/token", (r) => r.abort());
  garage.override = () => ({ status: 401, body: { error: "unauthorized", message: "no" } });
  await page.goto(garage.url);
  await expect(page.getByText("Can't reach the garage")).toBeVisible();
  expect(await page.evaluate(session)).toMatchObject({ refresh: "refresh-1" });
});

test("a token refresh that finishes after Sign out doesn't sign back in", async ({ page, garage }) => {
  await signedIn(page);
  await page.goto(`${garage.url}#/settings`);
  await expect(page.getByRole("heading", { name: "Settings" })).toBeVisible();
  let finish: (() => void) | undefined;
  await page.route("https://auth.test/oauth2/token", async (r) => {
    await new Promise<void>((ok) => (finish = ok));
    await r.fulfill({ json: { access_token: "token-2", expires_in: 3600 } });
  });
  // Signing out leaves the app: keep the page here, to see what it does next.
  let leave: (() => void) | undefined;
  await page.route("https://auth.test/oauth2/revoke", async (r) => {
    await new Promise<void>((ok) => (leave = ok));
    await r.fulfill({ status: 200 });
  });
  await page.evaluate(() => {
    const s = JSON.parse(localStorage.getItem("garage.session")!);
    localStorage.setItem("garage.session", JSON.stringify({ ...s, expiresAt: Date.now() }));
  });
  await page.getByRole("link", { name: "Home" }).click(); // its status call needs a new token
  await expect.poll(() => !!finish).toBe(true);
  await page.evaluate(() => (location.hash = "#/settings"));
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect.poll(() => !!leave).toBe(true);
  finish!();
  await page.waitForTimeout(300);
  expect(await page.evaluate(session)).toBeNull();
  leave!();
});

test("a paused person sees why, and no door", async ({ page, garage }) => {
  await signedIn(page);
  garage.override = () => ({ status: 403, body: { error: "restricted", message: "Your access is paused." } });
  await page.goto(garage.url);
  await expect(page.getByRole("heading", { name: "Access paused" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Open", exact: true })).toHaveCount(0);
});
