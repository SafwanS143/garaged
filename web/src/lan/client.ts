// Home access: a session with the garage over home Wi-Fi (docs/lan.md). One
// Face ID opens it; it lasts up to 10 minutes; taps and status go over the
// data channel to garaged-lan on the Pi (device/lan/internal/gate).
//
// Face ID comes first, over a nonce this phone picks, bound to the Pi's
// certificate and this tap's own DTLS certificate. Then the channel, then
// the assertion. The channel opens in about 80 ms, so the tap costs little
// more than Face ID, and the Pi gives a phone only 5 s from open to a good
// assertion, which a slow Face ID (or a fall back to the passcode) would
// otherwise miss.

import { arm, connect, newCertificate, type Armed, type LanTarget } from "./direct";
import { b64url, bindChallenge, signLan } from "./passkey";

export interface LanDoor {
  state: string;
  state_since: number;
  source: string;
  reason: string;
  close_paused: boolean;
  /** the Pi's own cloud link is up */
  cloud: boolean;
}

export interface LanAck {
  id: string;
  ok: boolean;
  code: string;
  message: string;
  state?: string;
  relay_ms?: number;
  took_ms?: number;
  /** measured on this phone: half the round trip + the Pi's relay time */
  tap_to_relay_ms?: number;
}

/** A refusal or failure, in words for the person. */
export class LanError extends Error {
  constructor(
    public code: string,
    message: string,
  ) {
    super(message);
  }
}

type Msg = Record<string, unknown> & { t?: string };
type Wanted = (m: Msg) => boolean;

/** Is this the message being waited for? By type, and by id for a tap. */
const reply = (t: string, id?: string): Wanted => (m) => m.t === t && (id === undefined || m.id === id);

/** The hello, and what came after, as one stream of messages. A message
 * nobody is waiting for is dropped: it's the answer to a request the app gave
 * up on, and must not pass for the answer to the next one. */
class Channel {
  private hello: Msg | null = null; // the Pi sends it unasked, maybe before anyone waits
  private waiter: { wanted: Wanted; done: (m: Msg | null) => void } | null = null;
  closed = false;
  onClose: () => void = () => {};

  constructor(public a: Armed) {
    a.dc.onmessage = (e) => {
      let m: Msg;
      try {
        m = JSON.parse(typeof e.data === "string" ? e.data : new TextDecoder().decode(e.data));
      } catch {
        return;
      }
      if (this.waiter?.wanted(m)) this.waiter.done(m);
      else if (m.t === "hello") this.hello = m;
    };
    const end = () => {
      if (this.closed) return;
      this.closed = true;
      this.waiter?.done(null);
      this.onClose();
    };
    a.dc.onclose = end;
    a.pc.addEventListener("connectionstatechange", () => {
      if (["failed", "closed", "disconnected"].includes(a.pc.connectionState)) end();
    });
  }

  /** The next message that's wanted; null if it doesn't come, or the channel
   * closes. One caller at a time (LanSession.request sees to it). */
  next(wanted: Wanted, timeoutMs: number): Promise<Msg | null> {
    if (this.hello && wanted(this.hello)) return Promise.resolve(this.hello);
    if (this.closed) return Promise.resolve(null);
    return new Promise((resolve) => {
      const done = (m: Msg | null) => {
        clearTimeout(timer);
        this.waiter = null;
        resolve(m);
      };
      const timer = setTimeout(() => done(null), timeoutMs);
      this.waiter = { wanted, done };
    });
  }

  send(m: Msg) {
    if (!this.closed && this.a.dc.readyState === "open") this.a.dc.send(JSON.stringify(m));
  }

  close() {
    this.closed = true;
    this.waiter?.done(null); // don't leave a request hanging until its timeout
    try {
      this.a.dc.close();
    } catch {
      /* already gone */
    }
    this.a.pc.close();
  }
}

/** Open the channel, trying the Pi's address first and its mDNS name second
 * (DHCP may have moved it during the outage). Returns the open channel and
 * how long it took. */
async function openChannel(t: LanTarget, cert: RTCCertificate | undefined, first?: Armed): Promise<{ ch: Channel; ms: number }> {
  const t0 = performance.now();
  const a = first ?? (await arm(cert));
  try {
    await connect(a, t, 2000);
    return { ch: new Channel(a), ms: performance.now() - t0 };
  } catch (e) {
    if (!t.host) throw e;
  }
  const b = await arm(cert);
  await connect(b, t, 2000, true);
  return { ch: new Channel(b), ms: performance.now() - t0 };
}

const AUTH_MESSAGES: Record<string, string> = {
  timeout: "The garage didn't get your passkey in time. Try again.",
  network: "Can't reach the garage on this Wi-Fi.",
};

export class LanSession {
  name = "";
  door: LanDoor | null = null;
  readonly expiresAt: number;
  onClosed: () => void = () => {};
  private busy: Promise<unknown> = Promise.resolve();

