import { defineConfig } from "vitest/config";
import preact from "@preact/preset-vite";

export default defineConfig({
  plugins: [preact()],
  test: { include: ["src/**/*.test.ts"] }, // e2e/ is Playwright's
  build: { target: "es2022", sourcemap: false },
  server: {
    port: 5173,
    strictPort: true,
    // Dev: API_ORIGIN=https://<id>.execute-api.ca-central-1.amazonaws.com npm run dev
    proxy: process.env.API_ORIGIN
      ? Object.fromEntries(
          ["/doors", "/me", "/admin", "/push"].map((p) => [p, { target: process.env.API_ORIGIN, changeOrigin: true }]),
        )
      : undefined,
  },
});
