import { describe, expect, it } from "vitest";
import { activityItems, doorView, forHowLong, sourceLabel, type Status } from "./logic";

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
