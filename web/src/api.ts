// The garaged API (docs/api.md), with the signed-in person's access token.

import { accessToken, forget } from "./auth";
import { apiRoot, config } from "./config";
import type { ApiEvent, Intent, Status } from "./logic";

export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message);
  }
}

/** Called when the API says the sign-in is no longer valid. */
let onSignedOut = () => {};
export const setSignedOutHandler = (fn: () => void) => (onSignedOut = fn);

async function call<T>(method: "GET" | "POST" | "PUT" | "DELETE", url: string, body?: unknown): Promise<T> {
  const token = await accessToken();
  if (!token) {
    onSignedOut();
    throw new ApiError(401, "signed_out", "Sign in again.");
  }
  let r: Response;
  try {
    r = await fetch(url, {
      method,
      headers: { Authorization: `Bearer ${token}`, ...(body ? { "Content-Type": "application/json" } : {}) },
      body: body ? JSON.stringify(body) : undefined,
      cache: "no-store",
    });
  } catch {
    throw new ApiError(0, "network", "No connection. Check your signal and try again.");
  }
  const data = await r.json().catch(() => ({}));
  if (!r.ok) {
    if (r.status === 401) {
      forget();
      onSignedOut();
    }
    throw new ApiError(r.status, data.error ?? "error", data.message ?? `Something went wrong (${r.status}).`);
  }
  return data as T;
}

const door = config.apiUrl;

export interface Ack {
  ok: boolean;
  code: string;
  message: string;
  state: string;
  done_at: number;
  /** A press while part-way: the Pi's camera check (still, moving, unavailable, skipped). */
  motion_check?: string;
}

export interface CommandResult {
  id: string;
  ack: Ack | null;
  timings: { api_to_pi_ms?: number } | null;
}

export interface SnapshotResult {
  status: "pending" | "ready" | "failed";
  url?: string;
  taken_at?: number;
  message?: string;
}

export interface LiveInfo {
  id: string;
  signaling_url: string;
  client_id: string;
  ice_servers: RTCIceServer[];
  renew_every_s: number;
  idle_s: number;
  max_s: number;
}

export interface Me {
  kind: "person" | "key";
  name: string;
  admin: boolean;
  /** null: unknown (a sign-in from before the app could ask) */
  passkeys: number | null;
  /** Google Home is set up for this garage */
  google_home?: boolean;
  /** people only: whether they've set a Google Home PIN */
  google_pin?: boolean;
}

export interface Key {
  id: string;
  name: string;
  owner: string;
  scope: "operate" | "close-only";
  status: "active" | "restricted" | "revoked";
  created_at: string;
  last_used_at: string;
  secret?: string; // only when just created
}

export interface Person {
  id: string;
  name: string;
  email: string;
  role: "admin" | "family";
  status: "active" | "restricted" | "removed";
  you: boolean;
}

export interface AlertSettings {
  open_alert_min: number;
  open_reminder_min: number; // 0 = off
  updated_at?: string;
  updated_by?: string;
  limits: {
    open_alert_min: { min: number; max: number };
    open_reminder_min: { min: number; max: number; off: number };
  };
}

export type SettingsChange = Partial<Pick<AlertSettings, "open_alert_min" | "open_reminder_min">>;

export const api = {
  me: () => call<Me>("GET", `${apiRoot}/me`),
  status: () => call<Status>("GET", `${door}/status`),
  command: (intent: Intent, confirmMotion = false) =>
    call<{ id: string }>("POST", `${door}/commands`, confirmMotion ? { intent, confirm_motion: true } : { intent }),
  commandResult: (id: string) => call<CommandResult>("GET", `${door}/commands/${id}`),
  snapshot: () => call<{ id: string }>("POST", `${door}/snapshots`),
  snapshotResult: (id: string) => call<SnapshotResult>("GET", `${door}/snapshots/${id}`),
  events: () => call<{ events: ApiEvent[] }>("GET", `${door}/events`),
  live: () => call<LiveInfo>("POST", `${door}/live`, {}),
  liveRenew: () => call<{ status: string }>("POST", `${door}/live`, { renew: true }),

  keys: () => call<{ keys: Key[] }>("GET", `${apiRoot}/admin/keys`),
  createKey: (name: string, scope: Key["scope"]) => call<Key>("POST", `${apiRoot}/admin/keys`, { name, scope }),
  keyAction: (id: string, action: "restrict" | "allow" | "revoke") =>
    call<{ status: Key["status"] }>("POST", `${apiRoot}/admin/keys/${id}/${action}`),
  people: () => call<{ people: Person[] }>("GET", `${apiRoot}/admin/people`),
  invite: (name: string, email: string, admin: boolean) =>
    call<Person & { message: string }>("POST", `${apiRoot}/admin/people`, { name, email, admin }),
  personAction: (id: string, action: "restrict" | "allow" | "remove") =>
    call<{ status: Person["status"] }>("POST", `${apiRoot}/admin/people/${id}/${action}`),

  settings: () => call<AlertSettings>("GET", `${door}/settings`),
  saveSettings: (change: SettingsChange) => call<AlertSettings>("PUT", `${door}/settings`, change),
  pushKey: () => call<{ public_key: string }>("GET", `${apiRoot}/push/key`),
  pushSubscribe: (sub: PushSubscriptionJSON) => call<{ id: string }>("POST", `${apiRoot}/push/subscriptions`, sub),
  pushUnsubscribe: (id: string) => call<{ id: string }>("DELETE", `${apiRoot}/push/subscriptions/${id}`),
  setGooglePin: (pin: string) => call<{ google_pin: boolean }>("PUT", `${apiRoot}/me/google-pin`, { pin }),
  removeGooglePin: () => call<{ google_pin: boolean }>("DELETE", `${apiRoot}/me/google-pin`),
  pushTest: () => call<{ sent: number; removed: number; failed: number }>("POST", `${apiRoot}/push/test`),
};

export const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
