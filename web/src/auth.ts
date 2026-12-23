// Sign-in with Cognito managed login: the OAuth authorization-code flow with
// PKCE (no client secret in the app). Managed login does the password and
// passkey screens; the app only holds the tokens it gets back.
//
// Tokens live in localStorage so the home-screen app stays signed in (the
// refresh token lasts 30 days). The CSP (infra/main/web.tf) allows no
// third-party scripts, which is what keeps them safe there.

import { config } from "./config";
import { forgetLan } from "./lan/store";

const STORE = "garage.session";
const PENDING = "garage.signin"; // PKCE verifier + state, between leaving and coming back

interface Session {
  access: string;
  refresh: string;
  expiresAt: number; // ms
}

const redirectUri = () => `${location.origin}/`;
const authBase = () => `https://${config.authDomain}`;

function b64url(bytes: ArrayBuffer | Uint8Array): string {
  const u8 = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  let s = "";
  for (const b of u8) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function randomString(bytes = 32): string {
  return b64url(crypto.getRandomValues(new Uint8Array(bytes)));
}

function load(): Session | null {
  try {
    return JSON.parse(localStorage.getItem(STORE) ?? "null");
  } catch {
    return null;
  }
}

function save(s: Session | null) {
  if (s) localStorage.setItem(STORE, JSON.stringify(s));
  else localStorage.removeItem(STORE);
}

export const isSignedIn = () => load() !== null;

/** Go to managed login. It comes back to the app with ?code=...&state=... */
export async function signIn(): Promise<void> {
  const verifier = randomString();
  const state = randomString(16);
  const challenge = b64url(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier)));
  // localStorage, not sessionStorage: on iPhone the sign-in page opens in a
  // sheet over the home-screen app, which may not share session storage.
  localStorage.setItem(PENDING, JSON.stringify({ verifier, state }));
  const q = new URLSearchParams({
    response_type: "code",
    client_id: config.clientId,
    redirect_uri: redirectUri(),
    // The last scope lets the API count this person's passkeys (GET /me).
    scope: "openid email profile aws.cognito.signin.user.admin",
    code_challenge: challenge,
    code_challenge_method: "S256",
    state,
  });
  location.assign(`${authBase()}/oauth2/authorize?${q}`);
}

async function tokenRequest(body: Record<string, string>): Promise<Response> {
  return fetch(`${authBase()}/oauth2/token`, {
    method: "POST",
    headers: { "Content-Type": "application/x-www-form-urlencoded" },
    body: new URLSearchParams({ client_id: config.clientId, ...body }),
  });
}

/** If this page load is the return from managed login, swap the code for
 * tokens. Returns true when a sign-in just finished. */
export async function finishSignIn(): Promise<boolean> {
  const url = new URL(location.href);
  const code = url.searchParams.get("code");
  const state = url.searchParams.get("state");
  if (!code) return false;
  history.replaceState(null, "", "/");
  const pending = JSON.parse(localStorage.getItem(PENDING) ?? "null");
  localStorage.removeItem(PENDING);
  if (!pending || pending.state !== state) throw new Error("That sign-in link expired. Try again.");
  const r = await tokenRequest({
    grant_type: "authorization_code",
    code,
    redirect_uri: redirectUri(),
    code_verifier: pending.verifier,
  });
  if (!r.ok) throw new Error("Sign-in didn't finish. Try again.");
  const t = await r.json();
  save({ access: t.access_token, refresh: t.refresh_token, expiresAt: Date.now() + t.expires_in * 1000 });
  return true;
}

let refreshing: Promise<string | null> | null = null;

/** A valid access token, refreshed when it's within a minute of expiring.
 * null means signed out. */
export async function accessToken(): Promise<string | null> {
  const s = load();
  if (!s) return null;
  if (s.expiresAt - Date.now() > 60_000) return s.access;
  refreshing ??= (async () => {
    try {
      const r = await tokenRequest({ grant_type: "refresh_token", refresh_token: s.refresh });
      // Signed out (or in again) while this was on its way: not ours to save.
      const cur = load();
      if (cur?.refresh !== s.refresh) return cur?.access ?? null;
      if (r.status === 400 || r.status === 401) {
        save(null); // refresh token expired or revoked (Remove signs people out)
        return null;
      }
      if (!r.ok) return s.access; // a network blip: try the old one
      const t = await r.json();
      if (load()?.refresh !== s.refresh) return null;
      save({ access: t.access_token, refresh: s.refresh, expiresAt: Date.now() + t.expires_in * 1000 });
      return t.access_token as string;
    } catch {
      return s.access; // offline: the API call will fail and say so
    } finally {
      refreshing = null;
    }
  })();
  return refreshing;
}

/** True when the stored access token has expired: a refresh couldn't run
 * (offline, or Cognito down), so a 401 now says nothing about the sign-in. */
export function tokenExpired(): boolean {
  const s = load();
  return !!s && s.expiresAt <= Date.now();
}

/** Forget the tokens here and end the managed-login session. */
export async function signOut(): Promise<void> {
  const s = load();
  save(null);
  forgetLan();
  if (s) {
    await fetch(`${authBase()}/oauth2/revoke`, {
      method: "POST",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({ client_id: config.clientId, token: s.refresh }),
    }).catch(() => undefined);
  }
  const q = new URLSearchParams({ client_id: config.clientId, logout_uri: redirectUri() });
  location.assign(`${authBase()}/logout?${q}`);
}

/** Managed login's page for adding a passkey on this phone. It needs the
 * sign-in session from the last few minutes, so it's offered right after
 * signing in (and in Settings, which signs in first if needed). */
export function addPasskey(): void {
  const q = new URLSearchParams({ client_id: config.clientId, redirect_uri: redirectUri() });
  location.assign(`${authBase()}/passkeys/add?${q}`);
}

/** Drop the session without leaving the app (the API said it's no longer valid). */
export const forget = () => save(null);
