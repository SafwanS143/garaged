import { beforeEach, describe, expect, it } from "vitest";
import { answerSdp, newUfrag, offerMid, ownFingerprint, validTarget } from "./direct";
import { b64url, bindChallenge } from "./passkey";
import { bannerText, homeAccessRows, lanAckText, nextPath, phoneLabel, probeDue, type PathState } from "./path";
import { activityItems, sourceLabel } from "../logic";
import { lanKey, reconcileLanKey, saveLanKey } from "./store";
import type { Me } from "../api";

const FP = Array.from({ length: 32 }, (_, i) => i.toString(16).padStart(2, "0").toUpperCase()).join(":");
const target = { ip: "192.168.12.5", port: 4443, fingerprint: FP };

describe("answerSdp", () => {
  it("is an ICE-lite, DTLS-server answer for the Pi", () => {
    const sdp = answerSdp(target, "u".repeat(32), "0");
    expect(sdp).toContain("a=ice-lite");
    expect(sdp).toContain("a=setup:passive");
    expect(sdp).toContain(`a=fingerprint:sha-256 ${FP}`);
    expect(sdp).toContain("m=application 4443 UDP/DTLS/SCTP webrtc-datachannel");
    expect(sdp).toContain("a=candidate:1 1 udp 2130706431 192.168.12.5 4443 typ host");
    expect(sdp).toContain(`a=ice-pwd:${"u".repeat(32)}`);
    expect(sdp.endsWith("\r\n")).toBe(true);
  });

  it("refuses targets that would put junk in the SDP", () => {
    expect(() => answerSdp({ ...target, ip: "192.168.12.5\r\na=x" }, newUfrag())).toThrow();
    expect(() => answerSdp({ ...target, fingerprint: "AA:BB" }, newUfrag())).toThrow();
    expect(() => answerSdp({ ...target, port: 70000 }, newUfrag())).toThrow();
    expect(validTarget(target)).toBe(true);
  });
});

describe("offer parsing", () => {
  const offer = "v=0\r\na=group:BUNDLE 0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\na=mid:0\r\na=fingerprint:sha-256 ab:cd\r\n";
  it("reads the mid and this browser's fingerprint", () => {
    expect(offerMid(offer)).toBe("0");
    expect(ownFingerprint(offer)).toBe("AB:CD");
    expect(ownFingerprint("v=0\r\n")).toBeNull();
  });
});

describe("newUfrag", () => {
  it("is 32 ICE characters", () => {
    const u = newUfrag();
    expect(u).toMatch(/^[A-Za-z0-9]{32}$/);
    expect(newUfrag()).not.toBe(u);
  });
});

describe("bindChallenge", () => {
  it("matches the Pi's (device/lan/internal/passkey TestBindChallengeVector)", async () => {
    const c = await bindChallenge(new TextEncoder().encode("0123456789abcdef0123456789abcdef"), "AA:BB", "CC:DD");
    expect(Array.from(c, (b) => b.toString(16).padStart(2, "0")).join("")).toBe(
      "460e4bca5816339ab8af6e492ffafe5c6537879c807af974373f038c777680f2",
    );
  });

  it("round-trips base64url", () => {
    const b = crypto.getRandomValues(new Uint8Array(33));
    expect(Array.from(b64url.decode(b64url.encode(b)))).toEqual(Array.from(b));
  });
});

describe("answerSdp by name", () => {
  it("puts the mDNS name in its own try, and only a .local name", () => {
    const t = { ...target, host: "garage.local" };
    expect(answerSdp(t, newUfrag(), "0", true)).toContain("a=candidate:1 1 udp 2130706431 garage.local 4443 typ host");
    expect(answerSdp(t, newUfrag(), "0", false)).not.toContain("garage.local");
    expect(() => answerSdp(target, newUfrag(), "0", true)).toThrow(); // no name known
    expect(validTarget({ ...target, host: "evil.example.com" })).toBe(false);
    expect(validTarget({ ...target, host: "garage.local\r\na=x" })).toBe(false);
  });
});

