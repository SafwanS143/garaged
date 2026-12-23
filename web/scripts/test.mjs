// Runs vitest from the folder's real path. On Windows, a shell opened on
// "c:\..." (VS Code does it) makes vitest load itself twice, as c:\ and C:\,
// and every file fails with "Cannot read properties of undefined (reading 'config')".
import { spawnSync } from "node:child_process";
import { realpathSync } from "node:fs";
import { join } from "node:path";

const root = realpathSync.native(join(import.meta.dirname, ".."));
const r = spawnSync(process.execPath, [join(root, "node_modules/vitest/vitest.mjs"), "run", ...process.argv.slice(2)], { cwd: root, stdio: "inherit" });
process.exit(r.status ?? 1);
