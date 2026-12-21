import { describe, expect, it } from "vitest";
import { answerSdp, newUfrag, offerMid, ownFingerprint, validTarget } from "./direct";
import { b64url, bindChallenge } from "./passkey";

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
