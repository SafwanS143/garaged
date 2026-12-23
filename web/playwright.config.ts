import { defineConfig } from "@playwright/test";

// Browser tests of the built app against a fake garage (e2e/garage.ts): no
// AWS, no Pi, no door. `npm run e2e` builds dist-e2e/ first.
export default defineConfig({
  testDir: "e2e",
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  workers: process.env.CI ? 2 : 4,
  timeout: 40_000,
  expect: { timeout: 9_000 }, // the app asks for the status every 5 s
  reporter: process.env.CI ? [["list"], ["github"]] : "list",
  outputDir: "node_modules/.cache/playwright",
  use: { viewport: { width: 390, height: 844 }, locale: "en-CA", timezoneId: "America/Toronto", trace: "retain-on-failure" },
});
