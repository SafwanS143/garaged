// Builds the app for the browser tests into dist-e2e/, with test settings.
// (Set here, not in the shell: Git Bash rewrites "/doors/1" into a Windows path.)
import { build } from "vite";

process.env.VITE_API_URL = "/doors/1";
process.env.VITE_AUTH_DOMAIN = "auth.test";
process.env.VITE_CLIENT_ID = "test-client";
await build({ build: { outDir: "dist-e2e", emptyOutDir: true }, logLevel: "warn" });
