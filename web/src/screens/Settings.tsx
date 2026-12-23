import { useEffect, useRef, useState } from "preact/hooks";
import { addPasskey, signOut } from "../auth";
import { config } from "../config";
import { api, ApiError, type AlertSettings, type Key, type Me, type Person, type SettingsChange } from "../api";
import { Icon } from "../components/Icon";
import { Sheet } from "../components/Sheet";
import { TravelCard } from "../components/TravelCard";
import type { Travel } from "../travel";
import { alertSummary, changeHours, healthRows, minutesLabel, pinProblem, stepAlert, stepCooldown, stepReminder, type Status } from "../logic";
import { disablePush, enablePush, isApple, pushState, PushSetupError, type PushState } from "../push";
import { createLanKey } from "../lan/passkey";
import { lanKey, lanTarget, saveLanKey } from "../lan/store";
import { homeAccessRows, phoneLabel } from "../lan/path";

type SheetState =
  | { kind: "addKey" }
  | { kind: "newKey"; key: Key }
  | { kind: "revoke"; key: Key }
  | { kind: "invite" }
  | { kind: "remove"; person: Person }
  | { kind: "lanOff"; person: Person; key: { id: string; label: string } }
  | null;

const scopeName = { operate: "Open and close", "close-only": "Close only" };

/** "added Dec 22, 5:41 PM", told apart when one phone has several. */
function addedText(iso: string): string {
  const t = Date.parse(iso);
  if (!iso || Number.isNaN(t)) return "added earlier";
  return `added ${new Date(t).toLocaleString(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" })}`;
}

function ago(iso: string): string {
  if (!iso) return "not used yet";
  const mins = Math.round((Date.now() - Date.parse(iso)) / 60_000);
  if (mins < 2) return "used just now";
  if (mins < 60) return `used ${mins} min ago`;
  const h = Math.round(mins / 60);
  if (h < 24) return `used ${h} h ago`;
  const d = Math.round(h / 24);
  return d === 1 ? "used yesterday" : `used ${d} days ago`;
}