  private constructor(
    private ch: Channel,
    sessionS: number,
    public connectMs: number,
  ) {
    this.expiresAt = Date.now() + sessionS * 1000 - 5_000;
    ch.onClose = () => this.onClosed();
  }

  get open(): boolean {
    return !this.ch.closed && Date.now() < this.expiresAt;
  }

  /** Face ID, then the channel, then the Pi checks the passkey. Call straight
   * from a tap (Safari wants Face ID to start from one). */
  static async start(t: LanTarget, keyId: string): Promise<LanSession> {
    const cert = await newCertificate();
    const first = await arm(cert);
    const pn = crypto.getRandomValues(new Uint8Array(32));
    const challenge = await bindChallenge(pn, t.fingerprint, first.fingerprint);
    let assertion;
    try {
      assertion = await signLan({ id: keyId }, challenge);
    } catch (e) {
      first.pc.close();
      const name = (e as Error).name;
      throw new LanError("cancelled", name === "NotAllowedError" ? "Face ID was cancelled." : `Face ID didn't work (${name}).`);
    }
    let opened;
    try {
      opened = await openChannel(t, cert, first);
    } catch {
      throw new LanError("network", AUTH_MESSAGES.network);
    }
    const { ch, ms } = opened;
    if (!(await ch.next(reply("hello"), 2000))) {
      ch.close();
      throw new LanError("network", AUTH_MESSAGES.network);
    }
    ch.send({ t: "auth", ...assertion, pn: b64url.encode(pn) });
    const r = await ch.next(reply("auth"), 5000);
    if (r?.ok !== true) {
      ch.close();
      const code = typeof r?.code === "string" ? r.code : "timeout";
      throw new LanError(code, typeof r?.message === "string" ? r.message : AUTH_MESSAGES[code] ?? AUTH_MESSAGES.timeout);
    }
    const s = new LanSession(ch, typeof r.session_s === "number" ? r.session_s : 600, ms);
    s.name = String(r.name ?? "");
    if (r.status && typeof r.status === "object") s.door = r.status as unknown as LanDoor;
    return s;
  }

  /** One request at a time: the Pi answers in order. */
  private request<T>(fn: () => Promise<T>): Promise<T> {
    const run = this.busy.then(fn, fn);
    this.busy = run.catch(() => undefined);
    return run;
  }

  status(): Promise<LanDoor> {
    return this.request(async () => {
      this.ch.send({ t: "status" });
      const r = await this.ch.next(reply("status"), 3000);
      if (!r || r.ok === false) {
        throw new LanError(String(r?.code ?? "network"), String(r?.message ?? "The garage stopped answering."));
      }
      this.door = r as unknown as LanDoor;
      return this.door;
    });
  }

  command(intent: string, confirmMotion = false): Promise<LanAck> {
    return this.request(async () => {
      const id = `h-${b64url.encode(crypto.getRandomValues(new Uint8Array(12)))}`;
      const t0 = performance.now();
      this.ch.send({ t: "cmd", id, intent, ...(confirmMotion ? { confirm_motion: true } : {}) });
      const r = await this.ch.next(reply("ack", id), 15_000);
      const rtt = performance.now() - t0;
      if (!r) {
        // Unknown whether the Pi pressed: never retried (the person decides).
        throw new LanError("network", "The garage stopped answering. Check the door before trying again.");
      }
      const ack = r as unknown as LanAck;
      if (typeof ack.relay_ms === "number" && typeof ack.took_ms === "number") {
        // Half the round trip outside the Pi, then the Pi's own time to the relay.
        ack.tap_to_relay_ms = Math.max(0, (rtt - ack.took_ms) / 2) + ack.relay_ms;
      }
      if (ack.state && this.door) this.door = { ...this.door, state: ack.state };
      return ack;
    });
  }

  close() {
    this.ch.close();
  }
}

/** Start the browser's WebRTC code before the tap needs it. The first
 * connection a page makes pays a one-off start-up (1.3 s in desktop Chrome,
 * measured Dec 22; later ones arm in ~1 ms), which would come before Face ID. */
let warming: Promise<void> | null = null;
export function warmUp(): Promise<void> {
  warming ??= arm().then(
    (a) => a.pc.close(),
    () => void (warming = null),
  );
  return warming;
}

/** The readiness probe: as far as the Pi's hello, no Face ID, nothing sent.
 * Returns how long it took, or null if the Pi didn't answer. */
export async function probe(t: LanTarget): Promise<number | null> {
  await warmUp(); // not counted: Device health shows the Pi's answer, not the browser's start-up
  const t0 = performance.now();
  let ch: Channel | null = null;
  try {
    const a = await arm();
    await connect(a, t, 2000);
    ch = new Channel(a);
    return (await ch.next(reply("hello"), 2000)) ? performance.now() - t0 : null;
  } catch {
    return null;
  } finally {
    ch?.close();
  }
}
