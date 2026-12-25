// The door's rules as the app shows them: which button for which state, what
// the labels say. Pure functions, unit-tested in logic.test.ts.

export type DoorState = "CLOSED" | "OPENING" | "OPEN" | "CLOSING" | "PARTIAL" | "UNKNOWN" | "FAULT";
export type Intent = "open" | "close" | "stop" | "press";
export type Tone = "teal" | "amber" | "blue" | "gray" | "coral";
export type IconName =
  | "closed" | "open" | "partial" | "up" | "down" | "stop" | "power" | "warn" | "question" | "clock" | "offline";

export interface Status {
  state: DoorState;
  state_since: number; // unix seconds
  source: string; // "app (Mom)", "voice (Dad's iPhone)", "local", "cli"
  reason: string;
  online: boolean;
  report_age_s: number;
  fault?: string;
  /** The door reversed by itself while closing: the Pi refuses remote close until a local press. */
  close_paused?: boolean;
  health?: Health;
  /** "disconnected": IoT Core says the Pi dropped since its last report */
  link?: string;
  /** where the app finds the Pi on home Wi-Fi (docs/lan.md); admins also get the list's state */
  lan?: {
    ip: string;
    port: number;
    fingerprint: string;
    host?: string;
    acl?: { present: boolean; fresh: boolean; age_s: number | null; max_age_s: number; people: number; keys: number };
    queued?: number;
  };
}

/** The Pi's own readings, from its 5-minute heartbeat (device/garaged/health.py). */
export interface Health {
  cpu_c?: number;
  wifi_dbm?: number;
  wifi_drops_24h?: number;
  wifi_drops?: number;
  uptime_s?: number;
  mqtt_connects?: number;
  camera_fps?: number;
  camera_restarts?: number;
  /** the night watch (docs/vision.md) */
  vision?: { state: string; looks?: number; cats?: number; ms?: number; model?: string; error?: string };
}

export interface Action {
  label: string;
  intent: Intent | null; // null: disabled
  kind: "primary" | "neutral" | "caution" | "disabled";
  icon: IconName;
  confirm?: Confirm; // behind a "Press the garage button?" style sheet
  help?: string;
  /** "Press anyway" after the Pi's camera said the door looked like it was moving. */
  confirmMotion?: boolean;
}

export interface Confirm {
  title: string;
  body: string;
}

const pressConfirm: Confirm = {
  title: "Press the garage button?",
  body: "The door is stopped part-way. One press starts it moving, and it may go up or down. Make sure nothing is under it.",
};

/** The Pi's camera thought the door was moving, so it didn't press (docs/v2.md). */
export const pressAnyway: Action = {
  label: "Press anyway",
  intent: "press",
  kind: "caution",
  icon: "power",
  confirmMotion: true,
  confirm: {
    title: "Door looks like it's moving",
    body: "The camera sees the door moving, so the button wasn't pressed: someone may have just started it with the wall button or a remote. A press now would stop it. Check the camera first. Press anyway?",
  },
};

/** What the app says after the Pi answered a command. "ask": show pressAnyway. */
export function ackOutcome(ack: { ok: boolean; code: string; message: string; motion_check?: string }):
  { text: string; error?: boolean; ask?: boolean } {
  if (ack.code === "moving") return { text: "The door looks like it's moving.", error: true, ask: true };
  if (ack.code === "pressed" && ack.motion_check === "unavailable") {
    return { text: "Pressed. The camera couldn't check the door first." };
  }
  return { text: sentence(ack.message), error: !ack.ok };
}

/** "already closed" -> "Already closed." */
export function sentence(s: string): string {
  if (!s) return "";
  const t = s.charAt(0).toUpperCase() + s.slice(1);
  return /[.!?]$/.test(t) ? t : `${t}.`;
}

export interface DoorView {
  label: string;
  tone: Tone;
  icon: IconName;
  meta: string;
  by: string;
  action: Action;
  moving: boolean;
  progress: number; // 0..1, moving states only
  secondsLeft: number;
  banner?: { tone: Tone; title: string; body: string };
}

/** Measured on the installed door: 12.3-13.4 s end to end. */
export const TRAVEL_S = 13;