export function Settings({ me, refreshMe }: { me: Me; refreshMe: () => Promise<Me | null> }) {
  const [keys, setKeys] = useState<Key[] | null>(null);
  const [people, setPeople] = useState<Person[] | null>(null);
  const [sheet, setSheet] = useState<SheetState>(null);
  const [error, setError] = useState("");
  const [note, setNote] = useState("");

  // Door alerts on this phone, and the door's alert settings.
  const [push, setPush] = useState<PushState | null>(null);
  const [pushBusy, setPushBusy] = useState(false);
  const pushKey = useRef<Promise<string> | null>(null);
  const [alerts, setAlerts] = useState<AlertSettings | null>(null);
  const [travel, setTravel] = useState<Travel | null>(null);
  const [saveNote, setSaveNote] = useState("");
  const [catNote, setCatNote] = useState("");
  const pending = useRef<SettingsChange>({});
  const [googlePin, setGooglePin] = useState(!!me.google_pin);
  const [pinSheet, setPinSheet] = useState(false);
  const saveTimer = useRef<ReturnType<typeof setTimeout>>(undefined);

  const [device, setDevice] = useState<Status | null>(null);

  // Home access on this phone (docs/lan.md): its own LAN passkey, as this
  // phone remembers it. The app forgets it only when a fresh GET /me no
  // longer lists it (lan/store.ts reconcileLanKey); this page asks for one
  // each time it opens, so a key removed elsewhere shows off here.
  const [lan, setLan] = useState(lanKey);
  const [lanBusy, setLanBusy] = useState(false);
  useEffect(() => {
    if (me.home_access && me.kind === "person") void refreshMe().then((fresh) => fresh && setLan(lanKey()));
  }, []);
  // This person's other phones (and browsers) with home access, so they can
  // tidy up ones they no longer use without asking an admin.
  const otherLanKeys = me.home_access && me.kind === "person" ? (me.lan_keys ?? []).filter((k) => k.id !== lan?.id) : [];

  /** After a home-access change: the app's copy of me, this page's switch,
   * and (admins) People. */
  async function syncMe() {
    const fresh = await refreshMe();
    if (fresh) setLan(lanKey());
    load();
  }

  async function removeOtherLanKey(k: { id: string; label: string }) {
    setError("");
    setNote("");
    setLanBusy(true);
    try {
      await api.removeLanKey(k.id).catch((e) => {
        if (!(e instanceof ApiError && e.status === 404)) throw e;
      });
      setNote(`Home access removed from ${k.label}.`);
      await syncMe();
    } catch (e) {
      setError(msg(e));
    } finally {
      setLanBusy(false);
    }
  }

  async function toggleLan() {
    setError("");
    setNote("");
    setLanBusy(true);
    try {
      if (lan) {
        await api.removeLanKey(lan.id).catch((e) => {
          if (!(e instanceof ApiError && e.status === 404)) throw e;
        });
        saveLanKey(null);
        setLan(null);
        setNote("Home access is off on this phone.");
        void syncMe();
      } else {
        const label = phoneLabel(navigator.userAgent, matchMedia("(display-mode: standalone)").matches);
        const k = await createLanKey(`${me.name} (${label})`); // Face ID
        await api.addLanKey(k.id, k.spki, label);
        const saved = { id: k.id, label, saved_at: Date.now() };
        saveLanKey(saved);
        setLan(saved);
        void syncMe(); // so the app's copy of me lists it (and the offline copy too)
        setNote(
          lanTarget()
            ? "Home access is on. If the internet goes down, the app talks to the garage over home Wi-Fi."
            : "Home access is on. Open the Home tab once while online so this phone learns where the garage is.",
        );
      }
    } catch (e) {
      const name = (e as Error).name;
      setError(
        name === "NotAllowedError"
          ? "Face ID was cancelled, so home access stayed off."
          : e instanceof ApiError && e.code === "too_many"
            ? "Home access is on for 5 phones already. Remove one you don't use under this switch, then try again."
            : msg(e),
      );
    } finally {
      setLanBusy(false);
    }
  }

  const load = () => {
    if (!me.admin) return;
    api.status().then(setDevice).catch(() => undefined);
    api.travel().then(setTravel).catch(() => undefined); // the card just stays away
    api.keys().then((r) => setKeys(r.keys)).catch((e) => setError(msg(e)));
    api.people().then((r) => setPeople(r.people)).catch((e) => setError(msg(e)));
  };
  useEffect(load, []);

  useEffect(() => {
    api.settings().then(setAlerts).catch(() => undefined); // only the summary line needs it
    pushState()
      .then((s) => {
        setPush(s);
        if (s === "on" || s === "off") fetchKey();
      })
      .catch(() => setPush("unsupported"));
    // Leaving the page saves a stepper change that's still waiting.
    return () => {
      clearTimeout(saveTimer.current);
      void flushSettings();
    };
  }, []);

  // Fetched before the tap, so the tap goes straight to the permission prompt.
  function fetchKey(): Promise<string> {
    const p = api.pushKey().then((r) => r.public_key);
    p.catch(() => (pushKey.current = null)); // try again on the tap
    pushKey.current = p;
    return p;
  }

  function togglePush() {
    setError("");
    setNote("");
    setPushBusy(true);
    const done = () => setPushBusy(false);
    if (push === "on") {
      disablePush()
        .then(() => setPush("off"))
        .catch((e) => setError(pushMsg(e)))
        .finally(done);
      return;
    }
    // Nothing awaited before this: iOS only prompts during the tap itself.
    enablePush(pushKey.current ?? fetchKey())
      .then(() => {
        setPush("on");
        setNote("Door alerts are on for this phone. Send a test to see one.");
      })
      .catch(async (e) => {
        setError(pushMsg(e));
        setPush(await pushState().catch(() => "unsupported" as const));
      })
      .finally(done);
  }

  async function sendTest() {
    setError("");
    setNote("");
    setPushBusy(true);
    try {
      const r = await api.pushTest();
      if (r.sent > 0) setNote("Sent. It should arrive in a few seconds.");
      else if (r.removed > 0) setError("This phone's alerts had expired. Turn Door alerts off and on again.");
      else setError("It didn't go through. Try again in a moment.");
    } catch (e) {
      setError(msg(e));
    } finally {
      setPushBusy(false);
    }
  }

  // Stepper taps show at once and save together, 0.7 s after the last one.
  function changeSettings(change: SettingsChange) {
    setAlerts((s) => (s ? { ...s, ...change } : s));
    pending.current = { ...pending.current, ...change };
    setSaveNote("");
    setCatNote("");
    clearTimeout(saveTimer.current);
    saveTimer.current = setTimeout(() => void flushSettings(), 700);
  }

  async function flushSettings() {
    const change = pending.current;
    if (Object.keys(change).length === 0) return;
    pending.current = {};
    // Each part of the page says what happened to its own change.
    const cats = Object.keys(change).some((k) => k.startsWith("cat_"));
    const door = Object.keys(change).some((k) => k.startsWith("open_"));
    if (door) setSaveNote("Saving…");
    if (cats) setCatNote("Saving…");
    try {
      const saved = await api.saveSettings(change);
      if (Object.keys(pending.current).length === 0) setAlerts(saved); // newer taps win
      if (door) setSaveNote("Saved. It applies right away, even if the door is open now.");
      if (cats) setCatNote(saved.sent_to_garage === false ? "Saved, but the garage couldn't be told yet. It will be within a day." : "Saved.");
    } catch (e) {
      setSaveNote("");
      setCatNote("");
      setError(msg(e));
      api.settings().then(setAlerts).catch(() => undefined); // show what's really stored
    }
  }

  async function act(fn: () => Promise<unknown>, done?: string) {
    setError("");
    try {
      await fn();
      if (done) setNote(done);
      load();
    } catch (e) {
      setError(msg(e));
    }
  }

  // Revoked keys are gone for good: no reason to list them (the audit log keeps them).
  const activeKeys = (keys ?? []).filter((k) => k.status !== "revoked");
  const listedPeople = (people ?? []).filter((p) => p.status !== "removed");

  return (
    <main>
      <h1 class="page-title">Settings</h1>

      <section class="account t-teal" aria-label="Account">
        <span class="avatar" aria-hidden="true">{me.name.charAt(0).toUpperCase()}</span>
        <span style={{ flex: 1, minWidth: 0 }}>
          <strong style={{ display: "block", fontSize: "16px" }}>{me.name}</strong>
          <span style={{ fontSize: "13px", color: "var(--muted)" }}>{me.admin ? "Admin" : "Family"}</span>
        </span>
        <button class="small-btn" style={{ minHeight: "44px" }} onClick={() => signOut()}>Sign out</button>
      </section>

      <section class="section" aria-labelledby="phone-h">
        <h2 class="section-h" id="phone-h">On this phone</h2>
        <div class="card">
          <div class="row" style={{ alignItems: "center" }}>
            <span class="grow">
              <span class="name">
                Passkey
                {(me.passkeys ?? 0) > 0 && <span class="tag" style={{ background: "rgba(45,212,191,0.14)", color: "var(--teal)" }}>On</span>}
              </span>
              <span class="sub">{passkeyText(me.passkeys)}</span>
            </span>
            <button class="small-btn allow" onClick={addPasskey}>{(me.passkeys ?? 0) > 0 ? "Add another" : "Add"}</button>
          </div>
          {me.home_access && me.kind === "person" && (
            <div class="row" style={{ alignItems: "center" }}>
              <span class="grow">
                <span class="name">
                  Use at home without internet
                  {lan && <span class="tag" style={{ background: "rgba(45,212,191,0.14)", color: "var(--teal)" }}>On</span>}
                </span>
                <span class="sub">
                  {lan
                    ? "If the internet or the cloud is down, the app opens and closes the garage over home Wi-Fi, with Face ID."
                    : "Turn on to open and close the garage over home Wi-Fi when the internet is down. Needs Face ID or your fingerprint."}
                </span>
                {otherLanKeys.length > 0 && (
                  <>
                    <span class="sub" style={{ marginTop: "6px" }}>Also on for you:</span>
                    {otherLanKeys.map((k) => (
                      <span class="sub" key={k.id} style={{ display: "flex", alignItems: "center", gap: "8px" }}>
                        {k.label} · {addedText(k.added_at)}
                        <button class="small-btn danger" disabled={lanBusy} aria-label={`Remove home access for ${k.label}, ${addedText(k.added_at)}`}
                          onClick={() => removeOtherLanKey(k)}>Remove</button>
                      </span>
                    ))}
                  </>
                )}
              </span>
              <button
                type="button"
                class="switch"
                role="switch"
                aria-checked={!!lan}
                aria-label="Use at home without internet"
                disabled={lanBusy}
                onClick={toggleLan}
              >
                <span class="track"><span class="thumb" /></span>
              </button>
            </div>
          )}
          <div class="row" style={{ alignItems: "center" }}>
            <span class="grow">
              <span class="name">
                Door alerts
                {push === "on" && <span class="tag" style={{ background: "rgba(45,212,191,0.14)", color: "var(--teal)" }}>On</span>}
              </span>
              <span class="sub">{pushText(push, alerts)}</span>
              {push === "on" && (
                <span class="btns">
                  <button class="small-btn" disabled={pushBusy} onClick={sendTest}>Send a test</button>
                </span>
              )}
            </span>
            <button
              type="button"
              class="switch"
              role="switch"
              aria-checked={push === "on"}
              aria-label="Door alerts on this phone"
              disabled={pushBusy || (push !== "on" && push !== "off")}
              onClick={togglePush}
            >
              <span class="track"><span class="thumb" /></span>
            </button>
          </div>
        </div>
      </section>

      {me.google_home && me.kind === "person" && (
        <section class="section" aria-labelledby="google-h">
          <h2 class="section-h" id="google-h">Google Home</h2>
          <div class="card">
            <div class="row" style={{ alignItems: "center" }}>
              <span class="grow">
                <span class="name">
                  Voice PIN
                  {googlePin && <span class="tag" style={{ background: "rgba(45,212,191,0.14)", color: "var(--teal)" }}>Set</span>}
                </span>
                <span class="sub">
                  {googlePin
                    ? "Google asks for it before opening the garage. Closing doesn't need it."
                    : "Off: anyone who can talk to your Google phone or speaker can open the garage. Set a PIN to have Google ask for it first."}
                </span>
                {googlePin && (
                  <span class="btns">
                    <button class="small-btn" onClick={() =>
                      act(async () => { await api.removeGooglePin(); setGooglePin(false); }, "PIN removed. Google opens the garage without asking.")}>
                      Remove
                    </button>
                  </span>
                )}
              </span>
              <button class="small-btn allow" onClick={() => setPinSheet(true)}>{googlePin ? "Change" : "Set"}</button>
            </div>
          </div>
        </section>
      )}

      {(error || note) && (
        <p class="page-lead" role="status" style={{ color: error ? "var(--coral)" : "var(--teal)", marginTop: "16px" }}>
          {error || note}
        </p>
      )}

      {me.admin && (
        <>
          <div class="admin-h">
            <p class="display">
              <span style={{ color: "var(--teal)", display: "grid" }}><Icon name="shield" size={20} /></span>Admin
            </p>
            <p class="sub">Only admins see this part. Family accounts don't.</p>
          </div>

          <section class="section" aria-labelledby="alerts-h" style={{ marginTop: "16px" }}>
            <h2 class="section-h" id="alerts-h">Open-door alerts</h2>
            <p class="section-p">
              For everyone with door alerts on, however the door was opened: app, voice, wall button or remote.
            </p>
            <div class="card">
              {alerts === null ? (
                <div class="row"><span class="sub">Loading…</span></div>
              ) : (
                <>
                  <Stepper
                    label="Alert when open for"
                    hint={`${minutesLabel(alerts.limits.open_alert_min.min)} to ${minutesLabel(alerts.limits.open_alert_min.max)}`}
                    value={alerts.open_alert_min}
                    downLabel="Alert sooner"
                    upLabel="Alert later"
                    onStep={(dir) => changeSettings({ open_alert_min: stepAlert(alerts.open_alert_min, dir, alerts.limits.open_alert_min) })}
                    canDown={alerts.open_alert_min > alerts.limits.open_alert_min.min}
                    canUp={alerts.open_alert_min < alerts.limits.open_alert_min.max}
                  />
                  <Stepper
                    label="Then remind every"
                    hint="Until it's closed. Off sends one alert."
                    value={alerts.open_reminder_min}
                    downLabel="Remind less often"
                    upLabel="Remind more often"
                    onStep={(dir) => changeSettings({ open_reminder_min: stepReminder(alerts.open_reminder_min, dir, alerts.limits.open_reminder_min) })}
                    canDown={alerts.open_reminder_min > 0}
                    canUp={alerts.open_reminder_min < alerts.limits.open_reminder_min.max}
                  />
                </>
              )}
            </div>
            <p class="section-p" role="status" style={{ marginTop: "8px", minHeight: "19px" }}>{saveNote}</p>
          </section>

          <section class="section" aria-labelledby="cats-h">
            <h2 class="section-h" id="cats-h">Cat alerts</h2>
            <p class="section-p">
              The camera looks for a cat at night and sends admins one photo. It sees about a third of the floor, so a
              cat along the walls or under a car can be missed.
            </p>
            <div class="card">
              {alerts === null ? (
                <div class="row"><span class="sub">Loading…</span></div>
              ) : (
                <>
                  <div class="row" style={{ alignItems: "center" }}>
                    <span class="grow">
                      <span class="name">Look for cats</span>
                      <span class="sub">To admins with door alerts on.</span>
                    </span>
                    <button type="button" class="switch" role="switch" aria-checked={alerts.cat_alerts} aria-label="Look for cats"
                      onClick={() => changeSettings({ cat_alerts: !alerts.cat_alerts })}>
                      <span class="track"><span class="thumb" /></span>
                    </button>
                  </div>
                  {alerts.cat_alerts && (
                    <>
                      <div class="row" style={{ flexWrap: "wrap" }}>
                        <span class="grow" style={{ flexBasis: "100%" }}>
                          <span class="name">Between</span>
                          <span class="sub">Any hours, past midnight too.</span>
                        </span>
                        <span class="times">
                          {(["from", "to"] as const).map((end, i) => (
                            <input key={end} class="input" type="time" required aria-label={end === "from" ? "Start looking at" : "Stop looking at"}
                              value={alerts.cat_hours.split("-")[i]}
                              onChange={(e) => {
                                const next = changeHours(alerts.cat_hours, end, e.currentTarget.value);
                                if (next) changeSettings({ cat_hours: next });
                                else {
                                  e.currentTarget.value = alerts.cat_hours.split("-")[i];
                                  setCatNote("Pick two different times.");
                                }
                              }} />
                          ))}
                        </span>
                      </div>
                      <Stepper
                        label="At most one every"
                        hint="A cat that comes and goes is one alert."
                        value={alerts.cat_cooldown_min}
                        downLabel="Cat alerts more often"
                        upLabel="Cat alerts less often"
                        onStep={(dir) => changeSettings({ cat_cooldown_min: stepCooldown(alerts.cat_cooldown_min, dir, alerts.limits.cat_cooldown_min) })}
                        canDown={alerts.cat_cooldown_min > alerts.limits.cat_cooldown_min.min}
                        canUp={alerts.cat_cooldown_min < alerts.limits.cat_cooldown_min.max}
                      />
                    </>
                  )}
                </>
              )}
            </div>
            <p class="section-p" role="status" style={{ marginTop: "8px", minHeight: "19px" }}>{catNote}</p>
          </section>

          <section class="section" aria-labelledby="device-h">
            <h2 class="section-h" id="device-h">Device health</h2>
            <p class="section-p">From the garage Pi's last report (every 5 minutes). Alarms email you if it goes offline, gets near 0 °C or keeps losing Wi-Fi.</p>
            <div class="card">
              <ul class="rows">
                {device === null && <li class="row"><span class="sub">Loading…</span></li>}
                {device !== null && [...healthRows(device), ...homeAccessRows(device.lan, alerts?.lan_probe, Date.now())].map((r) => (
                  <li class="row" key={r.label}>
                    <span class="grow">
                      <span class="name">{r.label}</span>
                      <span class="sub" style={r.warn ? { color: "var(--coral)" } : undefined}>{r.value}</span>
                    </span>
                  </li>
                ))}
              </ul>
            </div>
            {travel && (
              <>
                <p class="section-p" style={{ margin: "20px 4px 0" }}>
                  How long the door takes, checked once a day with the weather allowed for. Getting slower usually means
                  it needs oil or a look, and you get an alert.
                </p>
                <TravelCard
                  travel={travel}
                  now={Date.now() / 1000}
                  onChange={setTravel}
                  onNote={(t) => { setError(""); setNote(t); }}
                  onError={(e) => { setNote(""); setError(msg(e)); }}
                />
              </>
            )}
          </section>

          <section class="section" aria-labelledby="keys-h">
            <h2 class="section-h" id="keys-h">Voice and shortcuts</h2>
            <p class="section-p">
              Keys for Siri and Galaxy shortcuts, one per device. They don't affect the app itself: to pause someone's
              app, restrict them under People. Restrict pauses a key until you allow it again; Revoke ends it for good.
            </p>
            <div class="card">
              <ul class="rows">
                {keys === null && <li class="row"><span class="sub">Loading…</span></li>}
                {keys !== null && activeKeys.length === 0 && (
                  <li class="row"><span class="sub">No voice keys yet. Add one for each phone that uses Siri or a shortcut.</span></li>
                )}
                {activeKeys.map((k) => (
                  <li class={`row${k.status === "revoked" ? " dim" : ""}`} key={k.id}>
                    <span class="tile" style={{ background: "var(--surface-2)" }}><Icon name="phone" size={20} /></span>
                    <span class="grow">
                      <span class="name">
                        {k.name}
                        {k.status === "restricted" && <span class="tag">Restricted</span>}
                      </span>
                      <span class="sub">{scopeName[k.scope]} · voice {ago(k.last_used_at)}</span>
                      <span class="btns">
                        {k.status === "restricted" ? (
                          <button class="small-btn allow" aria-label={`Allow ${k.name} again`}
                            onClick={() => act(() => api.keyAction(k.id, "allow"), `${k.name}'s shortcuts work again.`)}>Allow</button>
                        ) : (
                          <button class="small-btn" aria-label={`Restrict ${k.name}`}
                            onClick={() => act(() => api.keyAction(k.id, "restrict"), `${k.name}'s Siri and shortcuts are paused. The app isn't affected.`)}>Restrict</button>
                        )}
                        <button class="small-btn danger" aria-label={`Revoke ${k.name}`} onClick={() => setSheet({ kind: "revoke", key: k })}>Revoke</button>
                      </span>
                    </span>
                  </li>
                ))}
              </ul>
              <button class="add-row" onClick={() => setSheet({ kind: "addKey" })}>
                <Icon name="plus" size={20} width={2.4} />Add a device
              </button>
            </div>
          </section>

          <section class="section" aria-labelledby="people-h">
            <h2 class="section-h" id="people-h">People</h2>
            <div class="card">
              <ul class="rows">
                {people === null && <li class="row"><span class="sub">Loading…</span></li>}
                {listedPeople.map((p) => (
                  <li class={`row ${p.role === "admin" ? "t-teal" : "t-blue"}`} key={p.id}>
                    <span class="avatar" aria-hidden="true">{p.name.charAt(0).toUpperCase()}</span>
                    <span class="grow">
                      <span class="name">
                        {p.name}
                        {p.status === "restricted" && <span class="tag">Restricted</span>}
                      </span>
                      <span class="sub">{p.role === "admin" ? "Admin" : "Family"} · {p.you ? "this is you" : p.email}</span>
                      {(p.lan_keys ?? []).map((k) => (
                        <span class="sub" key={k.id} style={{ display: "flex", alignItems: "center", gap: "8px" }}>
                          Home access: {k.label}
                          <button class="small-btn danger" aria-label={`Remove home access for ${p.name}'s ${k.label}`}
                            onClick={() => setSheet({ kind: "lanOff", person: p, key: k })}>Remove</button>
                        </span>
                      ))}
                      {!p.you && (
                        <span class="btns">
                          {p.status === "restricted" ? (
                            <button class="small-btn allow" aria-label={`Allow ${p.name} again`}
                              onClick={() => act(() => api.personAction(p.id, "allow"), `${p.name} can use the app again.`)}>Allow</button>
                          ) : (
                            <button class="small-btn" aria-label={`Restrict ${p.name}`}
                              onClick={() => act(() => api.personAction(p.id, "restrict"), `${p.name}'s app access is paused. Their voice keys are separate.`)}>Restrict</button>
                          )}
                          <button class="small-btn danger" aria-label={`Remove ${p.name}`} onClick={() => setSheet({ kind: "remove", person: p })}>Remove</button>
                        </span>
                      )}
                    </span>
                  </li>
                ))}
              </ul>
              <button class="add-row" onClick={() => setSheet({ kind: "invite" })}>
                <Icon name="plus" size={20} width={2.4} />Add a person
              </button>
            </div>
          </section>
        </>
      )}

      <footer class="footer">
        <p style={{ margin: 0 }}>garaged · open source</p>
        <a href="https://github.com/SafwanS143/garaged" target="_blank" rel="noopener">View the code on GitHub</a>
      </footer>

      {sheet?.kind === "addKey" && (
        <AddKeySheet
          onClose={() => setSheet(null)}
          onCreated={(key) => {
            setSheet({ kind: "newKey", key });
            load();
          }}
        />
      )}
      {sheet?.kind === "newKey" && <NewKeySheet k={sheet.key} onClose={() => setSheet(null)} />}
      {sheet?.kind === "revoke" && (
        <Sheet title={`Revoke ${sheet.key.name}?`} onClose={() => setSheet(null)}>
          <span class="tile t-coral"><Icon name="warn" /></span>
          <h2>Revoke {sheet.key.name}?</h2>
          <p>
            Its shortcuts stop working right away, for good. To pause it for a while, use Restrict instead. If the phone
            is lost, also restrict or remove its owner under People.
          </p>
          <button class="btn danger" onClick={() => { const k = sheet.key; setSheet(null); act(() => api.keyAction(k.id, "revoke"), `${k.name} revoked.`); }}>
            Revoke key
          </button>
          <button class="btn quiet" onClick={() => setSheet(null)}>Cancel</button>
        </Sheet>
      )}
      {sheet?.kind === "invite" && (
        <InviteSheet
          onClose={() => setSheet(null)}
          onDone={(text) => {
            setSheet(null);
            setNote(text);
            load();
          }}
        />
      )}
      {sheet?.kind === "remove" && (
        <Sheet title={`Remove ${sheet.person.name}?`} onClose={() => setSheet(null)}>
          <span class="tile t-coral"><Icon name="userx" /></span>
          <h2>Remove {sheet.person.name}?</h2>
          <p>
            {sheet.person.name} is signed out on every phone and can't sign in again until you add them back. To pause
            access for a while, use Restrict instead.
          </p>
          <button class="btn danger" onClick={() => { const p = sheet.person; setSheet(null); act(() => api.personAction(p.id, "remove"), `${p.name} removed.`); }}>
            Remove access
          </button>
          <button class="btn quiet" onClick={() => setSheet(null)}>Cancel</button>
        </Sheet>
      )}
      {sheet?.kind === "lanOff" && (
        <Sheet title={`Remove home access?`} onClose={() => setSheet(null)}>
          <span class="tile t-coral"><Icon name="wifi" /></span>
          <h2>Remove home access for {sheet.person.name}'s {sheet.key.label}?</h2>
          <p>
            That phone can no longer use the garage over home Wi-Fi. The garage hears about it in seconds while it's
            online; during an internet outage it can't, so if a phone is lost then, unplug the garage Pi (the wall button
            and remotes keep working).
          </p>
          <button class="btn danger" onClick={() => {
            const { person, key } = sheet;
            setSheet(null);
            act(async () => {
              await api.adminRemoveLanKey(person.id, key.id);
              if (person.you) await syncMe(); // it may be this phone's
            }, `Home access removed from ${person.name}'s ${key.label}.`);
          }}>
            Remove home access
          </button>
          <button class="btn quiet" onClick={() => setSheet(null)}>Cancel</button>
        </Sheet>
      )}
      {pinSheet && (
        <PinSheet
          onClose={() => setPinSheet(false)}
          onSaved={() => { setPinSheet(false); setGooglePin(true); setError(""); setNote("PIN saved. Say \"Hey Google, open the garage\" and it will ask for it."); }}
        />
      )}
    </main>
  );
}

