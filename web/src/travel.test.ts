import { describe, expect, it } from "vitest";
import { cyclesText, nearestDot, travelDots, travelRange, travelText, type TravelDir } from "./travel";

const now = 1_798_000_000;
const point = (daysAgo: number, s: number) => ({ at: now - daysAgo * 86400, travel_s: s, normal_s: s, outdoor_c: 0 });
const dir = (over: Partial<TravelDir>): TravelDir => ({
  status: "collecting", runs: 3, needed: 40, slow_7d: 0, points: [point(6, 12.5), point(3, 12.52), point(1, 12.51)], ...over,
});
const base = { median_s: 12.5, t_min_c: -7, t_max_c: 2, runs: 40, fitted_at: now };

describe("travel times", () => {
  it("says what each status means", () => {
    expect(travelText(dir({})).text).toBe("12.5 s · learning what's normal, 3 of 40 runs");
    expect(travelText(dir({ points: [], runs: 0 })).text).toBe("Learning what's normal · 0 of 40 runs");
    expect(travelText(dir({ status: "ok", recent_s: 12.51, drift_s: -0.01 }))).toEqual({ text: "12.5 s · normal (−0.01 s)", tone: "teal" });
    expect(travelText(dir({ status: "watch", recent_s: 12.84, drift_s: 0.34 })).tone).toBe("amber");
    expect(travelText(dir({ status: "alert", recent_s: 13.1, drift_s: 0.6 })).text).toContain("slower than usual (+0.60 s)");
    expect(travelText(dir({ status: "no_baseline" })).text).toContain("Not judged");
  });

  it("keeps a steady door looking steady", () => {
    const { lo, hi } = travelRange(dir({}));
    expect(hi - lo).toBeGreaterThanOrEqual(1);
    const ys = travelDots(dir({}), now, 320, 72).map((d) => d.y);
    expect(Math.max(...ys) - Math.min(...ys)).toBeLessThan(3);
  });

  it("caps one stuck run instead of flattening the rest", () => {
    const d = dir({ status: "ok", baseline: base, alert_s: 0.5, points: [point(3, 12.5), point(2, 18), point(1, 12.5)] });
    expect(travelRange(d)).toEqual({ lo: 12.1, hi: 14.5, mid: 12.5 });
    const dots = travelDots(d, now, 320, 72);
    expect(dots[1]!.y).toBe(5);
    expect(dots.every((p) => p.x >= 5 && p.x <= 315)).toBe(true);
    expect(nearestDot(dots, 0)!.p.at).toBe(now - 3 * 86400);
    expect(travelDots(dir({ points: [] }), now, 320, 72)).toEqual([]);
  });

  it("counts cycles from the first move", () => {
    const t = { checked_at: 0, outdoor_c: null, cycles: 1234, counting_since: 1797355000, timeouts_7d: 0, up: dir({}), down: dir({}) };
    expect(cyclesText(t)).toMatch(/^1,234 since Dec\.? 15, 2026$/);
    expect(cyclesText({ ...t, counting_since: undefined })).toBe("None counted yet");
  });
});