/** "for 3 h 12 min", "for 42 min", "Just now". */
export function forHowLong(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  if (s < 60) return "Just now";
  const m = Math.floor(s / 60);
  if (m < 60) return `for ${m} min`;
  const h = Math.floor(m / 60);
  if (h < 48) return m % 60 ? `for ${h} h ${m % 60} min` : `for ${h} h`;
  return `for ${Math.floor(h / 24)} days`;
}

/** "2:31 PM" */
export function clockTime(unix: number): string {
  return new Date(unix * 1000).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
}

/** Who moved the door, in words. `me` is the signed-in person's name. */
export function sourceLabel(source: string, me = ""): string {
  if (!source) return "";
  if (source === "local") return "Wall button or remote";
  if (source === "cli") return "The garage Pi";
  const home = /^app \((.+), at home\)$/.exec(source);
  if (home) return home[1] === me ? "You, over home Wi-Fi" : `${home[1]}, over home Wi-Fi`;
  const app = /^app \((.+)\)$/.exec(source);
  if (app) return app[1] === me ? "You, from the app" : `${app[1]}, from the app`;
  const voice = /^voice \((.+)\)$/.exec(source);
  if (voice) return `${voice[1]}, by voice`;
  const google = /^google \((.+)\)$/.exec(source);
  if (google) return google[1] === me ? "You, with Google" : `${google[1]}, with Google`;
  return source;
}

/** What's wrong with a new Google Home PIN, or "" (the API's rule, api/internal/api/google.go). */
export function pinProblem(pin: string): string {
  if (!/^\d{4,8}$/.test(pin)) return "The PIN must be 4 to 8 digits.";
  let same = true, up = true, down = true;
  for (let i = 1; i < pin.length; i++) {
    const d = pin.charCodeAt(i) - pin.charCodeAt(i - 1);
    same &&= d === 0;
    up &&= d === 1;
    down &&= d === -1;
  }
  return same || up || down ? "That PIN is too easy to guess." : "";
}

const tones: Record<DoorState, Tone> = {
  CLOSED: "teal",
  OPEN: "amber",
  OPENING: "blue",
  CLOSING: "blue",
  PARTIAL: "amber",
  UNKNOWN: "gray",
  FAULT: "coral",
};

/** Everything Home shows about the door, from the last status and the clock. */
export function doorView(s: Status, now: number, me = ""): DoorView {
  const since = now - s.state_since;
  const by = `${sourceLabel(s.source, me)} · ${clockTime(s.state_since)}`;
  const moving = s.state === "OPENING" || s.state === "CLOSING";
  const progress = moving ? Math.min(0.98, Math.max(0, since / TRAVEL_S)) : 0;
  const secondsLeft = Math.max(1, Math.round(TRAVEL_S - since));
  const base = { tone: tones[s.state], moving, progress, secondsLeft, by };

  let v: DoorView;
  switch (s.state) {
    case "CLOSED":
      v = { ...base, label: "Closed", icon: "closed", meta: forHowLong(since),
        action: { label: "Open", intent: "open", kind: "primary", icon: "up" } };
      break;
    case "OPEN":
      v = { ...base, label: "Open", icon: "open", meta: forHowLong(since),
        by: s.reason === "reversal" ? `Went back up while closing · ${clockTime(s.state_since)}` : by,
        action: { label: "Close", intent: "close", kind: "primary", icon: "down" } };
      break;
    case "OPENING":
      v = { ...base, label: "Opening", icon: "up", meta: `About ${secondsLeft} s to go`,
        action: { label: "Stop", intent: "stop", kind: "neutral", icon: "stop", help: "Stops the door where it is." } };
      break;
    case "CLOSING":
      // This opener reverses on a press while closing (checked Dec 15).
      v = { ...base, label: "Closing", icon: "down", meta: `About ${secondsLeft} s to go`,
        action: { label: "Reverse", intent: "stop", kind: "neutral", icon: "up",
          help: "Sends the door back up. It can't stop mid-close." } };
      break;
    case "PARTIAL":
      v = { ...base, label: "Part-way open", icon: "partial", meta: forHowLong(since),
        by: s.reason === "travel_timeout" ? `Stopped before reaching the end · ${clockTime(s.state_since)}` : by,
        action: { label: "Press the button", intent: "press", kind: "caution", icon: "power", confirm: pressConfirm,
          help: "Check the camera first. The door may go up or down." } };
      break;
    case "FAULT":
      v = { ...base, label: "Sensor problem", icon: "warn", meta: "Both door sensors are on at once",
        by: "Use the camera to see where the door is",
        action: { label: "Press the button", intent: "press", kind: "caution", icon: "power", confirm: pressConfirm } };
      break;
    default:
      v = { ...base, label: "Checking…", icon: "question", meta: "The garage just restarted",
        by: "Waiting for a door sensor",
        action: { label: "Wait a moment", intent: null, kind: "disabled", icon: "clock" } };
  }

  // After a reversal the Pi refuses close by voice (Siri, Google), not from
  // the app: here the person can check the live camera first.
  if (s.close_paused && (s.state === "OPEN" || s.state === "PARTIAL")) {
    v = {
      ...v,
      action: s.state === "OPEN"
        ? { ...v.action, kind: "caution",
            help: "Check the camera first: the door went back up on its own.",
            confirm: { title: "Close the garage?",
              body: "The door went back up on its own the last time it closed. Check the camera and make sure nothing is under it." } }
        : v.action,
      banner: { tone: "coral", title: "The door went back up while closing",
        body: "The photo eye or something in the way sent it back up. Check the camera before closing it. Siri and Google can't close it until it's closed from here or with the wall button." },
    };
  }

  if (!s.online) {
    const mins = Math.max(1, Math.round(s.report_age_s / 60));
    v = {
      ...v, tone: "gray", moving: false, progress: 0,
      meta: `Last known, ${mins} min ago`,
      action: { ...v.action, intent: null, kind: "disabled", help: undefined, confirm: undefined },
      banner: { tone: "gray", title: "Can't reach the garage",
        body: `No word from it for ${mins} min. The buttons come back when it reconnects.` },
    };
  }
  return v;
}

