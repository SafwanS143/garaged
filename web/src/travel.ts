// The door's travel times (docs/maintenance.md), worded and scaled for the
// Device health card. No DOM here, so it's tested on its own.

import type { Tone } from "./logic";

export interface TravelPoint {
  at: number;
  travel_s: number;
  /** brought to the baseline's temperature; the same as travel_s before there is one */
  normal_s: number;
  outdoor_c: number | null;
}

export interface TravelDir {
  status: "collecting" | "ok" | "watch" | "alert" | "no_baseline";
  runs: number;
  needed: number;
  slow_7d: number;
  points: TravelPoint[];
  drift_s?: number;
  recent_s?: number;
  watch_s?: number;
  alert_s?: number;
  baseline?: { median_s: number; t_min_c: number; t_max_c: number; runs: number; fitted_at: number };
}

export interface Travel {
  checked_at: number;
  outdoor_c: number | null;
  cycles: number;
  counting_since?: number;
  timeouts_7d: number;
  up: TravelDir;
  down: TravelDir;
}

const secs = (v: number) => `${v.toFixed(1)} s`;
const signed = (v: number) => `${v < 0 ? "−" : "+"}${Math.abs(v).toFixed(2)} s`;

function middle(v: number[]): number {
  const s = [...v].sort((a, b) => a - b);
  const m = s.length >> 1;
  return s.length % 2 ? s[m]! : (s[m - 1]! + s[m]!) / 2;
}

/** One line on how a direction is doing. */
export function travelText(d: TravelDir): { text: string; tone: Tone } {
  switch (d.status) {
    case "collecting": {
      if (!d.points.length) return { text: `Learning what's normal · ${d.runs} of ${d.needed} runs`, tone: "gray" };
      const now = secs(middle(d.points.slice(-20).map((p) => p.normal_s)));
      return { text: `${now} · learning what's normal, ${Math.min(d.runs, d.needed)} of ${d.needed} runs`, tone: "gray" };
    }
    case "no_baseline":
      return { text: "Not judged: today is far outside the temperatures it knows", tone: "gray" };
    case "ok":
      return { text: `${secs(d.recent_s ?? 0)} · normal (${signed(d.drift_s ?? 0)})`, tone: "teal" };
    case "watch":
      return { text: `${secs(d.recent_s ?? 0)} · a little slower than usual (${signed(d.drift_s ?? 0)})`, tone: "amber" };
    case "alert":
      return { text: `${secs(d.recent_s ?? 0)} · slower than usual (${signed(d.drift_s ?? 0)}). Check the tracks and rollers.`, tone: "coral" };
  }
}

/** The chart's vertical range in seconds. Never narrower than a second, so
 * this door's ±0.02 s doesn't look like a storm, and one stuck run (capped at
 * +2 s) doesn't flatten everything else. */
export function travelRange(d: TravelDir): { lo: number; hi: number; mid: number } {
  const v = d.points.map((p) => p.normal_s);
  const mid = d.baseline?.median_s ?? (v.length ? middle(v) : 0);
  const lo = Math.max(mid - 2, Math.min(mid - 0.4, ...v));
  const hi = Math.min(mid + 2, Math.max(mid + (d.alert_s ?? 0.5) + 0.1, ...v));
  return { lo, hi, mid };
}

export interface Dot { x: number; y: number; p: TravelPoint }

/** Each run's place in a w x h box: time across (the first run to now), slower
 * is higher. */
export function travelDots(d: TravelDir, now: number, w: number, h: number, pad = 5): Dot[] {
  if (!d.points.length) return [];
  const { lo, hi } = travelRange(d);
  const t0 = d.points[0]!.at;
  const span = Math.max(now - t0, 3600);
  return d.points.map((p) => ({
    x: pad + ((p.at - t0) / span) * (w - 2 * pad),
    y: h - pad - ((Math.min(hi, Math.max(lo, p.normal_s)) - lo) / (hi - lo)) * (h - 2 * pad),
    p,
  }));
}

export function nearestDot(dots: Dot[], x: number): Dot | undefined {
  return dots.reduce<Dot | undefined>((best, d) => (!best || Math.abs(d.x - x) < Math.abs(best.x - x) ? d : best), undefined);
}

/** "Dec 17, 8:42 PM: 12.84 s at 0 °C" */
export function pointText(p: TravelPoint): string {
  const when = new Date(p.at * 1000).toLocaleString("en-CA", { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
  return `${when}: ${p.travel_s.toFixed(2)} s${p.outdoor_c === null ? "" : ` at ${Math.round(p.outdoor_c)} °C`}`;
}

export function cyclesText(t: Travel): string {
  if (!t.counting_since) return "None counted yet";
  const since = new Date(t.counting_since * 1000).toLocaleDateString("en-CA", { month: "short", day: "numeric", year: "numeric" });
  return `${t.cycles.toLocaleString("en-CA")} since ${since}`;
}
