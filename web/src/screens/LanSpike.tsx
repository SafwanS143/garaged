// Session 14's spike: a hidden screen (#/lan-spike) that tests the home-Wi-Fi
// path against device/lan/cmd/lan-spike on the Pi. It opens without a
// sign-in and without the internet, so it can be tried with the router's
// internet cable out. Throwaway: it goes once the real path is built.
import { useEffect, useRef, useState } from "preact/hooks";
import { arm, connect, validTarget, type Armed, type LanTarget } from "../lan/direct";
import { b64url, bindChallenge, createLanKey, signLan, type LanKey } from "../lan/passkey";

const STICKY = "garage.lanSpike";
const KEY = "garage.lanSpike.key";
const TARGET = "garage.lanSpike.target";

export const lanSpikeWanted = () => location.hash.startsWith("#/lan-spike") || localStorage.getItem(STICKY) === "1";

/** "192.168.12.5:4443 AB:CD:..." */
function parseTarget(s: string): LanTarget | null {
  const m = /^\s*(\d+\.\d+\.\d+\.\d+):(\d+)\s+([0-9A-Fa-f:]+)\s*$/.exec(s);
  if (!m) return null;
  const t = { ip: m[1], port: Number(m[2]), fingerprint: m[3].toUpperCase() };
  return validTarget(t) ? t : null;
}

const builtIn = (import.meta.env.VITE_LAN_SPIKE ?? "") as string;

interface Hello {
  nonce: string;
  pi_fp: string;
  phone_fp: string;
  connect_ms: number;
}

const ms = (x: number) => `${Math.round(x)} ms`;

/** What ICE tried, for a failed connect: our candidates and each pair's checks. */
async function iceDiag(pc: RTCPeerConnection): Promise<string> {
  const out: string[] = [`ice ${pc.iceConnectionState}, gathering ${pc.iceGatheringState}`];
  try {
    const stats = await pc.getStats();
    stats.forEach((s) => {
      if (s.type === "local-candidate") out.push(`local ${s.candidateType} ${s.protocol} ${s.address ?? "?"}:${s.port ?? "?"}`);
      if (s.type === "candidate-pair")
        out.push(`pair ${s.state} sent ${s.requestsSent ?? 0} got ${s.responsesReceived ?? 0}${s.nominated ? " nominated" : ""}`);
    });
  } catch (e) {
    out.push(`no stats: ${(e as Error).message}`);
  }
  return out.join("; ");
}
const standalone = () => matchMedia("(display-mode: standalone)").matches || (navigator as { standalone?: boolean }).standalone === true;

