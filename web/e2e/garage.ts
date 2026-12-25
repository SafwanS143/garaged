// A fake garage for the browser tests: the website, the API (docs/api.md) and
// a door, in this process, one per test. Tests change `garage` to set a scene
// and read `garage.calls` to see what the app really asked for.

import { readFile } from "node:fs/promises";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { extname, join, normalize } from "node:path";
import { test as base, expect, type Page } from "@playwright/test";

const DIST = join(import.meta.dirname, "..", "dist-e2e");
const TYPES: Record<string, string> = {
  ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml",
  ".png": "image/png", ".webmanifest": "application/manifest+json", ".woff2": "font/woff2",
};

export interface Call {
  method: string;
  path: string;
  body: any;
  auth: string;
}

type Reply = { status?: number; body: unknown };
type Route = (call: Call) => Reply | Promise<Reply | undefined> | undefined;

export const nowS = () => Date.now() / 1000;
export const PI = { ip: "192.0.2.5", port: 4433, fingerprint: Array(32).fill("AB").join(":") };

export class Garage {
  calls: Call[] = [];
  me: Record<string, unknown> = { kind: "person", name: "Mom", admin: false, passkeys: 1, home_access: false, lan_keys: [] };
  cats: Record<string, unknown> = { on: false, hours: "02:00-04:00", cooldown_min: 30, limits: { cooldown_min: { min: 10, max: 240 } } };
  status: Record<string, unknown> = {
    state: "CLOSED", state_since: nowS() - 600, source: "local", reason: "", online: true, report_age_s: 20,
  };
  /** The Pi's answer to a command. */
  ack: Record<string, unknown> = { ok: true, code: "pressed", message: "pressed" };
  settings = {
    open_alert_min: 90, open_reminder_min: 60,
    limits: {
      open_alert_min: { min: 15, max: 720 }, open_reminder_min: { min: 15, max: 720, off: 0 },
    },
  };
  events: Record<string, unknown>[] = [];
  people: Record<string, unknown>[] = [];
  keys: Record<string, unknown>[] = [];
  /** Tests answer a request themselves; undefined falls through. */
  override: Route = () => undefined;
  /** Website files served as an error instead. */
  site: (path: string) => number | undefined = () => undefined;
  /** No answer at all, like a dead internet connection. */
  down = false;
  /** Connections open but nothing ever answers. */
  hang = false;
  /** Changes the page as served, like a new version. */
  page = (html: string) => html;
  private commands = new Map<string, unknown>();
  private server = createServer((q, r) => void this.serve(q, r));

  async start() {
    await new Promise<void>((ok) => this.server.listen(0, "127.0.0.1", ok));
  }
  async stop() {
    this.server.closeAllConnections();
    await new Promise((ok) => this.server.close(ok));
  }
  /** localhost, not 127.0.0.1: passkeys and service workers need it. */
  get url() {
    return `http://localhost:${(this.server.address() as AddressInfo).port}/`;
  }
  sent(method: string, path: string) {
    return this.calls.filter((c) => c.method === method && c.path === path);
  }

  private async serve(q: IncomingMessage, r: ServerResponse) {
    if (this.down) return void q.socket.destroy();
    if (this.hang) return;
    const path = new URL(q.url ?? "/", "http://x").pathname;
    if (!/^\/(doors|me|admin|push)(\/|$)/.test(path)) return this.file(path, r);
    let raw = "";
    for await (const chunk of q) raw += chunk;
    const call: Call = { method: q.method ?? "", path, body: raw ? JSON.parse(raw) : undefined, auth: q.headers.authorization ?? "" };
    this.calls.push(call);
    const { status = 200, body } = (await this.override(call)) ?? this.api(call);
    if (r.destroyed) return;
    r.writeHead(status, { "Content-Type": "application/json" });
    r.end(JSON.stringify(body));
  }

