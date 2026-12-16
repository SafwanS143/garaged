// Web Push on this phone: the "Door alerts" switch in Settings.
//
// The browser makes the subscription (an endpoint at Apple, Google or
// Mozilla plus keys only this browser can decrypt with); the API stores it
// under the signed-in person, and the cloud pushes to it when the door is
// left open (api/internal/api/alerts.go). The service worker (public/sw.js)
// shows each message.

import { api } from "./api";

export type PushState =
  | "on"
  | "off"
  | "needs-install" // iPhone/iPad in a Safari tab: only the home-screen app can get notifications
  | "blocked" // the person said no; only the system or browser settings can undo it
  | "unsupported";

export class PushSetupError extends Error {}

const ua = () => navigator.userAgent;
export const isApple = () => /iPhone|iPad|iPod/.test(ua()) || (/Macintosh/.test(ua()) && navigator.maxTouchPoints > 1);
const isStandalone = () =>
  matchMedia("(display-mode: standalone)").matches || (navigator as { standalone?: boolean }).standalone === true;

const supported = () => "serviceWorker" in navigator && "PushManager" in window && "Notification" in window;

async function registration(): Promise<ServiceWorkerRegistration | undefined> {
  return navigator.serviceWorker.getRegistration();
}

/** Whether this phone gets door alerts, and if not, why not. */
export async function pushState(): Promise<PushState> {
  if (!supported()) return isApple() && !isStandalone() ? "needs-install" : "unsupported";
  if (Notification.permission === "denied") return "blocked";
  const reg = await registration();
  const sub = await reg?.pushManager.getSubscription();
  return sub && Notification.permission === "granted" ? "on" : "off";
}

/**
 * Turn alerts on. Call it straight from the tap: iOS only shows the
 * permission prompt for a user gesture, so nothing is awaited before it.
 * `publicKey` is the VAPID key from GET /push/key, fetched beforehand.
 */
export async function enablePush(publicKey: Promise<string>): Promise<void> {
  const permission = await Notification.requestPermission();
  if (permission !== "granted") {
    throw new PushSetupError(
      permission === "denied" ? "Notifications are blocked for this app." : "Notifications weren't allowed.",
    );
  }
  const reg = await registration();
  if (!reg) throw new PushSetupError("The app isn't fully installed yet. Close it, open it again and retry.");
  const key = b64urlToBytes(await publicKey);
  let sub = await reg.pushManager.getSubscription();
  if (sub && !sameKey(sub, key)) {
    // Made with an older server key: pushes to it would be refused.
    await sub.unsubscribe();
    sub = null;
  }
  sub ??= await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
  await api.pushSubscribe(sub.toJSON());
}

/** Turn alerts off on this phone: the server forgets it first, then the browser. */
export async function disablePush(): Promise<void> {
  const sub = await (await registration())?.pushManager.getSubscription();
  if (!sub) return;
  await api.pushUnsubscribe(await subscriptionId(sub.endpoint));
  await sub.unsubscribe();
}

/**
 * On every app start: if this phone has alerts on, send its subscription
 * again. Browsers sometimes replace it; this keeps the server's copy current.
 */
export async function resyncPush(): Promise<void> {
  if (!supported() || Notification.permission !== "granted") return;
  const sub = await (await registration())?.pushManager.getSubscription();
  if (sub) await api.pushSubscribe(sub.toJSON());
}

/** The API's id for a subscription: SHA-256 of the endpoint, first 32 hex
 * characters (api/internal/api/push.go SubscriptionID). */
export async function subscriptionId(endpoint: string): Promise<string> {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(endpoint));
  return [...new Uint8Array(digest)].map((b) => b.toString(16).padStart(2, "0")).join("").slice(0, 32);
}

export function b64urlToBytes(s: string): Uint8Array<ArrayBuffer> {
  const b64 = s.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(s.length / 4) * 4, "=");
  const bin = atob(b64);
  const out = new Uint8Array(new ArrayBuffer(bin.length));
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function sameKey(sub: PushSubscription, key: Uint8Array): boolean {
  const have = sub.options.applicationServerKey;
  if (!have) return false;
  const a = new Uint8Array(have);
  return a.length === key.length && a.every((b, i) => b === key[i]);
}
