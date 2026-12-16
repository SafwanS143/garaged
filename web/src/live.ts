// Live video: WebRTC from the Pi through Kinesis Video Streams.
//
// POST /doors/1/live tells the Pi to start streaming and returns a signalling
// URL (already signed by the API, viewer only, valid 60 s) and the STUN/TURN
// servers. The phone sends its offer over that WebSocket and the Pi answers;
// after that, video flows peer to peer (or through the TURN relay) and the
// WebSocket is closed. While watching, the app renews every ~25 s; the Pi
// stops a minute after the renewals stop, and 10 minutes after the tap
// whatever happens (a new tap starts a new 10 minutes).
//
// The KVS signalling wire format: we send {"action", "messagePayload"} and
// get {"messageType", "messagePayload", "senderClientId"}, where
// messagePayload is base64 of the JSON of an RTCSessionDescription or an
// RTCIceCandidate.

import { api, ApiError, type LiveInfo } from "./api";

export type LiveEndReason = "stopped" | "limit" | "failed" | "network";

export interface LiveEnd {
  reason: LiveEndReason;
  message: string;
  /** The last frame shown, as a JPEG data URL, to keep on screen. */
  frame?: string;
}

export interface LiveCallbacks {
  /** First frame is on screen. ms: from tap to picture. */
  onLive(ms: number): void;
  onEnded(end: LiveEnd): void;
}

// The Pi may still be starting (its helper connects ~0.5 s after the start
// message): re-send often so it answers as soon as it's there. KVS allows 5
// offers a second per connection; the Pi ignores repeats of the same offer.
const OFFER_RETRY_MS = 500;
const OFFER_TRIES = 30;
const FIRST_FRAME_MS = 20_000;
const DISCONNECT_GRACE_MS = 6000; // a phone switching Wi-Fi to cellular blips "disconnected"

interface Incoming {
  messageType?: string;
  messagePayload?: string;
  statusResponse?: unknown;
}

export function encodeMessage(action: string, payload: unknown): string {
  return JSON.stringify({ action, messagePayload: btoa(JSON.stringify(payload)) });
}

export function decodeMessage(raw: string): { type: string; payload: any } | null {
  let m: Incoming;
  try {
    m = JSON.parse(raw);
  } catch {
    return null;
  }
  if (!m || typeof m.messageType !== "string") return null;
  let payload: any = null;
  if (m.messagePayload) {
    try {
      payload = JSON.parse(atob(m.messagePayload));
    } catch {
      return null;
    }
  }
  return { type: m.messageType, payload };
}

export class LiveSession {
  private pc?: RTCPeerConnection;
  private ws?: WebSocket;
  private timers: number[] = [];
  private intervals: number[] = [];
  private disconnectTimer = 0;
  private ended = false;
  private answered = false;
  private pending: RTCIceCandidateInit[] = []; // ours, until the socket opens
  private remotePending: RTCIceCandidateInit[] = []; // the Pi's, until its answer is set
  private started = 0;
  // The offer exactly as first sent. pc.localDescription grows ICE candidates
  // as they're gathered; a re-send must be the same offer, not a new one.
  private offer?: RTCSessionDescriptionInit;
  info?: LiveInfo;

  constructor(
    private video: HTMLVideoElement,
    private cb: LiveCallbacks,
  ) {}