describe("path selection", () => {
  const cloud: PathState = { path: "cloud" };
  const lan: PathState = { path: "lan", why: "no_internet" };

  it("stays on the cloud while it works, whatever home access says", () => {
    expect(nextPath(cloud, { answered: true, ms: 300, online: true }, true)).toEqual(cloud);
    expect(nextPath(lan, { answered: true, ms: 300, online: true }, true)).toEqual(cloud);
  });

  it("goes to the LAN when the status call fails, is slow, or says the Pi is offline", () => {
    expect(nextPath(cloud, { answered: false, ms: 50 }, true)).toEqual({ path: "lan", why: "no_internet" });
    expect(nextPath(cloud, { answered: true, ms: 3500, online: true }, true)).toEqual({ path: "lan", why: "no_internet" });
    expect(nextPath(cloud, { answered: true, ms: 200, online: false }, true)).toEqual({ path: "lan", why: "pi_offline" });
  });

  it("never goes to the LAN without home access on this phone", () => {
    expect(nextPath(cloud, { answered: false, ms: 50 }, false)).toEqual(cloud);
    expect(nextPath(lan, { answered: false, ms: 50 }, false)).toEqual(cloud);
  });

  it("keeps the path when the answer says nothing about the Pi (a 403)", () => {
    expect(nextPath(lan, { answered: true, ms: 100 }, true)).toEqual(lan);
    expect(nextPath(cloud, { answered: true, ms: 100 }, true)).toEqual(cloud);
  });

  it("says which way it's going", () => {
    expect(bannerText(cloud)).toBeNull();
    expect(bannerText(lan)?.title).toBe("Internet down: using home Wi-Fi");
    expect(bannerText({ path: "lan", why: "pi_offline" })?.title).toBe("Garage offline: using home Wi-Fi");
  });

  it("probes only on the cloud path, at most every 10 minutes", () => {
    const now = 1_800_000_000_000;
    expect(probeDue(true, "cloud", undefined, now)).toBe(true);
    expect(probeDue(true, "cloud", now - 599_000, now)).toBe(false);
    expect(probeDue(true, "cloud", now - 600_000, now)).toBe(true);
    expect(probeDue(true, "lan", undefined, now)).toBe(false);
    expect(probeDue(false, "cloud", undefined, now)).toBe(false);
  });
});