function PinSheet({ onClose, onSaved }: { onClose: () => void; onSaved: () => void }) {
  const [pin, setPin] = useState("");
  const [again, setAgain] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const problem = pinProblem(pin);
  async function save(e: Event) {
    e.preventDefault();
    if (problem) return setError(problem);
    if (pin !== again) return setError("The two PINs don't match.");
    setBusy(true);
    setError("");
    try {
      await api.setGooglePin(pin);
      onSaved();
    } catch (err) {
      setError(msg(err));
      setBusy(false);
    }
  }
  const digits = (v: string) => v.replace(/\D/g, "").slice(0, 8);
  return (
    <Sheet title="Google Home PIN" onClose={onClose}>
      <form onSubmit={save} style={{ display: "flex", flexDirection: "column", gap: "14px" }}>
        <h2>Google Home PIN</h2>
        <p style={{ marginTop: "-6px" }}>
          4 to 8 digits. Google asks for it before it opens the garage, and you say it out loud, so pick one that isn't your phone or bank PIN.
        </p>
        <div class="field">
          <label for="pin-1">PIN</label>
          <input id="pin-1" class="input" type="password" inputMode="numeric" autoComplete="off" value={pin} required
            onInput={(e) => setPin(digits((e.target as HTMLInputElement).value))} />
        </div>
        <div class="field">
          <label for="pin-2">Same PIN again</label>
          <input id="pin-2" class="input" type="password" inputMode="numeric" autoComplete="off" value={again} required
            onInput={(e) => setAgain(digits((e.target as HTMLInputElement).value))} />
        </div>
        {error && <p role="status" style={{ color: "var(--coral)" }}>{error}</p>}
        <button class="btn primary" type="submit" disabled={busy}>{busy ? "Saving…" : "Save PIN"}</button>
        <button class="btn quiet" type="button" onClick={onClose}>Cancel</button>
      </form>
    </Sheet>
  );
}

