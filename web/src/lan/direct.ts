// A WebRTC data channel to the Pi on home Wi-Fi with no signalling server
// (docs/v2.md, "Local network fallback"; the Pi side is device/lan/internal/direct).
//
// The app knows the Pi's LAN address, UDP port and certificate fingerprint.
// It makes an ordinary offer, picks a random ICE ufrag for the Pi, and builds
// the Pi's answer itself. Nothing is edited in the app's own offer ("SDP
// munging"), which browsers are phasing out. DTLS then checks the Pi's
// certificate against the pinned fingerprint: no certificate authority, no
// DNS, no internet.

export interface LanTarget {
  ip: string;
  port: number;
  /** SHA-256 of the Pi's DTLS certificate: "AB:CD:..." (32 pairs) */
  fingerprint: string;
  /** The Pi's mDNS name ("garage.local"), tried if the address has changed. */
  host?: string;
}

const ICE_CHARS = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789";
const FINGERPRINT = /^([0-9A-F]{2}:){31}[0-9A-F]{2}$/;
const IPV4 = /^(25[0-5]|2[0-4]\d|1?\d?\d)(\.(25[0-5]|2[0-4]\d|1?\d?\d)){3}$/;

/** A random ufrag for the Pi; it doubles as the Pi's ICE password (>= 22 characters). */
export function newUfrag(): string {
  const b = crypto.getRandomValues(new Uint8Array(32));
  return Array.from(b, (x) => ICE_CHARS[x % ICE_CHARS.length]).join("");
}

const MDNS = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.local$/;

export function validTarget(t: LanTarget): boolean {
  return IPV4.test(t.ip) && Number.isInteger(t.port) && t.port > 0 && t.port < 65536 && FINGERPRINT.test(t.fingerprint) &&
    (t.host === undefined || MDNS.test(t.host));
}

/** The a=mid of the offer's data-channel section (browsers use "0"). */
export function offerMid(sdp: string): string {
  return /^a=mid:(\S+)/m.exec(sdp)?.[1] ?? "0";
}

/** This browser's DTLS certificate fingerprint, read (never changed) from its offer. */
export function ownFingerprint(sdp: string): string | null {
  return /^a=fingerprint:sha-256 ([0-9A-Fa-f:]+)/m.exec(sdp)?.[1]?.toUpperCase() ?? null;
}

/** The Pi's answer, as the Pi would have sent it: ICE-lite, DTLS server, one
 * host candidate: its address, or (byName) its mDNS name, for when DHCP has
 * moved it. The name goes in a separate try, so a browser that can't resolve
 * it never spoils the usual one. */
export function answerSdp(t: LanTarget, ufrag: string, mid = "0", byName = false): string {
  if (!validTarget(t) || (byName && !t.host)) throw new Error("bad LAN target");
  const where = byName ? t.host : t.ip;
  return [
    "v=0",
    `o=- 0 0 IN IP4 ${t.ip}`,
    "s=-",
    "t=0 0",
    "a=ice-lite",
    `a=group:BUNDLE ${mid}`,
    `m=application ${t.port} UDP/DTLS/SCTP webrtc-datachannel`,
    `c=IN IP4 ${t.ip}`,
    `a=mid:${mid}`,
    "a=setup:passive",
    `a=ice-ufrag:${ufrag}`,
    `a=ice-pwd:${ufrag}`,
    `a=fingerprint:sha-256 ${t.fingerprint}`,
    "a=sctp-port:5000",
    "a=max-message-size:65536",
    `a=candidate:1 1 udp 2130706431 ${where} ${t.port} typ host`,
    "a=end-of-candidates",
    "",
  ].join("\r\n");
}

/** A peer connection with its offer made: nothing has gone on the network yet. */
export interface Armed {
  pc: RTCPeerConnection;
  dc: RTCDataChannel;
  /** this browser's certificate, for binding the passkey challenge */
  fingerprint: string;
  armMs: number;
}

/** A DTLS certificate for one tap. Both tries (address, then name) use it,
 * so the passkey signature bound to its fingerprint covers either. */
export function newCertificate(): Promise<RTCCertificate> {
  return RTCPeerConnection.generateCertificate({ name: "ECDSA", namedCurve: "P-256" } as EcKeyGenParams);
}

/** Make the offer ahead of time, so a tap only has to set the answer. */
export async function arm(cert?: RTCCertificate): Promise<Armed> {
  const t0 = performance.now();
  const pc = new RTCPeerConnection({ iceServers: [], ...(cert ? { certificates: [cert] } : {}) });
  // Negotiated channel 0 on both sides: no in-band open message to wait for.
  const dc = pc.createDataChannel("garage", { negotiated: true, id: 0 });
  dc.binaryType = "arraybuffer";
  await pc.setLocalDescription(await pc.createOffer());
  const fp = ownFingerprint(pc.localDescription?.sdp ?? "");
  if (!fp) {
    pc.close();
    throw new Error("no DTLS fingerprint in the offer");
  }
  return { pc, dc, fingerprint: fp, armMs: performance.now() - t0 };
}

/** Point an armed connection at the Pi and wait for the channel to open. */
export function connect(a: Armed, t: LanTarget, timeoutMs = 2000, byName = false): Promise<number> {
  const t0 = performance.now();
  return new Promise<number>((resolve, reject) => {
    const timer = setTimeout(() => fail(new Error(`no answer from ${byName ? t.host : t.ip}:${t.port} in ${timeoutMs / 1000} s`)), timeoutMs);
    const fail = (e: Error) => {
      clearTimeout(timer);
      a.pc.close();
      reject(e);
    };
    a.dc.onopen = () => {
      clearTimeout(timer);
      resolve(performance.now() - t0);
    };
    a.pc.onconnectionstatechange = () => {
      if (a.pc.connectionState === "failed") fail(new Error("connection failed (wrong certificate, or the Pi refused)"));
    };
    a.pc
      .setRemoteDescription({ type: "answer", sdp: answerSdp(t, newUfrag(), offerMid(a.pc.localDescription?.sdp ?? ""), byName) })
      .catch((e: Error) => fail(e));
  });
}