describe("LAN words", () => {
  it("says how a tap went", () => {
    expect(lanAckText({ ok: true, code: "pressed", message: "opening", tap_to_relay_ms: 48 }).text).toBe("Done over home Wi-Fi in 48 ms");
    expect(lanAckText({ ok: true, code: "pressed", message: "opening", tap_to_relay_ms: 0.4 }).text).toBe("Done over home Wi-Fi in 1 ms");
    expect(lanAckText({ ok: true, code: "pressed", message: "opening", tap_to_relay_ms: 1234 }).text).toBe("Done over home Wi-Fi in 1.23 s");
    expect(lanAckText({ ok: true, code: "noop", message: "already closed" }).text).toBe("Already closed.");
    expect(lanAckText({ ok: false, code: "rate_limited", message: "x" }).error).toBe(true);
    expect(lanAckText({ ok: false, code: "forbidden", message: "your garage access is paused" })).toEqual({
      text: "Your garage access is paused.",
      error: true,
    });
  });

  it("names the phone", () => {
    const iphone = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) AppleWebKit/605.1.15";
    expect(phoneLabel(iphone, true)).toBe("iPhone app");
    expect(phoneLabel(iphone, false)).toBe("iPhone browser");
    expect(phoneLabel("Mozilla/5.0 (Linux; Android 15; SM-A175F) Chrome/143", false)).toBe("Galaxy browser");
    expect(phoneLabel("Mozilla/5.0 (Windows NT 10.0)", false)).toBe("this browser");
  });

  it("shows taps over home Wi-Fi in Activity and the door card", () => {
    const items = activityItems([{ at: 10, kind: "lan", state: "open", source: "Mom", reason: "pressed", approx: true }], "Safwan");
    expect(items[0]).toMatchObject({ title: "Opened", who: "Mom, at home (offline) · time approximate", icon: "wifi" });
    expect(activityItems([{ at: 10, kind: "lan", state: "close", source: "Safwan", reason: "refused" }], "Safwan")[0])
      .toMatchObject({ title: "Tried: closed", who: "You, at home (offline)" });
    expect(sourceLabel("app (Mom, at home)", "Safwan")).toBe("Mom, over home Wi-Fi");
    expect(sourceLabel("app (Safwan, at home)", "Safwan")).toBe("You, over home Wi-Fi");
  });

  it("reports home access in Device health", () => {
    const now = 1_800_000_000_000;
    expect(homeAccessRows(undefined, undefined, now)).toEqual([]);
    const rows = homeAccessRows(
      { acl: { present: true, fresh: true, age_s: 7200, people: 2, keys: 3 }, queued: 1 },
      { ok: true, ms: 141.6, at_ms: now - 2 * 3_600_000, by: "Mom" },
      now,
    );
    expect(rows.map((r) => r.value)).toEqual(["Ready · checked 2 h ago, 142 ms", "3 phones, 2 people · 2 h old", "1"]);
    const stale = homeAccessRows({ acl: { present: true, fresh: false, age_s: 8 * 86400, people: 1, keys: 1 } }, undefined, now);
    expect(stale[1]).toMatchObject({ warn: true, value: "1 phone, 1 person · too old: home access is off" });
  });
});

// The tests run in node: a Map stands in for the phone's localStorage.
function fakeStorage() {
  const m = new Map<string, string>();
  (globalThis as { localStorage?: unknown }).localStorage = {
    getItem: (k: string) => m.get(k) ?? null,
    setItem: (k: string, v: string) => void m.set(k, v),
    removeItem: (k: string) => void m.delete(k),
  };
}

describe("this phone's home-access key", () => {
  const me = (ids: string[] | undefined): Me => ({
    kind: "person", name: "Safwan", admin: true, passkeys: 1, home_access: true,
    lan_keys: ids?.map((id) => ({ id, label: "iPhone app", added_at: "2026-12-22T22:41:34Z" })),
  });
  beforeEach(fakeStorage);

  it("stays when a fresh /me lists it", () => {
    saveLanKey({ id: "k1", label: "iPhone app", saved_at: 1000 });
    expect(reconcileLanKey(me(["k0", "k1"]), 2000)).toBe(false);
    expect(lanKey()?.id).toBe("k1");
  });

  it("is forgotten when a fresh /me no longer lists it (removed elsewhere)", () => {
    saveLanKey({ id: "k1", label: "iPhone app", saved_at: 1000 });
    expect(reconcileLanKey(me(["k0"]), 2000)).toBe(true);
    expect(lanKey()).toBeNull();
  });

  it("isn't judged by a /me sent before it was saved (the Settings bug)", () => {
    // Turned on at 5000; the copy of me from opening the app (1000) has no keys.
    saveLanKey({ id: "k1", label: "iPhone app", saved_at: 5000 });
    expect(reconcileLanKey(me([]), 1000)).toBe(false);
    expect(lanKey()?.id).toBe("k1");
  });

  it("stays when /me says nothing about keys (a voice key, an older API)", () => {
    saveLanKey({ id: "k1", label: "iPhone app" });
    expect(reconcileLanKey(me(undefined), 2000)).toBe(false);
    expect(reconcileLanKey({ ...me([]), kind: "key" }, 2000)).toBe(false);
    expect(lanKey()?.id).toBe("k1");
  });

  it("does nothing without a key", () => {
    expect(reconcileLanKey(me([]), 2000)).toBe(false);
  });
});