function AddKeySheet({ onClose, onCreated }: { onClose: () => void; onCreated: (k: Key) => void }) {
  const [name, setName] = useState("");
  const [scope, setScope] = useState<Key["scope"]>("operate");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function create(e: Event) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      onCreated(await api.createKey(name, scope));
    } catch (err) {
      setError(msg(err));
      setBusy(false);
    }
  }
  return (
    <Sheet title="Add a device" onClose={onClose}>
      <form onSubmit={create} style={{ display: "flex", flexDirection: "column", gap: "14px" }}>
        <h2>Add a device</h2>
        <p style={{ marginTop: "-6px" }}>Makes a key for one phone's Siri or Galaxy shortcut.</p>
        <div class="field">
          <label for="dev-name">Device name</label>
          <input id="dev-name" class="input" value={name} maxLength={40} placeholder="e.g. Dad's iPhone" required
            onInput={(e) => setName((e.target as HTMLInputElement).value)} />
        </div>
        <fieldset style={{ border: 0, margin: 0, padding: 0, minWidth: 0 }}>
          <legend class="legend" style={{ padding: 0, marginBottom: "8px" }}>What can it do?</legend>
          <div class="choices">
            <button type="button" class="choice" aria-pressed={scope === "operate"} onClick={() => setScope("operate")}>
              <strong>Open and close</strong><span>Everything the app can do</span>
            </button>
            <button type="button" class="choice" aria-pressed={scope === "close-only"} onClick={() => setScope("close-only")}>
              <strong>Close only</strong><span>Safer if Siri runs on a locked phone</span>
            </button>
          </div>
        </fieldset>
        {error && <p role="status" style={{ color: "var(--coral)" }}>{error}</p>}
        <button class="btn primary" type="submit" disabled={busy}>{busy ? "Creating…" : "Create key"}</button>
        <button class="btn quiet" type="button" onClick={onClose}>Cancel</button>
      </form>
    </Sheet>
  );
}

