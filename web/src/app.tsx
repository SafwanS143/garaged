import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { finishSignIn, isSignedIn, signIn, signOut } from "./auth";
import { api, ApiError, setSignedOutHandler, type Me } from "./api";
import { configured } from "./config";
import { resyncPush } from "./push";
import { cachedMe, lanKey, reconcileLanKey, rememberMe } from "./lan/store";
import { Door } from "./components/Door";
import { TabBar, type Tab } from "./components/TabBar";
import { Activity } from "./screens/Activity";
import { Home } from "./screens/Home";
import { Settings } from "./screens/Settings";

const tabFromHash = (): Tab =>
  location.hash.startsWith("#/activity") ? "activity" : location.hash.startsWith("#/settings") ? "settings" : "home";

/** How long an app with home access waits for the cloud before it opens
 * from its saved copy of who's signed in. */
const OFFLINE_START_MS = 4000;

/** GET /me, and what this phone keeps of it: the copy for opening offline,
 * and its home-access key, forgotten if the server no longer has it. */
async function fetchMe(): Promise<Me> {
  const sent = Date.now();
  const me = await api.me();
  reconcileLanKey(me, sent);
  rememberMe(me);
  return me;
}

type Phase =
  | { kind: "loading" }
  | { kind: "signedOut"; error?: string }
  | { kind: "blocked"; title: string; body: string }
  | { kind: "ready"; me: Me };

export function App() {
  const [phase, setPhase] = useState<Phase>({ kind: "loading" });
  const [tab, setTab] = useState<Tab>(tabFromHash());
  // Each tab opens at its top, not as far down as the last one was scrolled.
  const shownTab = useRef(tab);
  useLayoutEffect(() => {
    if (shownTab.current !== tab) scrollTo(0, 0);
    shownTab.current = tab;
  }, [tab]);

  useEffect(() => {
    setSignedOutHandler(() => setPhase({ kind: "signedOut" }));
    const onHash = () => setTab(tabFromHash());
    addEventListener("hashchange", onHash);
    (async () => {
      try {
        await finishSignIn();
      } catch (e) {
        setPhase({ kind: "signedOut", error: (e as Error).message });
        return;
      }
      if (!isSignedIn()) return setPhase({ kind: "signedOut" });
      // With home access on and a copy of who's signed in, the app doesn't
      // wait long for the cloud: an internet outage can leave a request
      // hanging (no answer at all) for a minute.
      const canOffline = !!(cachedMe() && lanKey());
      let shown = false;
      const timer = canOffline
        ? setTimeout(() => {
            shown = true;
            setPhase({ kind: "ready", me: cachedMe()! });
          }, OFFLINE_START_MS)
        : undefined;
      try {
        const me = await fetchMe();
        clearTimeout(timer);
        setPhase({ kind: "ready", me });
        resyncPush().catch(() => undefined); // keeps this phone's door alerts current
      } catch (e) {
        clearTimeout(timer);
        if (e instanceof ApiError && e.code === "restricted") {
          setPhase({ kind: "blocked", title: "Access paused", body: e.message });
        } else if (e instanceof ApiError && e.code === "not_set_up") {
          setPhase({ kind: "blocked", title: "Not set up yet", body: e.message });
        } else if (e instanceof ApiError && e.status === 401) {
          setPhase({ kind: "signedOut" });
        } else if (shown) {
          // already open from the copy
        } else if (canOffline) {
          // No internet (or AWS is down), and this phone has home access:
          // open as before, and Home goes straight to the garage on the Wi-Fi.
          setPhase({ kind: "ready", me: cachedMe()! });
        } else {
          setPhase({ kind: "blocked", title: "Can't reach the garage", body: "Check your connection and open the app again." });
        }
      }
    })();
    return () => removeEventListener("hashchange", onHash);
  }, []);

  if (!configured) {
    return <Blocked title="Not configured" body="Build with scripts/web-deploy.sh, or put the VITE_ settings in web/.env.local." />;
  }
  if (phase.kind === "loading") {
    return <div class="center-screen" aria-busy="true"><div class="hero late"><Door state="CLOSED" dim width={168} /></div></div>;
  }
  if (phase.kind === "signedOut") return <SignIn error={phase.error} />;
  if (phase.kind === "blocked") return <Blocked title={phase.title} body={phase.body} signOutButton />;

  const me = phase.me;
  // Settings calls this after it changes something /me reports (home access).
  const refreshMe = async (): Promise<Me | null> => {
    try {
      const fresh = await fetchMe();
      setPhase((p) => (p.kind === "ready" ? { kind: "ready", me: fresh } : p));
      return fresh;
    } catch {
      return null; // offline: keep what's shown
    }
  };
  return (
    <div class="app">
      {tab === "home" && <Home me={me} />}
      {tab === "activity" && <Activity me={me} />}
      {tab === "settings" && <Settings me={me} refreshMe={refreshMe} />}
      <TabBar current={tab} />
    </div>
  );
}

function SignIn({ error }: { error?: string }) {
  return (
    <main class="center-screen">
      <div class="hero">
        <Door state="CLOSED" width={224} />
        <h1>Garage</h1>
        <p class="lead">Open, close and check the garage door from anywhere.</p>
      </div>
      <div class="bottom">
        {error && <p class="fine error" role="status">{error}</p>}
        <button class="btn big primary" onClick={() => signIn()}>Sign in</button>
        <p class="fine">
          First time? Use the temporary password from your invite email. Then add a passkey, and next time it's just
          Face ID or your fingerprint. Accounts are invite-only.
        </p>
      </div>
    </main>
  );
}

function Blocked({ title, body, signOutButton }: { title: string; body: string; signOutButton?: boolean }) {
  return (
    <main class="center-screen">
      <div class="hero">
        <Door state="CLOSED" dim width={168} />
        <h1>{title}</h1>
        <p class="lead">{body}</p>
      </div>
      {signOutButton && (
        <div class="bottom">
          <button class="btn secondary" onClick={() => signOut()}>Sign out</button>
        </div>
      )}
    </main>
  );
}