  async start(): Promise<void> {
    this.started = performance.now();
    try {
      this.info = await api.live();
    } catch (e) {
      this.end("failed", e instanceof ApiError ? e.message : "Couldn't start live video.");
      return;
    }
    if (this.ended) return; // stopped while waiting
    const info = this.info;

    const pc = new RTCPeerConnection({ iceServers: info.ice_servers });
    this.pc = pc;
    pc.addTransceiver("video", { direction: "recvonly" });
    pc.ontrack = (e) => {
      this.video.srcObject = e.streams[0] ?? new MediaStream([e.track]);
      this.video.play().catch(() => undefined);
    };
    pc.onicecandidate = (e) => {
      if (e.candidate) this.send("ICE_CANDIDATE", e.candidate.toJSON());
    };
    pc.onconnectionstatechange = () => this.connectionChanged();

    // Picture on screen: that's "live", not just "connected".
    this.video.addEventListener(
      "playing",
      () => {
        if (this.ended) return;
        this.cb.onLive(Math.round(performance.now() - this.started));
        // Signalling has done its job; free the viewer slot on the channel.
        this.later(1000, () => this.ws?.close());
      },
      { once: true },
    );

    const offer = await pc.createOffer();
    await pc.setLocalDescription(offer);
    this.offer = { type: offer.type, sdp: offer.sdp };
    this.ws = new WebSocket(info.signaling_url);
    this.ws.onopen = () => {
      for (const c of this.pending.splice(0)) this.send("ICE_CANDIDATE", c);
      this.sendOffer(1);
    };
    this.ws.onmessage = (e) => this.message(String(e.data));
    this.ws.onclose = () => {
      if (!this.answered) this.end("failed", "Couldn't reach the live video service.");
    };

    this.later(FIRST_FRAME_MS, () => {
      if (this.video.readyState < 2) this.end("failed", "Live video didn't start. Showing a photo instead.");
    });
    // Keep the Pi streaming while we watch.
    this.intervals.push(
      window.setInterval(() => api.liveRenew().catch(() => undefined), info.renew_every_s * 1000),
    );
    this.later(info.max_s * 1000, () => this.end("limit", "Live video paused after 10 minutes."));
  }

  /** Stop watching. Keeps the last frame for the caller. */
  stop(): void {
    this.end("stopped", "");
  }

  private sendOffer(attempt: number): void {
    if (this.answered || this.ended || !this.offer) return;
    if (attempt > OFFER_TRIES) {
      this.end("failed", "The camera didn't answer. It may be offline.");
      return;
    }
    this.send("SDP_OFFER", this.offer);
    this.later(OFFER_RETRY_MS, () => this.sendOffer(attempt + 1));
  }

  private send(action: string, payload: unknown): void {
    if (this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(encodeMessage(action, payload));
    } else if (action === "ICE_CANDIDATE") {
      this.pending.push(payload as RTCIceCandidateInit);
    }
  }

  private async message(raw: string): Promise<void> {
    const m = decodeMessage(raw);
    if (!m || !this.pc || this.ended) return;
    if (m.type === "SDP_ANSWER" && !this.answered) {
      this.answered = true; // later answers are to our re-sent offers: ignore
      try {
        await this.pc.setRemoteDescription(m.payload);
        for (const c of this.remotePending.splice(0)) await this.pc.addIceCandidate(c).catch(() => undefined);
      } catch {
        this.end("failed", "Live video couldn't connect.");
      }
    } else if (m.type === "ICE_CANDIDATE" && m.payload?.candidate) {
      if (this.pc.remoteDescription) await this.pc.addIceCandidate(m.payload).catch(() => undefined);
      else this.remotePending.push(m.payload);
    }
  }

  private connectionChanged(): void {
    const s = this.pc?.connectionState;
    if (s === "connected") {
      clearTimeout(this.disconnectTimer);
    } else if (s === "failed") {
      this.end("network", "Live video lost its connection.");
    } else if (s === "disconnected") {
      clearTimeout(this.disconnectTimer);
      this.disconnectTimer = window.setTimeout(() => {
        if (this.pc?.connectionState !== "connected") this.end("network", "Live video lost its connection.");
      }, DISCONNECT_GRACE_MS);
    }
  }

  private later(ms: number, fn: () => void): void {
    this.timers.push(window.setTimeout(fn, ms));
  }

  private end(reason: LiveEndReason, message: string): void {
    if (this.ended) return;
    this.ended = true;
    const frame = grabFrame(this.video);
    for (const t of this.timers) clearTimeout(t);
    for (const i of this.intervals) clearInterval(i);
    clearTimeout(this.disconnectTimer);
    this.ws?.close();
    this.pc?.close();
    this.video.srcObject = null;
    this.cb.onEnded({ reason, message, frame });
  }
}

/** The frame on screen as a JPEG data URL, or undefined if there isn't one. */
function grabFrame(video: HTMLVideoElement): string | undefined {
  if (video.readyState < 2 || !video.videoWidth) return undefined;
  try {
    const c = document.createElement("canvas");
    c.width = video.videoWidth;
    c.height = video.videoHeight;
    c.getContext("2d")?.drawImage(video, 0, 0);
    return c.toDataURL("image/jpeg", 0.85);
  } catch {
    return undefined;
  }
}
