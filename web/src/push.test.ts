import { describe, expect, it } from "vitest";
import { b64urlToBytes, subscriptionId } from "./push";

describe("push subscriptions", () => {
  it("names a subscription the way the API does", async () => {
    // Same vector as api/internal/api/webpush_test.go TestSubscriptionID.
    expect(await subscriptionId("https://web.push.apple.com/abc")).toBe("3333140aac13e319742cc23ced811fe2");
  });

  it("decodes the VAPID key with or without padding", () => {
    const key = "BPUBLIC-_w";
    expect([...b64urlToBytes(key)]).toEqual([...b64urlToBytes(key + "==")]);
    expect(b64urlToBytes("AAEC")).toEqual(new Uint8Array([0, 1, 2]));
    expect(b64urlToBytes("-_8")).toEqual(new Uint8Array([0xfb, 0xff]));
  });
});