function NewKeySheet({ k, onClose }: { k: Key; onClose: () => void }) {
  const [copied, setCopied] = useState("");
  const copy = (what: string, text: string) => navigator.clipboard?.writeText(text).then(() => setCopied(what));
  // Shortcuts call the same address as the app (docs/voice.md).
  const base = `${location.origin}${config.apiUrl}`;
  return (
    <Sheet title={`Key for ${k.name}`} onClose={onClose}>
      <span class="tile t-teal"><Icon name="check" width={2.4} /></span>
      <h2>Key for {k.name}</h2>
      <p style={{ marginTop: "-6px" }}>
        Paste it into the shortcut now. It's shown only this once. If it gets lost, revoke it and add the device again.
      </p>
      <code class="secret">{k.secret}</code>
      <button class="btn primary" onClick={() => copy("key", k.secret ?? "")}>
        <Icon name="copy" size={20} width={2.2} />{copied === "key" ? "Copied" : "Copy key"}
      </button>
      <p>
        In the shortcut, send it as the header <strong>Authorization: Bearer</strong> and the key. Open and close
        POST {"{"}"intent": "open"{"}"} or "close" to the first address; "Is the garage open?" GETs the second.
      </p>
      <code class="secret">{base}/commands</code>
      <code class="secret">{base}/status</code>
      <button class="btn secondary" onClick={() => copy("url", `${base}/commands`)}>
        <Icon name="copy" size={20} width={2.2} />{copied === "url" ? "Copied" : "Copy the command address"}
      </button>
      <a class="btn quiet" href="https://github.com/SafwanS143/garaged/blob/main/docs/voice.md" target="_blank" rel="noopener">
        Step-by-step setup for iPhone and Galaxy
      </a>
      <button class="btn quiet" onClick={onClose}>Done</button>
    </Sheet>
  );
}