// -- the drawing of the door (components/Door.tsx) ------------------------------------------

export interface Drawn {
  state: DoorState;
  /** how open it was drawn when this state began */
  from: number;
  /** how open to draw it now, 0..1 */
  open: number;
}

/** How open to draw the door. There's no sensor between the ends, so a move
 * is drawn at the door's measured speed, from wherever it was last drawn: a
 * door sent back up half-way starts from half-way. */
export function drawDoor(was: Drawn | null, state: DoorState, since: number): Drawn {
  const moved = was?.state === "OPENING" || was?.state === "CLOSING" || was?.state === "PARTIAL";
  const from = was?.state === state ? was.from
    : was && moved ? was.open
    : state === "OPENING" ? 0 : state === "CLOSING" ? 1 : 0.5;
  const run = Math.max(0, since) / TRAVEL_S;
  const open = {
    CLOSED: 0,
    OPEN: 1,
    OPENING: Math.min(0.98, from + run),
    CLOSING: Math.max(0.02, from - run),
    PARTIAL: Math.min(0.85, Math.max(0.15, from)),
    UNKNOWN: 0,
    FAULT: 0,
  }[state];
  return { state, from, open };
}

// -- device health (admin) --------------------------------------------------------------

export interface HealthRow {
  label: string;
  value: string;
  warn?: boolean;
}

