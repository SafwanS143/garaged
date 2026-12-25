import { useEffect, useRef, useState } from "preact/hooks";
import { addPasskey } from "../auth";
import { api, ApiError, sleep, type Me } from "../api";
import { Door } from "../components/Door";
import { Icon, type IconKey } from "../components/Icon";
import { Sheet } from "../components/Sheet";
import { LiveSession } from "../live";
import { ackOutcome, activityItems, clockTime, doorView, pressAnyway, type Action, type ApiEvent, type Intent, type Status } from "../logic";
import { LanError, LanSession, probe, warmUp, type LanDoor } from "../lan/client";
import { RowMark } from "./Activity";
import { bannerText, CLOUD_SLOW_MS, lanAckText, nextPath, probeDue, type PathState, type StatusOutcome } from "../lan/path";
import { lanKey, lanProbeAt, lanTarget, rememberTarget, saveProbe } from "../lan/store";

// "Not now" on the passkey banner, remembered on this phone.
const PASSKEY_DISMISSED = "garage.passkeyDismissed";

export function Home({ me }: { me: Me }) {
  const [status, setStatus] = useState<Status | null>(null);
  const [loadError, setLoadError] = useState("");
  const [now, setNow] = useState(Date.now() / 1000);
  const [busy, setBusy] = useState(false);
  const [feedback, setFeedback] = useState<{ text: string; error?: boolean } | null>(null);
  const [confirming, setConfirming] = useState<Action | null>(null);
  const sheetFor = useRef(""); // the door state the open sheet was asked in
  const [photo, setPhoto] = useState<{ url: string; at: number } | null>(null);
  const [photoBusy, setPhotoBusy] = useState(false);
  const [photoError, setPhotoError] = useState("");
  const [events, setEvents] = useState<ApiEvent[]>([]);
  // Only when Cognito says this person has no passkey at all.
  const [passkeyPrompt, setPasskeyPrompt] = useState(me.passkeys === 0 && !localStorage.getItem(PASSKEY_DISMISSED));

  // Live video: "connecting" until the first frame is on screen.
  const [live, setLive] = useState<"off" | "connecting" | "live">("off");
  const [liveNote, setLiveNote] = useState("");
  const videoRef = useRef<HTMLVideoElement>(null);
  const sessionRef = useRef<LiveSession | null>(null);
  const wantLive = useRef(true); // false once the person pauses it, or after the 10-minute limit

  const statusRef = useRef<Status | null>(null);
  const fastUntil = useRef(0); // poll every 1.5 s until then (after a command)
  const photoBusyRef = useRef(false);
  // Status answers can arrive out of order (a slow one, a poll that crosses a
  // tap): each gets a number when it's asked for, and an older one is ignored.
  const asked = useRef(0);
  const newest = useRef(0);

  // Home access (docs/lan.md): cloud first; straight to the Pi over home
  // Wi-Fi when the cloud can't do the job. One Face ID opens a session.
  const canLan = () => me.home_access !== false && !!lanKey() && !!lanTarget();
  const [path, setPath] = useState<PathState>({ path: "cloud" });
  const pathRef = useRef<PathState>({ path: "cloud" });
  const lanRef = useRef<LanSession | null>(null);
  const lanTap = useRef(false); // a tap is on its way over home Wi-Fi
  const [lanDoor, setLanDoorState] = useState<LanDoor | null>(null);
  const lanDoorRef = useRef<LanDoor | null>(null); // for the polling loop
  const setLanDoor = (d: LanDoor | null) => {
    lanDoorRef.current = d;
    setLanDoorState(d);
  };

  function setPathState(p: PathState) {
    const was = pathRef.current.path;
    pathRef.current = p;
    setPath(p);
    if (p.path === "lan" && was !== "lan") {
      stopLive(); // the camera needs the internet
      warmUp(); // so the first tap goes straight to Face ID
    }
    if (p.path === "cloud" && was === "lan") {
      closeLan();
      setFeedback((f) => f ?? { text: "The internet is back." }); // a tap's answer stays up
      if (wantLive.current) startLive();
    }
  }

  function closeLan() {
    lanRef.current?.close();
    lanRef.current = null;
    setLanDoor(null);
  }

  /** A LAN session, opening one (Face ID) if there's none. From a tap only. */
  async function lanSession(): Promise<LanSession> {
    const cur = lanRef.current;
    if (cur?.open) return cur;
    cur?.close();
    const key = lanKey(), target = lanTarget();
    if (!key || !target) throw new LanError("off", "Home access isn't on for this phone.");
    const s = await LanSession.start(target, key.id);
    s.onClosed = () => {
      if (lanRef.current === s) {
        lanRef.current = null;
        setLanDoor(null);
      }
    };
    lanRef.current = s;
    if (s.door) setLanDoor(s.door);
    return s;
  }

  async function checkOverLan() {
    lanTap.current = true;
    setBusy(true);
    setFeedback(null);
    try {
      const s = await lanSession();
      setLanDoor(await s.status());
    } catch (e) {
      setFeedback({ text: e instanceof Error ? e.message : "Couldn't reach the garage.", error: true });
    } finally {
      lanTap.current = false;
      setBusy(false);
    }
  }

  function startLive() {
    // Before the first status arrives, start anyway (it saves a round trip);
    // a door known to be offline doesn't get a try.
    const s = statusRef.current;
    if (sessionRef.current || !videoRef.current || (s && !s.online) || document.hidden || pathRef.current.path === "lan") return;
    setLiveNote("");
    setLive("connecting");
    const session = new LiveSession(videoRef.current, {
      onLive: () => setLive("live"),
      onEnded: (end) => {
        if (sessionRef.current === session) sessionRef.current = null;
        setLive("off");
        // Keep the last frame up, like a photo taken just now.
        if (end.frame) setPhoto({ url: end.frame, at: Date.now() / 1000 });
        if (end.reason === "limit") {
          wantLive.current = false;
          setLiveNote("Live paused after 10 minutes");
        } else if (end.reason === "failed" || end.reason === "network") {
          setLiveNote(end.message);
          if (!end.frame) takePhoto();
        }
      },
    });
    sessionRef.current = session;
    session.start();
  }

  function stopLive() {
    sessionRef.current?.stop();
    sessionRef.current = null;
  }

  const loadEvents = () => api.events().then((r) => setEvents(r.events)).catch(() => undefined);

  async function takePhoto() {
    if (photoBusyRef.current) return;
    photoBusyRef.current = true;
    setPhotoBusy(true);
    setPhotoError("");
    try {
      const { id } = await api.snapshot();
      for (let i = 0; i < 40; i++) {
        await sleep(750);
        const r = await api.snapshotResult(id);
        if (r.status === "ready" && r.url) {
          setPhoto({ url: r.url, at: r.taken_at ?? Date.now() / 1000 });
          return;
        }
        if (r.status === "failed") {
          setPhotoError(r.message ?? "The camera didn't answer.");
          return;
        }
      }
      setPhotoError("The camera didn't answer.");
    } catch (e) {
      setPhotoError(e instanceof ApiError ? e.message : "The camera didn't answer.");
    } finally {
      photoBusyRef.current = false;
      setPhotoBusy(false);
    }
  }

  /** `at`: its number in `asked`; left out, it's news from right now. */
  function gotStatus(s: Status, at = ++asked.current) {
    if (at < newest.current) return;
    newest.current = at;
    const prev = statusRef.current;
    statusRef.current = s;
    setStatus(s);
    setLoadError("");
    const wasMoving = prev && (prev.state === "OPENING" || prev.state === "CLOSING");
    const moving = s.state === "OPENING" || s.state === "CLOSING";
    // Opening the app: straight to live video (a photo if live can't start).
    if (!prev?.online && s.online && wantLive.current) startLive();
    if (!s.online) stopLive();
    if (prev && prev.state_since !== s.state_since) loadEvents();
    // The "did it close?" photo: once the door stops (its housing shakes while
    // moving). Not needed while live video is showing it.
    if (wasMoving && !moving && s.online && !sessionRef.current) setTimeout(takePhoto, 1500);
  }

  /** One status call to the cloud, and what it says about the path. */
  async function cloudStatus(): Promise<StatusOutcome> {
    const t0 = performance.now();
    const at = ++asked.current;
    try {
      const s = await Promise.race([
        api.status(),
        sleep(CLOUD_SLOW_MS + 500).then(() => {
          throw new ApiError(0, "slow", "The garage is slow to answer.");
        }),
      ]);
      rememberTarget(s.lan);
      gotStatus(s, at);
      return { answered: true, ms: performance.now() - t0, online: s.online };
    } catch (e) {
      setLoadError(e instanceof ApiError ? e.message : "Couldn't reach the garage.");
      // An answer from the API that isn't a server failure (401, 403) says
      // the cloud works; no answer, or a 5xx, says it doesn't.
      const answered = e instanceof ApiError && e.status > 0 && e.status < 500;
      return { answered, ms: performance.now() - t0 };
    }
  }

  // Door status: every 1.5 s while moving or just after a tap, else every 5 s,
  // and not at all while the app is in the background.
  useEffect(() => {
    let timer = 0;
    let stopped = false;
    const tick = async () => {
      clearTimeout(timer);
      if (!document.hidden) {
        const out = await cloudStatus();
        // Not in the middle of a home Wi-Fi tap: moving to the cloud closes
        // the session, and the tap's answer with it. The next poll moves.
        if (!lanTap.current) setPathState(nextPath(pathRef.current, out, canLan()));
        const lan = lanRef.current;
        if (pathRef.current.path === "lan" && lan?.open) {
          lan.status().then(setLanDoor).catch(() => undefined);
        }
        // Ready for when the cloud isn't: can this phone reach the Pi directly?
        const target = lanTarget();
        if (target && probeDue(canLan(), pathRef.current.path, lanProbeAt(), Date.now())) {
          saveProbe({ ok: false, ms: 0, at: Date.now(), sent: true }); // claims the slot
          probe(target).then((ms) => ms !== null && saveProbe({ ok: true, ms, at: Date.now() }));
        }
      }
      if (stopped) return;
      const s = statusRef.current;
      const d = lanRef.current?.open ? lanDoorRef.current : null;
      const moving = (x?: string) => x === "OPENING" || x === "CLOSING";
      const fast = Date.now() < fastUntil.current || moving(s?.state) || moving(d?.state);
      timer = window.setTimeout(tick, fast ? 1500 : 5000);
    };
    tick();
    loadEvents();
    startLive(); // at the same time as the first status, not after it
    const onVisible = () => {
      if (document.hidden) {
        // Backgrounded or closed: stop watching (the Pi stops ~20 s later),
        // and end any home Wi-Fi session (the next tap asks for Face ID).
        stopLive();
        closeLan();
      } else {
        tick();
        loadEvents();
        if (wantLive.current) startLive();
      }
    };
    document.addEventListener("visibilitychange", onVisible);
    const clock = window.setInterval(() => setNow(Date.now() / 1000), 1000);
    return () => {
      stopped = true;
      clearTimeout(timer);
      clearInterval(clock);
      document.removeEventListener("visibilitychange", onVisible);
      stopLive();
      closeLan();
    };
  }, []);

  function ask(action: Action) {
    sheetFor.current = statusRef.current?.state ?? "";
    setConfirming(action);
  }

  // A sheet asked about one door state ("stopped part-way") is wrong once the
  // door has moved on, and its button would then do something else.
  useEffect(() => {
    if (!confirming || !status || !sheetFor.current || status.state === sheetFor.current) return;
    setConfirming(null);
    setFeedback({ text: "The door changed while you were deciding, so nothing was pressed." });
  }, [status?.state]);

  /** A tap over home Wi-Fi: Face ID if no session is open, then the command. */
  async function sendLan(intent: Intent, confirmMotion: boolean) {
    lanTap.current = true;
    try {
      const s = await lanSession();
      const ack = await s.command(intent, confirmMotion);
      if (ack.code === "moving") {
        setFeedback({ text: "The door looks like it's moving.", error: true });
        ask(pressAnyway);
      } else {
        setFeedback(lanAckText(ack));
      }
      if (ack.state && s.door) setLanDoor({ ...s.door, state: ack.state, state_since: Date.now() / 1000 });
      s.status().then(setLanDoor).catch(() => undefined);
    } catch (e) {
      setFeedback({ text: e instanceof Error ? e.message : "Couldn't reach the garage.", error: true });
    } finally {
      lanTap.current = false;
    }
  }

  async function send(intent: Intent, confirmMotion = false) {
    setConfirming(null);
    setBusy(true);
    setFeedback(null);
    fastUntil.current = Date.now() + 30_000;
    // One path per tap: the one in use now. Never retried on the other.
    if (pathRef.current.path === "lan") {
      await sendLan(intent, confirmMotion);
      setBusy(false);
      return;
    }
    try {
      const { id } = await api.command(intent, confirmMotion);
      let done = false;
      for (let i = 0; i < 20 && !done; i++) {
        await sleep(300);
        const r = await api.commandResult(id);
        if (!r.ack) continue;
        done = true;
        const a = r.ack;
        if (a.ok && a.code === "pressed") {
          const ms = r.timings?.api_to_pi_ms;
          const noCamera = a.motion_check === "unavailable";
          setFeedback({ text: noCamera ? ackOutcome(a).text : ms ? `Reached the garage in ${(ms / 1000).toFixed(2)} s` : "Done" });
          const s = statusRef.current;
          if (s && a.state) {
            gotStatus({ ...s, state: a.state as Status["state"], state_since: a.done_at, source: `app (${me.name})`, reason: "" });
          }
        } else {
          const out = ackOutcome(a);
          setFeedback({ text: out.text, error: out.error });
          if (out.ask) ask(pressAnyway); // "Door looks like it's moving. Press anyway?"
        }
      }
      if (!done) setFeedback({ text: "Sent. The garage hasn't answered yet." });
    } catch (e) {
      setFeedback({ text: e instanceof ApiError ? e.message : "Couldn't send that. Try again.", error: true });
    } finally {
      setBusy(false);
    }
  }

  const onLan = path.path === "lan";
  // On home Wi-Fi: the door as the Pi says it over the open session, else the
  // last thing the cloud said (marked as such).
  const lanStatus: Status | null =
    onLan && lanDoor
      ? { state: lanDoor.state as Status["state"], state_since: lanDoor.state_since, source: lanDoor.source, reason: lanDoor.reason,
          online: true, report_age_s: 0, close_paused: lanDoor.close_paused }
      : onLan && status
        ? { ...status, online: true }
        : null;
  const shown = lanStatus ?? status;
  const view = shown ? doorView(shown, now, me.name) : null;
  const stale = onLan && !lanDoor; // what's shown is from before the outage
  const recent = activityItems(events, me.name).slice(0, 2);
  const offline = onLan ? true : status ? !status.online : false;
  const lanBanner = bannerText(path);

  return (
    <main>
      <header class="top">
        <h1>Garage</h1>
        {onLan ? (
          <p class="chip t-blue">
            <span class="dot" />
            Home Wi-Fi
          </p>
        ) : status && (
          <p class={`chip ${offline ? "t-gray" : "t-teal"}`}>
            <span class="dot" />
            {offline ? "Offline" : "Online"}
          </p>
        )}
      </header>

      {lanBanner && (
        <aside class="banner t-blue" aria-live="polite">
          <Icon name="wifi" size={22} />
          <div>
            <p class="b-title">{lanBanner.title}</p>
            <p class="b-body">{lanBanner.body}</p>
          </div>
        </aside>
      )}

      {!onLan && view?.banner && (
        <aside class={`banner t-${view.banner.tone}`} aria-live="polite">
          <Icon name={view.banner.tone === "gray" ? "offline" : "warn"} size={22} />
          <div>
            <p class="b-title">{view.banner.title}</p>
            <p class="b-body">{view.banner.body}</p>
          </div>
        </aside>
      )}

      {passkeyPrompt && (
        <aside class="banner t-teal">
          <Icon name="key" size={22} />
          <div>
            <p class="b-title">Add a passkey to this phone</p>
            <p class="b-body">Next time you sign in with Face ID or your fingerprint, no password.</p>
            <div class="b-actions">
              <button class="small-btn allow" onClick={addPasskey}>
                Add passkey
              </button>
              <button class="small-btn" onClick={() => { localStorage.setItem(PASSKEY_DISMISSED, "1"); setPasskeyPrompt(false); }}>
                Not now
              </button>
            </div>
          </div>
        </aside>
      )}

      <section class={`camera${offline ? " stale" : ""}`} aria-label="Camera">
        {photo ? (
          <img src={photo.url} alt={`The garage at ${clockTime(photo.at)}`} />
        ) : (
          <p class={`empty${!onLan && (live === "connecting" || photoBusy) ? " waiting" : ""}`}>
            <Icon name="camera" size={26} width={1.6} />
            {onLan
              ? "The camera needs the internet"
              : live === "connecting" ? "Connecting to the camera…" : photoError || (photoBusy ? "Taking a photo…" : "No photo yet")}
          </p>
        )}
        {/* Always in the page (iOS won't start a video that isn't), shown once it plays. */}
        <video ref={videoRef} class={live === "live" ? "on" : ""} muted playsInline autoPlay aria-label="Live video of the garage" />
        {(photo || live === "live") && (
          <span class={`overlay tl${live === "live" ? " t-coral live" : live === "connecting" || photoBusy ? " t-blue busy" : " t-gray"}`}>
            <span class="dot" />
            {live === "live" ? "Live" : live === "connecting" ? "Connecting" : photoBusy ? "Taking a photo" : "Photo"}
            {photo && live !== "live" && <span class="at">{clockTime(photo.at)}</span>}
          </span>
        )}
        {liveNote && live === "off" && <span class="overlay bl">{liveNote}</span>}
        <span class="cam-keys">
        {live === "off" ? (
          <>
            <button class="icon-btn" onClick={takePhoto} disabled={photoBusy || offline} aria-label="Take a new photo">
              <span class={photoBusy ? "spin" : ""} style={{ display: "grid" }}>
                <Icon name="refresh" size={20} />
              </span>
            </button>
            <button
              class="icon-btn"
              onClick={() => {
                wantLive.current = true;
                startLive();
              }}
              disabled={offline}
              aria-label="Watch live"
            >
              <Icon name="play" size={20} />
            </button>
          </>
        ) : (
          <button
            class="icon-btn"
            onClick={() => {
              wantLive.current = false;
              stopLive();
            }}
            aria-label="Pause live video"
          >
            <Icon name="pause" size={20} />
          </button>
        )}
        </span>
      </section>

      {!view && (
        <section class="door">
          <div class="door-row">
            <p class="meta" role="status">{onLan ? "Check the door over home Wi-Fi to see where it is." : loadError || "Checking the garage…"}</p>
            <Door state="CLOSED" dim />
          </div>
          {onLan && (
            <button class={`btn big primary${busy ? " busy" : ""}`} disabled={busy} onClick={checkOverLan}>
              {busy ? <Spinner /> : <Icon name="wifi" size={22} width={2.4} />}
              {busy ? "Checking…" : "Check the door"}
            </button>
          )}
        </section>
      )}

      {view && (
        <>
          <section class={`door t-${view.tone}`} aria-label="Door">
            <div class="door-row">
              <div class="says">
                <h2 class={view.label.length > 9 ? "long" : ""} aria-live="polite">{view.label}</h2>
                <p class="meta">{stale ? "Last known, before the internet went down" : view.meta}</p>
                {/* Same height either way: the button below mustn't move under a finger. */}
                {view.moving ? (
                  <div class="progress" aria-hidden="true">
                    <div style={{ transform: `scaleX(${view.progress.toFixed(3)})` }} />
                  </div>
                ) : (
                  <p class="by">{view.by}</p>
                )}
              </div>
              <Door state={shown!.state} since={now - shown!.state_since} moving={view.moving} dim={stale || !shown!.online} />
            </div>
          </section>

          <div class="actions">
            <button
              class={`btn big ${view.action.kind}${busy ? " busy" : ""}`}
              disabled={busy || !view.action.intent}
              onClick={() => {
                const intent = view.action.intent;
                if (!intent) return;
                if (view.action.confirm) ask(view.action); // the sheet keeps this action
                else send(intent);
              }}
            >
              {/* Held down until the garage answers. A new label fades in. */}
              <span class="face" key={busy ? "busy" : view.action.label}>
                {busy ? <Spinner /> : <Icon name={view.action.icon as IconKey} size={22} width={2.4} />}
                {busy ? "Sending…" : view.action.label}
              </span>
            </button>
            {view.action.help && <p class="help">{view.action.help}</p>}
            {stale && (
              <button class="btn secondary" disabled={busy} onClick={checkOverLan}>
                <Icon name="wifi" size={18} />Check the door now
              </button>
            )}
            {feedback && (
              <p key={feedback.text} class={`feedback${feedback.error ? " error" : ""}`} role="status">
                <Icon name={feedback.error ? "warn" : "check"} size={15} width={2.6} />
                {feedback.text}
              </p>
            )}
          </div>

          {!view.banner && recent.length > 0 && (
            <section class="recent" aria-labelledby="recent-h">
              <h2 class="section-h" id="recent-h">
                Recent <a href="#/activity">See all</a>
              </h2>
              <ul class="rows">
                {recent.map((r) => (
                  <li class={`row t-${r.tone}`} key={r.at}>
                    <RowMark icon={r.icon} />
                    <span class="what">
                      <strong>{r.title}</strong> {r.who}
                    </span>
                    <span class="time">{clockTime(r.at)}</span>
                  </li>
                ))}
              </ul>
            </section>
          )}
        </>
      )}

      {confirming?.confirm && confirming.intent && (
        <Sheet title={confirming.confirm.title} onClose={() => setConfirming(null)}>
          <h2>{confirming.confirm.title}</h2>
          <p>{confirming.confirm.body}</p>
          <div class="choose">
            <button class="btn caution-solid" onClick={() => send(confirming.intent as Intent, confirming.confirmMotion)}>{confirming.label}</button>
            <button class="btn secondary" onClick={() => setConfirming(null)}>Cancel</button>
          </div>
        </Sheet>
      )}
    </main>
  );
}

function Spinner() {
  return <span class="spinner" aria-hidden="true" />;
}
