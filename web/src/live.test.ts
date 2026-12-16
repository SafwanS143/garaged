import { describe, expect, it } from "vitest";
import { decodeMessage, encodeMessage } from "./live";
import { activityItems } from "./logic";

describe("KVS signalling messages", () => {
  it("wraps the payload in base64 JSON, as the Pi expects", () => {
    const raw = encodeMessage("SDP_OFFER", { type: "offer", sdp: "v=0\r\n" });
    const m = JSON.parse(raw);
    expect(m.action).toBe("SDP_OFFER");
    expect(m.recipientClientId).toBeUndefined(); // a viewer only talks to the master
    expect(JSON.parse(atob(m.messagePayload))).toEqual({ type: "offer", sdp: "v=0\r\n" });
  });

  it("reads the Pi's answer and candidates", () => {
    const payload = btoa(JSON.stringify({ type: "answer", sdp: "v=0" }));
    expect(decodeMessage(JSON.stringify({ messageType: "SDP_ANSWER", messagePayload: payload, senderClientId: "" }))).toEqual({
      type: "SDP_ANSWER",
      payload: { type: "answer", sdp: "v=0" },
    });
    expect(decodeMessage(JSON.stringify({ messageType: "GO_AWAY" }))).toEqual({ type: "GO_AWAY", payload: null });
  });

  it("ignores junk", () => {
    expect(decodeMessage("")).toBeNull();
    expect(decodeMessage("{}")).toBeNull();
    expect(decodeMessage(JSON.stringify({ messageType: "SDP_ANSWER", messagePayload: "!!" }))).toBeNull();
  });
});

describe("live video in the activity log", () => {
  it("shows a viewing, merged with photos by the same person", () => {
    const items = activityItems([
      { at: 1000, kind: "live", source: "app (Mom)" },
      { at: 1100, kind: "view", source: "app (Mom)" },
      { at: 5000, kind: "live", source: "app (Dad)" },
    ]);
    expect(items.map((i) => [i.title, i.who])).toEqual([
      ["Watched live", "Dad, from the app"],
      ["Watched live", "Mom, from the app"],
    ]);
  });
});
