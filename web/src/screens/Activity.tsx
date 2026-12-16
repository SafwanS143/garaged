import { useEffect, useState } from "preact/hooks";
import { api, ApiError, type Me } from "../api";
import { Icon, type IconKey } from "../components/Icon";
import { activityItems, clockTime, dayLabel, type ActivityItem } from "../logic";

export function Activity({ me }: { me: Me }) {
  const [items, setItems] = useState<ActivityItem[] | null>(null);
  const [error, setError] = useState("");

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
                <span class="time">{clockTime(it.at)}</span>
              </li>
            ))}
          </ul>
        </section>
      ))}
    </main>
  );
}