function InviteSheet({ onClose, onDone }: { onClose: () => void; onDone: (text: string) => void }) {
  const [name, setName] = useState("");
  const [email, setEmail] = useState("");
  const [admin, setAdmin] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function invite(e: Event) {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      const p = await api.invite(name, email, admin);
      onDone(`${p.name} is invited. They'll get an email with a temporary password.`);
    } catch (err) {
      setError(msg(err));
      setBusy(false);
    }
  }
  return (
    <Sheet title="Add a person" onClose={onClose}>
      <form onSubmit={invite} style={{ display: "flex", flexDirection: "column", gap: "14px" }}>
        <h2>Add a person</h2>
        <p style={{ marginTop: "-6px" }}>They'll get an email with a temporary password, then add a passkey on their phone.</p>
        <div class="field">
          <label for="p-name">Name</label>
          <input id="p-name" class="input" value={name} maxLength={40} placeholder="e.g. Mom" required
            onInput={(e) => setName((e.target as HTMLInputElement).value)} />
        </div>
        <div class="field">
          <label for="p-email">Email</label>
          <input id="p-email" class="input" type="email" autocomplete="off" value={email} required
            onInput={(e) => setEmail((e.target as HTMLInputElement).value)} />
        </div>
        <label class="check">
          <input type="checkbox" checked={admin} onChange={(e) => setAdmin((e.target as HTMLInputElement).checked)} />
          Admin (can manage keys and people)
        </label>
        {error && <p role="status" style={{ color: "var(--coral)" }}>{error}</p>}
        <button class="btn primary" type="submit" disabled={busy}>{busy ? "Sending invite…" : "Send invite"}</button>
        <button class="btn quiet" type="button" onClick={onClose}>Cancel</button>
      </form>
    </Sheet>
  );
}

