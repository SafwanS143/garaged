import { useEffect, useRef, useState } from "preact/hooks";
import { addPasskey } from "../auth";
import { api, ApiError, sleep, type Me } from "../api";
import { Icon, Logo, type IconKey } from "../components/Icon";
import { Sheet } from "../components/Sheet";
import { LiveSession } from "../live";
import { ackOutcome, activityItems, clockTime, doorView, pressAnyway, type Action, type ApiEvent, type Intent, type Status } from "../logic";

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

  function startLive() {
    // Before the first status arrives, start anyway (it saves a round trip);
    // a door known to be offline doesn't get a try.
    const s = statusRef.current;
    if (sessionRef.current || !videoRef.current || (s && !s.online) || document.hidden) return;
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

  function gotStatus(s: Status) {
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

  // Door status: every 1.5 s while moving or just after a tap, else every 5 s,
  // and not at all while the app is in the background.
  useEffect(() => {
    let timer = 0;
    let stopped = false;
    const tick = async () => {
      clearTimeout(timer);
      if (!document.hidden) {
        try {
          gotStatus(await api.status());
        } catch (e) {
          setLoadError(e instanceof ApiError ? e.message : "Couldn't reach the garage.");
        }
      }
      if (stopped) return;
      const s = statusRef.current;
      const fast = Date.now() < fastUntil.current || s?.state === "OPENING" || s?.state === "CLOSING";
      timer = window.setTimeout(tick, fast ? 1500 : 5000);
    };
    tick();
    loadEvents();
    startLive(); // at the same time as the first status, not after it
    const onVisible = () => {
      if (document.hidden) {
        // Backgrounded or closed: stop watching (the Pi stops ~20 s later).
        stopLive();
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

  async function send(intent: Intent, confirmMotion = false) {
    setConfirming(null);
    setBusy(true);
    setFeedback(null);
    fastUntil.current = Date.now() + 30_000;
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

  const view = status ? doorView(status, now, me.name) : null;
  const recent = activityItems(events, me.name).slice(0, 2);
  const offline = status ? !status.online : false;

  return (
    <main>
      <header class="top">
        <div class="brand">
          <Logo />
          <h1>Garage</h1>
        </div>
        {status && (
          <p class={`chip ${offline ? "t-gray" : "t-teal"}`} style={{ margin: 0 }}>
            <span class="dot" />
            {offline ? "Offline" : "Online"}
          </p>
        )}
      </header>

      {view?.banner && (
        <aside class={`banner t-${view.banner.tone}`} aria-live="polite">
          <Icon name="offline" size={22} />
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
          <p class="empty">
            {live === "connecting" ? "Connecting to the camera…" : photoError || (photoBusy ? "Taking a photo…" : "No photo yet")}
          </p>
        )}
        {/* Always in the page (iOS won't start a video that isn't), shown once it plays. */}
        <video ref={videoRef} class={live === "live" ? "on" : ""} muted playsInline autoPlay aria-label="Live video of the garage" />
        <span class="overlay tl">
          <span
            class="dot"
            style={{ background: live === "live" ? "var(--coral)" : live === "connecting" || photoBusy ? "var(--blue)" : "var(--muted)" }}
          />
          {live === "live" ? "LIVE" : live === "connecting" ? "CONNECTING" : photoBusy ? "TAKING PHOTO" : "PHOTO"}
        </span>
        {photo && live !== "live" && <span class="overlay tr">{clockTime(photo.at)}</span>}
        {liveNote && live === "off" && <span class="overlay bl">{liveNote}</span>}
        {live === "off" ? (
          <>
            <button class="icon-btn second" onClick={takePhoto} disabled={photoBusy || offline} aria-label="Take a new photo">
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
      </section>

      {!view && (
        <section class="door">
          <p class="meta" role="status">{loadError || "Checking the garage…"}</p>
        </section>
      )}

      {view && (
        <>
          <section class={`door t-${view.tone}`} aria-label="Door">
            <div class="door-row">
              <div class="tile">
                <Icon name={view.icon as IconKey} size={26} />
              </div>
              <div>
                <h2 aria-live="polite">{view.label}</h2>
                <p class="meta">{view.meta}</p>
                {!view.moving && <p class="by">{view.by}</p>}
              </div>
            </div>
            {view.moving && (
              <div class="progress" aria-hidden="true">
                <div style={{ width: `${Math.round(view.progress * 100)}%` }} />
              </div>
            )}
          </section>

          <div class="actions">
            <button
              class={`btn big ${view.action.kind}`}
              disabled={busy || !view.action.intent}
              onClick={() => {
                const intent = view.action.intent;
                if (!intent) return;
                if (view.action.confirm) ask(view.action); // the sheet keeps this action
                else send(intent);
              }}
            >
              <Icon name={view.action.icon as IconKey} size={22} width={2.4} />
              {busy ? "Sending…" : view.action.label}
            </button>
            {view.action.help && <p class="help">{view.action.help}</p>}
            {feedback && (
              <p class={`feedback${feedback.error ? " error" : ""}`} role="status">
                {!feedback.error && <span style={{ color: "var(--teal)", display: "grid" }}><Icon name="check" size={14} width={2.6} /></span>}
                {feedback.text}
              </p>
            )}
          </div>

          {!view.banner && recent.length > 0 && (
            <section class="recent" aria-labelledby="recent-h">
              <h2 class="section-h" id="recent-h" style={{ margin: "0 0 4px" }}>
                Recent <a href="#/activity">See all</a>
              </h2>
              <ul class="rows">
                {recent.map((r) => (
                  <li class={`row t-${r.tone}`} key={r.at}>
                    <span class="tile"><Icon name={r.icon as IconKey} size={16} /></span>
                    <span class="grow" style={{ flexDirection: "row", gap: "6px", whiteSpace: "nowrap", overflow: "hidden", textOverflow: "ellipsis", display: "block", fontSize: "14px" }}>
                      <strong>{r.title}</strong> <span style={{ color: "var(--muted)" }}>· {r.who}</span>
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
          <div style={{ display: "flex", flexDirection: "column", gap: "10px", marginTop: "8px" }}>
            <button class="btn caution-solid" onClick={() => send(confirming.intent as Intent, confirming.confirmMotion)}>{confirming.label}</button>
            <button class="btn secondary" onClick={() => setConfirming(null)}>Cancel</button>
          </div>
        </Sheet>
      )}
    </main>
  );
}