/** The device-health card's rows, from the last status. */
export function healthRows(s: Status, version = ""): HealthRow[] {
  const h = s.health ?? {};
  const rows: HealthRow[] = [];
  const age = Math.round(s.report_age_s / 60);
  rows.push({ label: "Garage Pi", value: s.online ? `Online · reported ${age < 1 ? "just now" : `${age} min ago`}` : `Offline · last report ${age} min ago`, warn: !s.online });
  if (h.cpu_c !== undefined) rows.push({ label: "CPU temperature", value: `${h.cpu_c.toFixed(1)} °C`, warn: h.cpu_c < 3 || h.cpu_c > 75 });
  if (h.wifi_dbm !== undefined) {
    const q = h.wifi_dbm >= -55 ? "strong" : h.wifi_dbm >= -67 ? "good" : h.wifi_dbm >= -75 ? "weak" : "very weak";
    rows.push({ label: "Wi-Fi signal", value: `${h.wifi_dbm} dBm · ${q}`, warn: h.wifi_dbm < -75 });
  }
  if (h.wifi_drops_24h !== undefined) rows.push({ label: "Wi-Fi drops, 24 h", value: String(h.wifi_drops_24h), warn: h.wifi_drops_24h > 3 });
  if (h.uptime_s !== undefined) {
    const d = Math.floor(h.uptime_s / 86400), hr = Math.floor((h.uptime_s % 86400) / 3600);
    rows.push({ label: "Up for", value: d ? `${d} d ${hr} h` : `${hr} h ${Math.floor((h.uptime_s % 3600) / 60)} min` });
  }
  if (h.camera_fps !== undefined) {
    // Always on since v2: about 5 fps idle, 10-15 while someone watches live.
    const restarts = h.camera_restarts ? ` · ${h.camera_restarts} restart${h.camera_restarts === 1 ? "" : "s"}` : "";
    rows.push({ label: "Camera", value: h.camera_fps > 0 ? `Running · ${h.camera_fps} fps${restarts}` : `Not running${restarts}`, warn: h.camera_fps <= 0 });
  }
  // "off" before it's set up says nothing worth a row.
  if (h.vision && h.vision.state !== "off") {
    const v = h.vision;
    const name = { watching: "Watching now", waiting: "Waiting for its hours", stopped: "Not running", error: "Not working" }[v.state] ?? v.state;
    const cats = v.cats ? ` · ${v.cats} cat${v.cats === 1 ? "" : "s"} seen` : "";
    const why = v.state === "error" && v.error ? `: ${v.error}` : cats;
    rows.push({ label: "Night watch", value: name + why, warn: v.state === "error" || v.state === "stopped" });
  }
  if (s.close_paused) rows.push({ label: "Voice close", value: "Paused after a reversal", warn: true });
  if (version) rows.push({ label: "Software", value: `garaged ${version}` });
  return rows;
}

// -- activity ----------------------------------------------------------------------

export interface ApiEvent {
  at: number;
  /** lan: a tap over home Wi-Fi, uploaded once the Pi was back online */
  kind: "state" | "view" | "live" | "lan" | "cat";
  /** state events: the new state; lan: the intent */
  state?: DoorState | Intent;
  source: string;
  reason?: string;
  /** lan: the Pi's clock may have been wrong (a power cut) */
  approx?: boolean;
  /** cat: the id of its photo, for 7 days */
  photo?: string;
}

export interface ActivityItem {
  at: number;
  title: string;
  who: string;
  icon: IconName | "camera" | "wifi" | "cat";
  tone: Tone;
  photo?: string;
}

/** Turn the API's events into rows: resting states only (the moves in
 * between are implied), and repeated camera checks (photos or live video) by
 * one person within 10 minutes merged into one row. */
export function activityItems(events: ApiEvent[], me = ""): ActivityItem[] {
  const out: ActivityItem[] = [];
  for (const e of [...events].sort((a, b) => b.at - a.at)) {
    const who = sourceLabel(e.source, me);
    if (e.kind === "lan") {
      // The person's name, not a source string.
      const verb = { open: "Opened", close: "Closed", stop: "Stopped", press: "Pressed the button" }[e.state as Intent] ?? "Used the door";
      const title = e.reason === "pressed" ? verb : `Tried: ${verb.toLowerCase()}`;
      const whom = e.source === me ? "You" : e.source;
      out.push({ at: e.at, title, who: `${whom}, at home (offline)${e.approx ? " · time approximate" : ""}`, icon: "wifi", tone: "blue" });
      continue;
    }
    if (e.kind === "cat") {
      out.push({ at: e.at, title: "Cat in the garage", who: "Seen by the camera", icon: "cat", tone: "amber", photo: e.photo });
      continue;
    }
    if (e.kind === "view" || e.kind === "live") {
      const title = e.kind === "live" ? "Watched live" : "Checked the camera";
      const prev = out[out.length - 1];
      if (prev && prev.icon === "camera" && prev.who === who && prev.at - e.at < 600) {
        if (e.kind === "live") prev.title = title; // watching live is the bigger news
        continue;
      }
      out.push({ at: e.at, title, who, icon: "camera", tone: "gray" });
      continue;
    }
    switch (e.state) {
      case "CLOSED":
        out.push({ at: e.at, title: "Closed", who, icon: "closed", tone: "teal" });
        break;
      case "OPEN":
        out.push(e.reason === "reversal"
          ? { at: e.at, title: "Went back up while closing", who: "Photo eye, obstruction or wall button", icon: "warn", tone: "coral" }
          : { at: e.at, title: "Opened", who, icon: "open", tone: "amber" });
        break;
      case "PARTIAL":
        out.push({ at: e.at, title: "Stopped part-way", who, icon: "partial", tone: "amber" });
        break;
      case "FAULT":
        out.push({ at: e.at, title: "Sensor problem", who: "Both sensors on at once", icon: "warn", tone: "coral" });
        break;
    }
  }
  return out;
}

