// The LAN passkey: a second passkey, for this app's own origin, used only on
// the home-Wi-Fi path. (The sign-in passkey belongs to the Cognito domain,
// which this page can't use.) The Pi checks it: device/lan/internal/passkey.

export const b64url = {
  encode(b: ArrayBuffer | Uint8Array): string {
    const bytes = b instanceof Uint8Array ? b : new Uint8Array(b);
    let s = "";
    for (const x of bytes) s += String.fromCharCode(x);
    return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  },
  decode(s: string): Uint8Array<ArrayBuffer> {
    const bin = atob(s.replace(/-/g, "+").replace(/_/g, "/"));
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  },
};

/** The challenge a LAN session signs: the nonce bound to both DTLS certificates. */
export async function bindChallenge(nonce: Uint8Array, piFingerprint: string, phoneFingerprint: string): Promise<Uint8Array<ArrayBuffer>> {
  const enc = new TextEncoder();
  const parts = [enc.encode("garaged-lan-v1\0"), nonce, enc.encode(`\0${piFingerprint}\0${phoneFingerprint}`)];
  const all = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let o = 0;
  for (const p of parts) {
    all.set(p, o);
    o += p.length;
  }
  return new Uint8Array(await crypto.subtle.digest("SHA-256", all));
}

export interface LanKey {
  /** credential id, base64url */
  id: string;
  /** SubjectPublicKeyInfo, base64url */
  spki: string;
}

/** Make the LAN passkey (Face ID / fingerprint). Call straight from a tap. */
export async function createLanKey(label: string): Promise<LanKey> {
  const cred = (await navigator.credentials.create({
    publicKey: {
      rp: { id: location.hostname, name: "Garage at home" },
      user: { id: crypto.getRandomValues(new Uint8Array(16)), name: label, displayName: label },
      challenge: crypto.getRandomValues(new Uint8Array(32)), // nothing to prove at enrolment: the key goes up over the signed-in cloud path
      pubKeyCredParams: [
        { type: "public-key", alg: -7 }, // ES256
        { type: "public-key", alg: -257 }, // RS256
      ],
      authenticatorSelection: { authenticatorAttachment: "platform", residentKey: "preferred", userVerification: "required" },
      attestation: "none",
      timeout: 60_000,
    },
  })) as PublicKeyCredential | null;
  if (!cred) throw new Error("no passkey made");
  const spki = (cred.response as AuthenticatorAttestationResponse).getPublicKey?.();
  if (!spki) throw new Error("this browser can't share the passkey's public key");
  return { id: cred.id, spki: b64url.encode(spki) };
}

export interface LanAssertion {
  id: string;
  ad: string;
  cd: string;
  sig: string;
}

/** Sign a challenge with the LAN passkey. Call as the first thing after a tap. */
export async function signLan(key: Pick<LanKey, "id">, challenge: Uint8Array<ArrayBuffer>): Promise<LanAssertion> {
  const cred = (await navigator.credentials.get({
    publicKey: {
      challenge,
      rpId: location.hostname,
      allowCredentials: [{ type: "public-key", id: b64url.decode(key.id) }],
      userVerification: "required",
      timeout: 60_000,
    },
  })) as PublicKeyCredential | null;
  if (!cred) throw new Error("no passkey");
  const r = cred.response as AuthenticatorAssertionResponse;
  return { id: cred.id, ad: b64url.encode(r.authenticatorData), cd: b64url.encode(r.clientDataJSON), sig: b64url.encode(r.signature) };
}