  private async file(path: string, r: ServerResponse) {
    const error = this.site(path);
    if (error) return void r.writeHead(error, { "Content-Type": "text/html" }).end("<h1>error page</h1>");
    try {
      const name = path === "/" ? "/index.html" : normalize(path);
      const data = await readFile(join(DIST, name));
      r.writeHead(200, { "Content-Type": TYPES[extname(name)] ?? "application/octet-stream" })
        .end(name === "/index.html" ? this.page(data.toString()) : data);
    } catch {
      r.writeHead(404).end();
    }
  }

  private api({ method, path, body }: Call): Reply {
    const admin = path.startsWith("/admin/") || (method === "PUT" && path.endsWith("/settings"));
    if (admin && !this.me.admin) return { status: 403, body: { error: "forbidden", message: "Admins only." } };
    const cmd = /^\/doors\/1\/commands\/(.+)$/.exec(path);
    if (cmd) return { body: { id: cmd[1], ack: this.commands.get(cmd[1]) ?? null, timings: { api_to_pi_ms: 90 } } };
    switch (`${method} ${path}`) {
      case "GET /me": return { body: { cats: this.cats, ...this.me } };
      case "PUT /me/cat-alerts": return { body: { ...Object.assign(this.cats, body), sent_to_garage: true } };
      case "GET /doors/1/status": return { body: { ...this.status } };
      case "GET /doors/1/events": return { body: { events: this.events } };
      case "GET /doors/1/settings": return { body: this.settings };
      case "PUT /doors/1/settings": return { body: Object.assign(this.settings, body) };
      case "GET /admin/people": return { body: { people: this.people } };
      case "GET /admin/keys": return { body: { keys: this.keys } };
      case "POST /doors/1/commands": {
        const id = `c-${this.commands.size + 1}`;
        const moving = { open: "OPENING", close: "CLOSING" }[body.intent as string];
        if (this.ack.ok && moving) {
          Object.assign(this.status, { state: moving, state_since: nowS(), source: `app (${this.me.name})` });
        }
        this.commands.set(id, { state: this.status.state, done_at: nowS(), ...this.ack });
        return { status: 202, body: { id, status: "sent" } };
      }
      case "POST /doors/1/live": return { status: 503, body: { error: "live_off", message: "live video isn't set up" } };
      case "POST /doors/1/snapshots": return { status: 503, body: { error: "no_camera", message: "The camera is off." } };
      default: return { status: 404, body: { error: "not_found", message: `no fake for ${method} ${path}` } };
    }
  }
}

/** Put a session in the app's storage, as after a sign-in. */
export async function signedIn(page: Page, minutes = 60) {
  await page.addInitScript((expiresAt) => {
    if (sessionStorage.getItem("seeded")) return; // once: a reload keeps what the app did
    sessionStorage.setItem("seeded", "1");
    localStorage.setItem("garage.session", JSON.stringify({ access: "token-1", refresh: "refresh-1", expiresAt }));
  }, Date.now() + minutes * 60_000);
}

/** This phone has home access on and knows where the Pi is. */
export async function homeAccess(page: Page, garage: Garage) {
  Object.assign(garage.me, { home_access: true, lan_keys: [{ id: "a2V5", label: "iPhone app", added_at: "2026-12-20T12:00:00Z" }] });
  garage.status.lan = PI;
  await page.addInitScript((pi) => {
    localStorage.setItem("garage.lan.key", JSON.stringify({ id: "a2V5", label: "iPhone app" }));
    localStorage.setItem("garage.lan.target", JSON.stringify(pi));
  }, PI);
}

export const test = base.extend<{ garage: Garage }>({
  garage: async ({ page }, use) => {
    const garage = new Garage();
    await garage.start();
    // Cognito: nothing leaves this machine.
    await page.route("https://auth.test/**", (r) => r.fulfill({ status: 200, contentType: "text/html", body: "sign-in page" }));
    await use(garage);
    await garage.stop();
  },
});
export { expect };