export function LanSpike() {
  const [targetText, setTargetText] = useState(localStorage.getItem(TARGET) ?? builtIn);
  const [key, setKey] = useState<LanKey | null>(() => JSON.parse(localStorage.getItem(KEY) ?? "null"));
  const [lines, setLines] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [connected, setConnected] = useState(false);
  const armed = useRef<Armed | null>(null);
  const oneTap = useRef<{ pn: Uint8Array; challenge: Uint8Array<ArrayBuffer> } | null>(null);
  const hello = useRef<{ h: Hello; challenge: Uint8Array<ArrayBuffer> } | null>(null);
  const waiters = useRef(new Map<string, (m: Record<string, unknown>) => void>());

  const target = parseTarget(targetText);
  const log = (s: string) => setLines((l) => [...l, `${new Date().toLocaleTimeString()}  ${s}`]);

  useEffect(() => {
    localStorage.setItem(STICKY, "1");
    rearm();
    return () => armed.current?.pc.close();
  }, []);

  // A fresh peer connection with its offer made, and the one-tap challenge
  // worked out ahead, so a tap goes straight to Face ID.
  async function rearm() {
    armed.current?.pc.close();
    armed.current = null;
    oneTap.current = null;
    hello.current = null;
    setConnected(false);
    try {
      const a = await arm();
      armed.current = a;
      a.dc.onmessage = (e) => {
        let m: Record<string, unknown>;
        try {
          m = JSON.parse(typeof e.data === "string" ? e.data : new TextDecoder().decode(e.data));
        } catch {
          return;
        }
        const t = String(m.t);
        if (t === "hello") void onHello(m as unknown as Hello);
        waiters.current.get(t)?.(m);
        waiters.current.delete(t);
      };
      a.dc.onclose = () => {
        setConnected(false);
        log("channel closed");
      };
      const t = parseTarget(targetText);
      if (t) {
        const pn = crypto.getRandomValues(new Uint8Array(32));
        oneTap.current = { pn, challenge: await bindChallenge(pn, t.fingerprint, a.fingerprint) };
      }
      log(`ready (offer made in ${ms(a.armMs)})`);
    } catch (e) {
      log(`couldn't make an offer: ${(e as Error).message}`);
    }
  }

  async function onHello(h: Hello) {
    const t = parseTarget(targetText);
    const a = armed.current;
    if (!t || !a) return;
    // Our own values, never the ones the Pi sends back.
    hello.current = { h, challenge: await bindChallenge(b64url.decode(h.nonce), t.fingerprint, a.fingerprint) };
    log(`hello: Pi says ${h.connect_ms} ms from first check to open; phone cert ${h.phone_fp === a.fingerprint ? "matches" : "DIFFERS"}`);
  }

  function send(m: object) {
    armed.current?.dc.send(JSON.stringify(m));
  }

  function waitFor(t: string, timeoutMs: number): Promise<Record<string, unknown>> {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        waiters.current.delete(t);
        reject(new Error(`no "${t}" from the Pi in ${timeoutMs / 1000} s`));
      }, timeoutMs);
      waiters.current.set(t, (m) => {
        clearTimeout(timer);
        resolve(m);
      });
    });
  }

  function report(step: string, data: object) {
    try {
      send({ t: "report", data: { step, ...data, standalone: standalone(), online: navigator.onLine, ua: navigator.userAgent } });
    } catch {
      // not connected: the log on screen still has it
    }
  }

  async function doConnect() {
    if (!target) return log("set the Pi's address first");
    if (!armed.current) await rearm();
    const a = armed.current!;
    setBusy(true);
    const t0 = performance.now();
    try {
      const helloP = waitFor("hello", 4000);
      const openMs = await connect(a, target);
      await helloP;
      setConnected(true);
      const total = performance.now() - t0;
      log(`connected: channel open in ${ms(openMs)}, hello at ${ms(total)}`);
      report("connect", { open_ms: Math.round(openMs), hello_ms: Math.round(total), arm_ms: Math.round(a.armMs) });
      if (key && !localStorage.getItem(KEY + ".sent." + target.ip)) await enroll(key);
    } catch (e) {
      log(`connect failed: ${(e as Error).message}`);
      const d = await iceDiag(a.pc);
      log(d);
      report("connect", { error: (e as Error).message, diag: d });
      armed.current = null;
    } finally {
      setBusy(false);
    }
  }

  async function doEcho() {
    setBusy(true);
    const rtts: number[] = [];
    try {
      for (let n = 1; n <= 10; n++) {
        const p = waitFor("echo", 2000);
        const t0 = performance.now();
        send({ t: "echo", n });
        await p;
        rtts.push(performance.now() - t0);
      }
      rtts.sort((x, y) => x - y);
      log(`echo x10: median ${ms(rtts[5])}, max ${ms(rtts[9])}`);
      report("echo", { median_ms: Math.round(rtts[5]), max_ms: Math.round(rtts[9]) });
    } catch (e) {
      log(`echo failed: ${(e as Error).message}`);
    } finally {
      setBusy(false);
    }
  }

  async function enroll(k: LanKey) {
    if (!target) return;
    const p = waitFor("enrolled", 3000);
    send({ t: "enroll", id: k.id, spki: k.spki, label: `${standalone() ? "home-screen app" : "browser"} ${navigator.platform}` });
    const r = await p;
    if (r.ok) localStorage.setItem(KEY + ".sent." + target.ip, "1");
    log(r.ok ? "passkey sent to the Pi" : "the Pi refused the passkey");
  }

  async function doCreate() {
    const t0 = performance.now();
    try {
      const k = await createLanKey("Garage at home"); // first thing after the tap
      localStorage.setItem(KEY, JSON.stringify(k));
      if (target) localStorage.removeItem(KEY + ".sent." + target.ip);
      setKey(k);
      log(`LAN passkey made in ${ms(performance.now() - t0)}`);
      report("create", { ms: Math.round(performance.now() - t0) });
      if (connected) await enroll(k);
      else log("connect to send it to the Pi");
    } catch (e) {
      log(`passkey not made: ${(e as Error).name}: ${(e as Error).message}`);
      report("create", { error: `${(e as Error).name}: ${(e as Error).message}` });
    }
  }

  async function doFaceId() {
    const hc = hello.current;
    if (!key || !hc) return log("connect first (and make a passkey)");
    const t0 = performance.now();
    try {
      const a = await signLan(key, hc.challenge); // first thing after the tap
      const signedMs = performance.now() - t0;
      const p = waitFor("auth", 3000);
      send({ t: "auth", ...a });
      const r = await p;
      log(`Face ID ${ms(signedMs)}; the Pi says ${r.ok ? "OK" : `no (${String(r.why)})`}`);
      report("faceid", { sign_ms: Math.round(signedMs), ok: r.ok, why: r.why });
    } catch (e) {
      log(`Face ID failed: ${(e as Error).name}: ${(e as Error).message}`);
      report("faceid", { error: `${(e as Error).name}: ${(e as Error).message}` });
    }
  }

  // The real flow in one tap: Face ID starts at once over a nonce the phone
  // picked (bound to this connection's certificate), while the channel opens.
  async function doOneTap() {
    const a = armed.current;
    const ot = oneTap.current;
    if (!target || !key || !a || !ot) return log("needs the Pi's address, a passkey, and a fresh connection (Reset)");
    const t0 = performance.now();
    const signP = signLan(key, ot.challenge).then((r) => ({ r, at: performance.now() - t0 })); // first thing after the tap
    const helloP = waitFor("hello", 4000);
    const openP = connect(a, target).then((x) => ({ x, at: performance.now() - t0 }));
    setBusy(true);
    try {
      const [sign, open] = await Promise.all([signP, openP]);
      await helloP;
      setConnected(true);
      const p = waitFor("auth", 3000);
      send({ t: "auth", pn: b64url.encode(ot.pn), ...sign.r });
      const r = await p;
      const total = performance.now() - t0;
      log(`one tap: open at ${ms(open.at)}, Face ID done at ${ms(sign.at)}, Pi said ${r.ok ? "OK" : `no (${String(r.why)})`} at ${ms(total)}`);
      report("onetap", { open_ms: Math.round(open.at), sign_ms: Math.round(sign.at), total_ms: Math.round(total), ok: r.ok, why: r.why });
    } catch (e) {
      log(`one tap failed: ${(e as Error).name}: ${(e as Error).message}`);
      report("onetap", { error: `${(e as Error).name}: ${(e as Error).message}` });
    } finally {
      setBusy(false);
    }
  }

  function leave() {
    localStorage.removeItem(STICKY);
    armed.current?.pc.close();
    location.hash = "#/settings";
    location.reload();
  }

  return (
    <main>
      <h1 class="page-title">Home access test</h1>
      <p class="sub" style={{ margin: "0 0 12px" }}>
        {standalone() ? "Home-screen app" : "Browser tab"} · {navigator.onLine ? "online" : "offline"} · passkey {key ? "made" : "not made"}
      </p>
      <div class="card" style={{ padding: "12px", display: "flex", flexDirection: "column", gap: "10px" }}>
        <label class="sub" style={{ display: "flex", flexDirection: "column", gap: "4px" }}>
          Pi (address:port fingerprint)
          <textarea
            rows={3}
            value={targetText}
            onInput={(e) => {
              const v = (e.target as HTMLTextAreaElement).value;
              setTargetText(v);
              localStorage.setItem(TARGET, v);
            }}
            style={{ font: "12px ui-monospace, monospace", background: "transparent", color: "inherit" }}
          />
          {!target && <span style={{ color: "var(--amber, #f59e0b)" }}>not a valid address and fingerprint</span>}
        </label>
        <div style={{ display: "flex", flexWrap: "wrap", gap: "8px" }}>
          <button class="small-btn" disabled={busy || connected} onClick={doConnect}>1. Connect</button>
          <button class="small-btn" disabled={busy || !connected} onClick={doEcho}>2. Echo x10</button>
          <button class="small-btn" disabled={busy} onClick={doCreate}>{key ? "Make a new passkey" : "3. Make passkey"}</button>
          <button class="small-btn" disabled={busy || !connected || !key} onClick={doFaceId}>4. Face ID</button>
          <button class="small-btn" disabled={busy} onClick={() => rearm()}>Reset</button>
          <button class="small-btn allow" disabled={busy || connected || !key} onClick={doOneTap}>5. One tap (after Reset)</button>
        </div>
      </div>
      <pre style={{ whiteSpace: "pre-wrap", font: "12px ui-monospace, monospace", margin: "12px 0" }}>{lines.join("\n")}</pre>
      <div style={{ display: "flex", gap: "8px" }}>
        <button class="small-btn" onClick={() => navigator.clipboard?.writeText(lines.join("\n")).then(() => log("copied"))}>Copy log</button>
        <button class="small-btn" onClick={leave}>Back to the app</button>
      </div>
    </main>
  );
}
