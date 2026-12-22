// What this phone remembers for home access (localStorage: public facts
// only; the passkey's private key never leaves the phone's secure hardware).
//
//   garage.lan.key     this phone's LAN passkey: credential id and label
//   garage.lan.target  where the Pi is: address, port, certificate, mDNS name
//   garage.me          who's signed in, so the app opens with no internet
//   garage.lan.probe   the last readiness probe, sent with the next status call

import type { Me } from "../api";
import { validTarget, type LanTarget } from "./direct";

const KEY = "garage.lan.key";
const TARGET = "garage.lan.target";
const ME = "garage.me";
const PROBE = "garage.lan.probe";

export interface LocalLanKey {
  id: string;
  label: string;
}

function read<T>(k: string): T | null {
  try {
    return JSON.parse(localStorage.getItem(k) ?? "null") as T | null;
  } catch {
    return null;
  }
}

function write(k: string, v: unknown) {
  if (v === null) localStorage.removeItem(k);
  else localStorage.setItem(k, JSON.stringify(v));
}

export const lanKey = () => read<LocalLanKey>(KEY);
export const saveLanKey = (k: LocalLanKey | null) => write(KEY, k);

export function lanTarget(): LanTarget | null {
  const t = read<LanTarget>(TARGET);
  return t && validTarget(t) ? t : null;
}

/** From a status call: the shadow's lan section, if it's usable. */
export function rememberTarget(lan: Partial<LanTarget> | undefined) {
  if (!lan || typeof lan.ip !== "string" || typeof lan.port !== "number" || typeof lan.fingerprint !== "string") return;
  const t: LanTarget = { ip: lan.ip, port: lan.port, fingerprint: lan.fingerprint };
  if (typeof lan.host === "string" && lan.host) t.host = lan.host;
  if (!validTarget(t)) return;
  const old = read<LanTarget>(TARGET);
  if (!old || old.ip !== t.ip || old.port !== t.port || old.fingerprint !== t.fingerprint || old.host !== t.host) write(TARGET, t);
}

export const cachedMe = () => read<Me>(ME);
export const rememberMe = (me: Me) => write(ME, me);

export interface ProbeResult {
  ok: boolean;
  ms: number;
  at: number;
  sent?: boolean;
}

export const lastProbe = () => read<ProbeResult>(PROBE);
export const lanProbeAt = () => lastProbe()?.at;
export const saveProbe = (p: ProbeResult) => write(PROBE, p);

/** The X-Lan-Probe header for the next status call, once per probe. */
export function probeHeader(): string | null {
  const p = lastProbe();
  if (!p || p.sent || !p.ok) return null;
  return `ok=1;ms=${Math.round(p.ms)}`;
}

export function markProbeSent() {
  const p = lastProbe();
  if (p) saveProbe({ ...p, sent: true });
}

/** Signing out forgets all of it (the passkey stays on the phone, unused). */
export function forgetLan() {
  for (const k of [KEY, TARGET, ME, PROBE]) localStorage.removeItem(k);
}