function Stepper(p: {
  label: string;
  hint: string;
  value: number;
  downLabel: string;
  upLabel: string;
  canDown: boolean;
  canUp: boolean;
  onStep: (dir: 1 | -1) => void;
}) {
  return (
    <div class="row" style={{ alignItems: "center" }}>
      <span class="grow">
        <span class="name">{p.label}</span>
        <span class="sub">{p.hint}</span>
      </span>
      <span class="stepper">
        <button type="button" aria-label={p.downLabel} disabled={!p.canDown} onClick={() => p.onStep(-1)}>
          <Icon name="minus" size={18} width={2.4} />
        </button>
        <output aria-live="polite">{minutesLabel(p.value)}</output>
        <button type="button" aria-label={p.upLabel} disabled={!p.canUp} onClick={() => p.onStep(1)}>
          <Icon name="plus" size={18} width={2.4} />
        </button>
      </span>
    </div>
  );
}

function pushText(state: PushState | null, s: AlertSettings | null): string {
  switch (state) {
    case null:
      return "Checking…";
    case "on":
      return s ? alertSummary(s.open_alert_min, s.open_reminder_min) : "On for this phone.";
    case "off":
      return "A notification when the door is left open.";
    case "needs-install":
      return "Add this app to your Home Screen first (Share, then Add to Home Screen), and open it from there.";
    case "blocked":
      return isApple()
        ? "Notifications are off for this app. Turn them on in the iPhone's Settings > Notifications > Garage."
        : "Notifications are blocked for this site. Allow them in the browser's site settings.";
    case "unsupported":
      return "This browser can't show notifications.";
  }
}

function pushMsg(e: unknown): string {
  if (e instanceof PushSetupError || e instanceof ApiError) return e.message;
  return "Couldn't turn on notifications here. Try again in a moment.";
}

function passkeyText(n: number | null): string {
  if (n === null) return "Sign out and back in to see your passkeys here.";
  if (n === 0) return "Sign in with Face ID or your fingerprint instead of a password.";
  return n === 1
    ? "You sign in with Face ID or your fingerprint. Add another for a phone that doesn't share your passwords."
    : `${n} passkeys. You sign in with Face ID or your fingerprint.`;
}

function msg(e: unknown): string {
  return e instanceof ApiError ? e.message : "Something went wrong. Try again.";
}