/** For each row (newest first): was the door open from then until the next
 * thing that happened? Draws the amber stretches of the Activity timeline.
 * Unknown before the first move in the list counts as not open. */
export function openAfter(items: ActivityItem[]): boolean[] {
  const out: boolean[] = [];
  let open = false;
  for (let i = items.length - 1; i >= 0; i--) {
    const { icon, title } = items[i]!;
    if (icon === "closed" || title === "Closed") open = false;
    else if (icon === "open" || icon === "partial" || title === "Opened" || title === "Went back up while closing") open = true;
    out[i] = open;
  }
  return out;
}

/** "Today", "Yesterday", or "Mon, Dec 14". */
export function dayLabel(unix: number, now: number): string {
  const d = new Date(unix * 1000);
  const today = new Date(now * 1000);
  const days = Math.round(
    (new Date(today.toDateString()).getTime() - new Date(d.toDateString()).getTime()) / 86_400_000,
  );
  if (days === 0) return "Today";
  if (days === 1) return "Yesterday";
  return d.toLocaleDateString([], { weekday: "short", month: "short", day: "numeric" });
}

// -- alert settings ------------------------------------------------------------------

/** The steppers move in 15-minute steps. */
export const ALERT_STEP = 15;

export interface Range {
  min: number;
  max: number;
}

/** Stepper value, as the design shows it: "90 min", "2 h", "2 h 15", "Off". */
export function minutesLabel(m: number): string {
  if (m === 0) return "Off";
  if (m < 120) return `${m} min`;
  return m % 60 ? `${Math.floor(m / 60)} h ${m % 60}` : `${m / 60} h`;
}

/** "45 min", "1 h", "1 h 30 min": for sentences. */
export function minutesWords(m: number): string {
  if (m < 60) return `${m} min`;
  return m % 60 ? `${Math.floor(m / 60)} h ${m % 60} min` : `${m / 60} h`;
}

/** One tap on "Alert when open for": the next 15-minute mark, within range.
 * A value off the grid (2, set while testing) snaps onto it. */
export function stepAlert(v: number, dir: 1 | -1, r: Range): number {
  const next = dir > 0 ? Math.floor(v / ALERT_STEP) * ALERT_STEP + ALERT_STEP : Math.ceil(v / ALERT_STEP) * ALERT_STEP - ALERT_STEP;
  return Math.min(r.max, Math.max(r.min, next));
}

/** One tap on "Then remind every": below the minimum is Off (0). */
export function stepReminder(v: number, dir: 1 | -1, r: Range): number {
  if (dir > 0) return v === 0 ? r.min : Math.min(r.max, Math.floor(v / ALERT_STEP) * ALERT_STEP + ALERT_STEP);
  return v <= r.min ? 0 : Math.max(r.min, Math.ceil(v / ALERT_STEP) * ALERT_STEP - ALERT_STEP);
}

/** What everyone with alerts on will get, in one line. */
export function alertSummary(alertMin: number, reminderMin: number): string {
  const then = reminderMin ? `, then every ${minutesWords(reminderMin)} until it's closed` : "";
  return `You'll get one when it's been open ${minutesWords(alertMin)}${then}.`;
}

// -- cat alerts (docs/vision.md) ----------------------------------------------------------

export const CAT_COOLDOWN_STEP = 10;

export function stepCooldown(v: number, dir: 1 | -1, r: Range): number {
  return Math.min(r.max, Math.max(r.min, Math.round(v / CAT_COOLDOWN_STEP) * CAT_COOLDOWN_STEP + dir * CAT_COOLDOWN_STEP));
}

/** The hours with one end changed, or null if that isn't a usable range
 * (a cleared field, or both ends the same). */
export function changeHours(hours: string, end: "from" | "to", time: string): string | null {
  const [from, to] = hours.split("-");
  const next = end === "from" ? [time, to] : [from, time];
  return /^\d\d:\d\d$/.test(time) && next[0] !== next[1] ? next.join("-") : null;
}

/** The cat a notification points at: "#/activity?cat=d-1798000000000". */
export function catFromHash(hash: string): string | null {
  return /^#\/activity\?cat=(d-\d{13})$/.exec(hash)?.[1] ?? null;
}
