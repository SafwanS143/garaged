import { useEffect, useState } from "preact/hooks";
import { addPasskey, signOut } from "../auth";
import { api, ApiError, type Key, type Me, type Person } from "../api";
import { Icon } from "../components/Icon";
import { Sheet } from "../components/Sheet";

type SheetState =
  | { kind: "addKey" }
  | { kind: "newKey"; key: Key }
  | { kind: "revoke"; key: Key }
  | { kind: "invite" }
  | { kind: "remove"; person: Person }
  | null;

const scopeName = { operate: "Open and close", "close-only": "Close only" };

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

export function Settings({ me }: { me: Me }) {
  const [keys, setKeys] = useState<Key[] | null>(null);
  const [people, setPeople] = useState<Person[] | null>(null);
  const [sheet, setSheet] = useState<SheetState>(null);
  const [error, setError] = useState("");
  const [note, setNote] = useState("");

  const load = () => {
    if (!me.admin) return;
    api.keys().then((r) => setKeys(r.keys)).catch((e) => setError(msg(e)));
    api.people().then((r) => setPeople(r.people)).catch((e) => setError(msg(e)));
  };
  useEffect(load, []);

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
        </div>
      </section>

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

          <section class="section" aria-labelledby="keys-h" style={{ marginTop: "16px" }}>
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
    </main>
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
  const [copied, setCopied] = useState(false);
  return (
    <Sheet title={`Key for ${k.name}`} onClose={onClose}>
      <span class="tile t-teal"><Icon name="check" width={2.4} /></span>
      <h2>Key for {k.name}</h2>
      <p style={{ marginTop: "-6px" }}>
        Paste it into the shortcut now. It's shown only this once. If it gets lost, revoke it and add the device again.
      </p>
      <code class="secret">{k.secret}</code>
      <button class="btn primary" onClick={() => navigator.clipboard?.writeText(k.secret ?? "").then(() => setCopied(true))}>
        <Icon name="copy" size={20} width={2.2} />{copied ? "Copied" : "Copy key"}
      </button>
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
