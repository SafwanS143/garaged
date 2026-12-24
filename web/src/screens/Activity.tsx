import { useEffect, useState } from "preact/hooks";
import { api, ApiError, type Me } from "../api";
import { Icon, type IconKey } from "../components/Icon";
import { Sheet } from "../components/Sheet";
import { activityItems, catFromHash, clockTime, dayLabel, type ActivityItem } from "../logic";

export function Activity({ me }: { me: Me }) {
  const [items, setItems] = useState<ActivityItem[] | null>(null);
  const [error, setError] = useState("");
  // The cat whose photo is open: from a tap here, or from a notification.
  const [cat, setCat] = useState(() => catFromHash(location.hash));
  useEffect(() => {
    const onHash = () => setCat(catFromHash(location.hash));
    addEventListener("hashchange", onHash);
    return () => removeEventListener("hashchange", onHash);
  }, []);
  const closeCat = () => {
    history.replaceState(null, "", "#/activity"); // so a reload doesn't open it again
    setCat(null);
  };

  useEffect(() => {
    const load = () =>
      api
        .events()
        .then((r) => {
          setItems(activityItems(r.events, me.name));
          setError("");
        })
        .catch((e) => setError(e instanceof ApiError ? e.message : "Couldn't load the activity."));
    load();
    const onVisible = () => !document.hidden && load();
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, []);

  const now = Date.now() / 1000;
  const days: { day: string; items: ActivityItem[] }[] = [];
  for (const it of items ?? []) {
    const day = dayLabel(it.at, now);
    if (days[days.length - 1]?.day !== day) days.push({ day, items: [] });
    days[days.length - 1].items.push(it);
  }

  return (
    <main>
      <h1 class="page-title">Activity</h1>
      <p class="page-lead">Everything the door did, and who did it.</p>
      {error && <p class="page-lead" role="status" style={{ color: "var(--coral)" }}>{error}</p>}
      {items && items.length === 0 && <p class="page-lead">Nothing yet. Moves show up here as they happen.</p>}
      {days.map((d) => (
        <section key={d.day} style={{ padding: "0 20px" }}>
          <h2 class="day">{d.day}</h2>
          <ul class="rows">
            {d.items.map((it) => (
              <li class={`row t-${it.tone}`} key={it.at + it.title} style={{ padding: "12px 0", borderTop: "1px solid var(--surface-2)" }}>
                <span class="tile"><Icon name={it.icon as IconKey} size={20} /></span>
                <span class="grow">
                  <span class="name">{it.title}</span>
                  <span class="sub">{it.who}</span>
                </span>
                {it.photo && (
                  <button class="small-btn" style={{ alignSelf: "center" }} aria-label={`Photo of the cat at ${clockTime(it.at)}`}
                    onClick={() => setCat(it.photo!)}>Photo</button>
                )}
                <span class="time">{clockTime(it.at)}</span>
              </li>
            ))}
          </ul>
        </section>
      ))}
      {cat && <CatSheet key={cat} id={cat} onClose={closeCat} />}
    </main>
  );
}

/** One cat's photo. The link lasts a minute, so it's asked for on opening. */
function CatSheet({ id, onClose }: { id: string; onClose: () => void }) {
  const [url, setUrl] = useState("");
  const [error, setError] = useState("");
  const at = Number(id.slice(2)) / 1000;
  const when = `${dayLabel(at, Date.now() / 1000)}, ${clockTime(at)}`;
  useEffect(() => {
    api
      .catPhoto(id)
      .then((r) => setUrl(r.url))
      .catch((e) => setError(e instanceof ApiError ? e.message : "Couldn't load the photo."));
  }, []);
  return (
    <Sheet title="Cat in the garage" onClose={onClose}>
      <h2>Cat in the garage</h2>
      <p>{when}</p>
      <div class="camera" style={{ margin: 0 }}>
        {url && !error ? (
          <img src={url} alt={`The garage at ${clockTime(at)}, with the cat marked`} onError={() => setError("The photo isn't there any more.")} />
        ) : (
          <p class="empty" role="status">{error || "Loading the photo…"}</p>
        )}
      </div>
      <a class="btn primary" href="#/">See the camera now</a>
      <button class="btn quiet" onClick={onClose}>Close</button>
    </Sheet>
  );
}
