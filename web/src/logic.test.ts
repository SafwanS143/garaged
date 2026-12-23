import { describe, expect, it } from "vitest";
import {
  ackOutcome, activityItems, alertSummary, catFromHash, changeHours, healthRows, pinProblem, doorView, forHowLong, minutesLabel, pressAnyway, sourceLabel, stepAlert, stepCooldown, stepReminder, type Status,
} from "./logic";

const now = 1_800_000_000;
const status = (over: Partial<Status>): Status => ({
  state: "CLOSED", state_since: now - 600, source: "local", reason: "arrived",
  online: true, report_age_s: 20, ...over,
});

describe("the one button follows the door", () => {
  const cases: [Status["state"], string, string | null, boolean][] = [
    ["CLOSED", "Open", "open", false],
    ["OPEN", "Close", "close", false],
    ["OPENING", "Stop", "stop", false],
    ["CLOSING", "Reverse", "stop", false], // this opener reverses on a press while closing
    ["PARTIAL", "Press the button", "press", true],
    ["FAULT", "Press the button", "press", true],
    ["UNKNOWN", "Wait a moment", null, false],
  ];
  for (const [state, label, intent, confirm] of cases) {
    it(state, () => {
      const v = doorView(status({ state }), now);
      expect(v.action.label).toBe(label);
      expect(v.action.intent).toBe(intent);
      expect(Boolean(v.action.confirm)).toBe(confirm);
    });
  }

  it("never offers a press into a moving door", () => {
    for (const state of ["OPENING", "CLOSING"] as const) {
      expect(doorView(status({ state }), now).action.intent).toBe("stop");
    }
  });

  it("disables everything when the garage is offline", () => {
    const v = doorView(status({ state: "OPEN", online: false, report_age_s: 840 }), now);
    expect(v.action.intent).toBeNull();
    expect(v.banner?.title).toMatch(/Can't reach/);
    expect(v.meta).toBe("Last known, 14 min ago");
  });

  it("estimates travel from the measured 13 s", () => {
    const v = doorView(status({ state: "OPENING", state_since: now - 4 }), now);
    expect(v.secondsLeft).toBe(9);
    expect(v.progress).toBeCloseTo(4 / 13);
  });
});

describe("labels", () => {
  it("says how long", () => {
    expect(forHowLong(30)).toBe("Just now");
    expect(forHowLong(42 * 60)).toBe("for 42 min");
    expect(forHowLong(3 * 3600 + 12 * 60)).toBe("for 3 h 12 min");
    expect(forHowLong(3 * 86400)).toBe("for 3 days");
  });

  it("says who", () => {
    expect(sourceLabel("local")).toBe("Wall button or remote");
    expect(sourceLabel("app (Mom)")).toBe("Mom, from the app");
    expect(sourceLabel("app (Safwan)", "Safwan")).toBe("You, from the app");
    expect(sourceLabel("voice (Dad's iPhone)")).toBe("Dad's iPhone, by voice");
    expect(sourceLabel("google (Mom)")).toBe("Mom, with Google");
    expect(sourceLabel("google (Safwan)", "Safwan")).toBe("You, with Google");
  });
});

describe("activity", () => {
  it("keeps resting states, newest first, and merges repeat camera checks", () => {
    const items = activityItems([
      { at: 100, kind: "state", state: "OPENING", source: "app (Mom)" },
      { at: 113, kind: "state", state: "OPEN", source: "app (Mom)" },
      { at: 200, kind: "view", source: "app (Dad)" },
      { at: 260, kind: "view", source: "app (Dad)" },
      { at: 300, kind: "state", state: "OPEN", source: "local", reason: "reversal" },
    ]);
    expect(items.map((i) => i.title)).toEqual(["Went back up while closing", "Checked the camera", "Opened"]);
  });
});

describe("alert settings steppers", () => {
  const alert = { min: 15, max: 720 };
  const remind = { min: 15, max: 240 };

  it("moves the alert time in 15-minute steps within range", () => {
    expect(stepAlert(90, 1, alert)).toBe(105);
    expect(stepAlert(90, -1, alert)).toBe(75);
    expect(stepAlert(15, -1, alert)).toBe(15);
    expect(stepAlert(720, 1, alert)).toBe(720);
  });

  it("snaps a test value back onto the grid", () => {
    expect(stepAlert(2, 1, alert)).toBe(15);
    expect(stepAlert(15, -1, { min: 2, max: 720 })).toBe(2);
    expect(stepAlert(2, 1, { min: 2, max: 720 })).toBe(15);
  });

  it("turns reminders off below the minimum, and back on", () => {
    expect(stepReminder(15, -1, remind)).toBe(0);
    expect(stepReminder(0, -1, remind)).toBe(0);
    expect(stepReminder(0, 1, remind)).toBe(15);
    expect(stepReminder(60, 1, remind)).toBe(75);
    expect(stepReminder(240, 1, remind)).toBe(240);
  });

  it("labels values like the design", () => {
    expect(minutesLabel(0)).toBe("Off");
    expect(minutesLabel(90)).toBe("90 min");
    expect(minutesLabel(120)).toBe("2 h");
    expect(minutesLabel(135)).toBe("2 h 15");
  });

  it("sums up the settings for everyone", () => {
    expect(alertSummary(90, 60)).toBe("You'll get one when it's been open 1 h 30 min, then every 1 h until it's closed.");
    expect(alertSummary(30, 0)).toBe("You'll get one when it's been open 30 min.");
  });
});

describe("pinProblem", () => {
  it("matches the API's rule", () => {
    for (const ok of ["4826", "90210", "13572468"]) expect(pinProblem(ok)).toBe("");
    for (const bad of ["123", "123456789", "12a4", "1111", "1234", "9876", "45678", ""]) expect(pinProblem(bad)).not.toBe("");
  });
});

describe("session 11: close paused and device health", () => {
  const base = { state: "OPEN", state_since: 1000, source: "local", reason: "reversal", online: true, report_age_s: 30 } as const;

  it("keeps close in the app after a reversal, behind a check-the-camera confirmation", () => {
    // Only voice close is paused on the Pi; the app has the camera.
    const v = doorView({ ...base, close_paused: true }, 1100);
    expect(v.action.intent).toBe("close");
    expect(v.action.kind).toBe("caution");
    expect(v.action.confirm?.title).toBe("Close the garage?");
    expect(v.banner?.title).toBe("The door went back up while closing");
    expect(v.banner?.body).toContain("Siri and Google");
  });

  it("closes without a confirmation when not paused", () => {
    const v = doorView({ ...base, reason: "arrived" }, 1100);
    expect(v.action).toMatchObject({ intent: "close", kind: "primary" });
    expect(v.action.confirm).toBeUndefined();
  });

  it("still disables everything when the Pi is offline", () => {
    const v = doorView({ ...base, close_paused: true, online: false, report_age_s: 900 }, 1100);
    expect(v.action.intent).toBeNull();
    expect(v.action.confirm).toBeUndefined();
  });

  it("leaves open alone when paused", () => {
    const v = doorView({ ...base, state: "CLOSED", close_paused: true }, 1100);
    expect(v.action.intent).toBe("open");
  });

  it("lists health readings and flags the bad ones", () => {
    const rows = healthRows({ ...base, health: { cpu_c: 2.1, wifi_dbm: -80, wifi_drops_24h: 5, uptime_s: 90061 } });
    const byLabel = Object.fromEntries(rows.map((r) => [r.label, r]));
    expect(byLabel["CPU temperature"]).toMatchObject({ value: "2.1 °C", warn: true });
    expect(byLabel["Wi-Fi signal"]).toMatchObject({ value: "-80 dBm · very weak", warn: true });
    expect(byLabel["Wi-Fi drops, 24 h"].warn).toBe(true);
    expect(byLabel["Up for"].value).toBe("1 d 1 h");
  });
});

describe("the Pi's camera check before a blind press", () => {
  it("asks before pressing when the door looks like it's moving", () => {
    const out = ackOutcome({ ok: false, code: "moving", message: "the door looks like it's moving, so the button wasn't pressed" });
    expect(out.ask).toBe(true);
    expect(pressAnyway.confirmMotion).toBe(true);
    expect(pressAnyway.intent).toBe("press");
  });
  it("says so when it pressed without the camera", () => {
    const out = ackOutcome({ ok: true, code: "pressed", message: "pressed (couldn't check the camera: camera off)", motion_check: "unavailable" });
    expect(out).toEqual({ text: "Pressed. The camera couldn't check the door first." });
  });
  it("passes other answers through as a sentence", () => {
    expect(ackOutcome({ ok: false, code: "refused", message: "the door is moving; send stop first" }))
      .toEqual({ text: "The door is moving; send stop first.", error: true });
  });
});

describe("device health shows the always-on camera", () => {
  const base = status({});
  it("running", () => {
    const rows = healthRows({ ...base, health: { camera_fps: 5, camera_restarts: 0 } });
    expect(rows.find((r) => r.label === "Camera")).toEqual({ label: "Camera", value: "Running · 5 fps", warn: false });
  });
  it("stopped is a warning", () => {
    const rows = healthRows({ ...base, health: { camera_fps: 0, camera_restarts: 2 } });
    expect(rows.find((r) => r.label === "Camera")).toEqual({ label: "Camera", value: "Not running · 2 restarts", warn: true });
  });
});

describe("cat alerts", () => {
  it("are activity rows, with their photo", () => {
    const [cat] = activityItems([{ at: 5, kind: "cat", source: "", photo: "d-0000000005000" }]);
    expect(cat).toMatchObject({ title: "Cat in the garage", icon: "cat", photo: "d-0000000005000" });
  });
  it("step the cooldown in tens, within range", () => {
    const r = { min: 10, max: 240 };
    expect([stepCooldown(30, 1, r), stepCooldown(10, -1, r), stepCooldown(240, 1, r)]).toEqual([40, 10, 240]);
  });
  it("change one end of the hours, never to nothing", () => {
    expect(changeHours("02:00-04:00", "from", "23:30")).toBe("23:30-04:00");
    expect(changeHours("02:00-04:00", "to", "02:00")).toBeNull();
    expect(changeHours("02:00-04:00", "to", "")).toBeNull();
  });
  it("only open a real id from a link", () => {
    expect(catFromHash("#/activity?cat=d-1798000000000")).toBe("d-1798000000000");
    expect(catFromHash("#/activity?cat=../../me")).toBeNull();
    expect(catFromHash("#/activity")).toBeNull();
  });
  it("show the night watch's health", () => {
    const row = (vision: object) => healthRows(status({ health: { vision } as Status["health"] })).find((r) => r.label === "Night watch");
    expect(row({ state: "waiting", cats: 2 })).toEqual({ label: "Night watch", value: "Waiting for its hours · 2 cats seen", warn: false });
    expect(row({ state: "error", error: "no model" })).toEqual({ label: "Night watch", value: "Not working: no model", warn: true });
    expect(row({ state: "off" })).toBeUndefined();
  });
});
