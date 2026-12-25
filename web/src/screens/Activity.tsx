import { useEffect, useState } from "preact/hooks";
import { api, ApiError, type Me } from "../api";
import { DoorGlyph } from "../components/Door";
import { Icon, type IconKey } from "../components/Icon";
import { Sheet } from "../components/Sheet";
import { SkeletonRows } from "../components/Skeleton";
import { activityItems, catFromHash, clockTime, dayLabel, openAfter, type ActivityItem } from "../logic";

/** What a row is about: the door itself, drawn, or an icon for the rest. */
export function RowMark({ icon }: { icon: ActivityItem["icon"] }) {
  const open = { closed: 0, partial: 0.5, open: 1 }[icon as string] as 0 | 0.5 | 1 | undefined;
  return <span class="mark">{open === undefined ? <Icon name={icon as IconKey} size={18} /> : <DoorGlyph open={open} />}</span>;
}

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
  // The line between two rows is amber while the door stood open.
  const open = openAfter(items ?? []);
  const days: { day: string; items: { it: ActivityItem; above: boolean; below: boolean }[] }[] = [];
  (items ?? []).forEach((it, i) => {
    const day = dayLabel(it.at, now);
    if (days[days.length - 1]?.day !== day) days.push({ day, items: [] });
    days[days.length - 1].items.push({ it, above: open[i]!, below: open[i + 1] ?? false });
  });

  return (
    <main>
      <h1 class="page-title">Activity</h1>
      <p class="page-lead">Everything the door did, and who did it.</p>
      {error && <p class="page-lead error" role="status">{error}</p>}
      {items === null && !error && <div class="days"><SkeletonRows rows={6} icon /></div>}
      {items && items.length === 0 && (
        <div class="nothing">
          <DoorGlyph open={0} />
          <p>Nothing yet. Moves show up here as they happen.</p>
        </div>
      )}
      {days.map((d) => (
        <section key={d.day} class="days">
          <h2 class="day">{d.day}</h2>
          <ul class="line">
            {d.items.map(({ it, above, below }) => (
              <li class={`row t-${it.tone}${above ? " open-above" : ""}${below ? " open-below" : ""}`} key={it.at + it.title}>
                <RowMark icon={it.icon} />
                <span class="grow">
                  <span class="name">{it.title}</span>
                  <span class="sub">{it.who}</span>
                </span>
                {it.photo && (
                  <button class="small-btn" aria-label={`Photo of the cat at ${clockTime(it.at)}`}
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
      <div class="camera">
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
