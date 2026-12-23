// Which way a tap goes: the cloud, or straight to the Pi on home Wi-Fi
// (docs/lan.md, "Path selection"). Pure functions, tested in lan.test.ts.
//
// Cloud first, always. The app goes to the LAN only when the cloud can't do
// the job: the status call failed or took over 3 s, or it says the Pi is
// offline. It stays on the LAN until a status call succeeds with the Pi
// online. One path per tap: a tap is never retried on the other path.

export type Path = "cloud" | "lan";

/** The slowest status call that still counts as the cloud working. */
export const CLOUD_SLOW_MS = 3000;

export interface StatusOutcome {
  /** the call answered (any HTTP answer from the API, or none) */
  answered: boolean;
  ms: number;
  /** what it said about the Pi; undefined when it didn't answer */
  online?: boolean;
}

export interface PathState {
  path: Path;
  /** why the app is on the LAN, for the banner */
  why?: "no_internet" | "pi_offline";
}

/** The next path, after a status call. `canLan`: this phone has home access
 * on and knows where the Pi is. */
export function nextPath(cur: PathState, s: StatusOutcome, canLan: boolean): PathState {
  const cloudFine = s.answered && s.ms <= CLOUD_SLOW_MS && s.online === true;
  if (cloudFine || !canLan) return { path: "cloud" };
  if (!s.answered || s.ms > CLOUD_SLOW_MS) return { path: "lan", why: "no_internet" };
  if (s.online === false) return { path: "lan", why: "pi_offline" };
  return cur;
}

export function bannerText(p: PathState): { title: string; body: string } | null {
  if (p.path !== "lan") return null;
  if (p.why === "pi_offline") {
    return {
      title: "Garage offline: using home Wi-Fi",
      body: "The garage can't reach the internet, so the app talks to it directly. Works only on home Wi-Fi.",
    };
  }
  return {
    title: "Internet down: using home Wi-Fi",
    body: "The app talks to the garage directly. Works only on home Wi-Fi; the camera needs the internet.",
  };
}

/** Whether to run the readiness probe now: home access on, the cloud fine
 * (the probe is about being ready for when it isn't), at most every 10 min. */
export function probeDue(canLan: boolean, path: Path, lastAt: number | undefined, now: number): boolean {
  return canLan && path === "cloud" && (lastAt === undefined || now - lastAt >= 600_000);
}

/** A label for this phone's LAN passkey, shown in People ("iPhone app"). */
export function phoneLabel(ua: string, standalone: boolean): string {
  const device = /iPhone/.test(ua) ? "iPhone" : /iPad/.test(ua) ? "iPad" : /Android/.test(ua) ? (/SM-|Samsung/i.test(ua) ? "Galaxy" : "Android phone") : "computer";
  if (device === "computer") return "this browser";
  return standalone ? `${device} app` : `${device} browser`;
}

export interface HomeAccessRow {
  label: string;
  value: string;
  warn?: boolean;
}

/** Device health's home-access lines: the Pi's copy of the list, and the
 * last time a phone checked it could reach the Pi directly. */
export function homeAccessRows(
  lan: { acl?: { present: boolean; fresh: boolean; age_s: number | null; people: number; keys: number }; queued?: number } | undefined,
  probe: { ok: boolean; ms: number; at_ms: number; by: string } | undefined,
  now: number,
): HomeAccessRow[] {
  if (!lan) return [];
  const rows: HomeAccessRow[] = [];
  if (probe?.ok) {
    const h = Math.round((now - probe.at_ms) / 3_600_000);
    const when = h < 1 ? "checked within the hour" : h < 48 ? `checked ${h} h ago` : `last checked ${Math.round(h / 24)} days ago`;
    rows.push({ label: "Home access", value: `Ready · ${when}, ${Math.round(probe.ms)} ms`, warn: h >= 7 * 24 });
  } else {
    rows.push({ label: "Home access", value: "Not checked yet: opens on a phone with it on, on home Wi-Fi" });
  }
  const acl = lan.acl;
  if (acl) {
    if (!acl.present) rows.push({ label: "Home access list", value: "Not on the garage yet", warn: acl.keys > 0 });
    else {
      const age = acl.age_s === null ? "age unknown" : acl.age_s < 3600 ? "updated just now" : `${Math.round(acl.age_s / 3600)} h old`;
      rows.push({
        label: "Home access list",
        value: `${acl.keys} phone${acl.keys === 1 ? "" : "s"}, ${acl.people} ${acl.people === 1 ? "person" : "people"} · ${acl.fresh ? age : "too old: home access is off"}`,
        warn: !acl.fresh,
      });
    }
  }
  if (lan.queued) rows.push({ label: "Home Wi-Fi taps to upload", value: String(lan.queued) });
  return rows;
}

/** What the app says after a LAN ack. */
export function lanAckText(ack: { ok: boolean; code: string; message: string; tap_to_relay_ms?: number }): { text: string; error?: boolean } {
  if (ack.ok && ack.code === "pressed") {
    const ms = ack.tap_to_relay_ms;
    // A tap on the LAN reaches the relay in milliseconds: "0.00 s" read like a fault.
    if (ms === undefined) return { text: "Done over home Wi-Fi" };
    return { text: `Done over home Wi-Fi in ${ms < 1000 ? `${Math.max(1, Math.round(ms))} ms` : `${(ms / 1000).toFixed(2)} s`}` };
  }
  if (ack.code === "rate_limited") return { text: "One tap every few seconds. Try again in a moment.", error: true };
  const m = ack.message || "The garage said no.";
  const t = m.charAt(0).toUpperCase() + m.slice(1);
  return { text: /[.!?]$/.test(t) ? t : `${t}.`, error: !ack.ok };
}
