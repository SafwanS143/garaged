// The Pi's side of home access, inside the page: stands in for WebRTC and the
// passkey prompt and answers as device/lan/internal/gate does. The real
// connection is tested against Pion in device/lan.

import type { Page } from "@playwright/test";

export interface FakePi {
  reachable: boolean;
  state: string;
  statusDelay: number;
  commandDelay: number;
  commands: { id: string; intent: string; confirm_motion?: boolean }[];
  sessions: number;
}

export async function installFakePi(page: Page, set: Partial<FakePi> = {}) {
  await page.addInitScript((set) => {
    const pi: FakePi = { reachable: true, state: "CLOSED", statusDelay: 0, commandDelay: 0, commands: [], sessions: 0, ...set };
    (window as any).pi = pi;
    const door = () => ({ state: pi.state, state_since: Date.now() / 1000 - 5, source: "local", reason: "", close_paused: false, cloud: false });

    class Channel {
      readyState = "connecting";
      binaryType = "";
      onopen?: () => void;
      onclose?: () => void;
      onmessage?: (e: { data: string }) => void;
      reply(m: object, after = 0) {
        setTimeout(() => this.readyState === "open" && this.onmessage?.({ data: JSON.stringify(m) }), after);
      }
      send(raw: string) {
        const m = JSON.parse(raw);
        if (m.t === "auth") {
          pi.sessions++;
          this.reply({ t: "auth", ok: true, name: "Mom", session_s: 600, status: door() });
        } else if (m.t === "status") this.reply({ t: "status", ok: true, ...door() }, pi.statusDelay);
        else if (m.t === "cmd") {
          pi.commands.push(m);
          this.reply({ t: "ack", id: m.id, ok: true, code: "pressed", message: "pressed", state: m.intent === "open" ? "OPENING" : "CLOSING", relay_ms: 1, took_ms: 2 }, pi.commandDelay);
        }
      }
      close() {
        if (this.readyState === "closed") return;
        this.readyState = "closed";
        this.onclose?.();
      }
    }
    class Peer extends EventTarget {
      static generateCertificate = async () => ({});
      connectionState = "new";
      localDescription = { type: "offer", sdp: `a=mid:0\r\na=fingerprint:sha-256 ${Array(32).fill("CD").join(":")}\r\n` };
      dc = new Channel();
      createDataChannel = () => this.dc;
      createOffer = async () => this.localDescription;
      setLocalDescription = async () => {};
      setRemoteDescription = async () => {
        if (!pi.reachable) return;
        setTimeout(() => {
          this.dc.readyState = "open";
          this.dc.onopen?.();
          this.dc.reply({ t: "hello", v: 1, nonce: "bm9uY2U" }, 5);
        }, 5);
      };
      close() {
        this.connectionState = "closed";
        this.dc.close();
      }
    }
    (window as any).RTCPeerConnection = Peer;
    const bytes = new Uint8Array([1, 2, 3]).buffer;
    navigator.credentials.get = async () =>
      ({ id: "a2V5", response: { authenticatorData: bytes, clientDataJSON: bytes, signature: bytes } }) as any;
  }, set);
}

export const piState = (page: Page) => page.evaluate(() => (window as any).pi as FakePi);
export const setPi = (page: Page, set: Partial<FakePi>) => page.evaluate((s) => void Object.assign((window as any).pi, s), set);
