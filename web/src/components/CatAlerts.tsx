// Your own cat alerts (docs/vision.md): on or off, your hours, and how often.
// Everyone has their own; the garage looks during anyone's hours.

import { useEffect, useRef, useState } from "preact/hooks";
import { api, ApiError, type CatAlerts, type CatAlertsChange } from "../api";
import { changeHours, stepCooldown } from "../logic";
import { Stepper } from "./Stepper";

export function CatAlertsSection({ saved, phoneOn, onSaved }: {
  saved: CatAlerts;
  /** notifications on this phone; null: not known yet */
  phoneOn: boolean | null;
  /** refreshes the app's copy, so it's right when Settings opens again */
  onSaved: () => Promise<unknown>;
}) {
  const [cats, setCats] = useState(saved);
  const [note, setNote] = useState("");
  const [failed, setFailed] = useState(false);
  const pending = useRef<CatAlertsChange>({});
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const stored = useRef(saved); // what the server last said

  // Leaving the page saves a change that's still waiting.
  useEffect(() => () => {
    clearTimeout(timer.current);
    void flush();
  }, []);

  // Taps show at once and save together, 0.7 s after the last one.
  function change(c: CatAlertsChange) {
    setCats((s) => ({ ...s, ...c }));
    pending.current = { ...pending.current, ...c };
    setNote("");
    setFailed(false);
    clearTimeout(timer.current);
    timer.current = setTimeout(() => void flush(), 700);
  }

  async function flush() {
    const c = pending.current;
    if (Object.keys(c).length === 0) return;
    pending.current = {};
    setNote("Saving…");
    try {
      stored.current = await api.saveCats(c);
      if (Object.keys(pending.current).length === 0) setCats(stored.current); // newer taps win
      setNote(stored.current.sent_to_garage === false ? "Saved, but the garage couldn't be told yet. It will be within a day." : "Saved.");
      void onSaved();
    } catch (e) {
      setCats({ ...stored.current, ...pending.current });
      setFailed(true);
      setNote(e instanceof ApiError ? e.message : "Couldn't save. Check your connection and try again.");
    }
  }

  return (
    <section class="section" aria-labelledby="cats-h">
      <h2 class="section-h" id="cats-h">Cat alerts</h2>
      <p class="section-p">
        Get a photo when the garage camera sees a cat, during the hours you pick. Just for you: everyone chooses their
        own. It sees about a third of the floor, so a cat along the walls or under a car can be missed.
      </p>
      <div class="card">
        <div class="row" style={{ alignItems: "center" }}>
          <span class="grow">
            <span class="name">Tell me about cats</span>
            <span class="sub" style={cats.on && phoneOn === false ? { color: "var(--amber)" } : undefined}>
              {!cats.on ? "Off." : phoneOn === false
                ? "Notifications are off on this phone. Turn on Door alerts above to get them here."
                : "On all your phones with door alerts on."}
            </span>
          </span>
          <button type="button" class="switch" role="switch" aria-checked={cats.on} aria-label="Tell me about cats"
            onClick={() => change({ on: !cats.on })}>
            <span class="track"><span class="thumb" /></span>
          </button>
        </div>
        {cats.on && (
          <>
            <div class="row" style={{ flexWrap: "wrap" }}>
              <span class="grow" style={{ flexBasis: "100%" }}>
                <span class="name">Between</span>
                <span class="sub">Any hours, past midnight too.</span>
              </span>
              <span class="times">
                {(["from", "to"] as const).map((end, i) => (
                  <input key={end} class="input" type="time" required aria-label={end === "from" ? "Start looking at" : "Stop looking at"}
                    value={cats.hours.split("-")[i]}
                    onChange={(e) => {
                      const next = changeHours(cats.hours, end, e.currentTarget.value);
                      if (next) change({ hours: next });
                      else {
                        e.currentTarget.value = cats.hours.split("-")[i];
                        setFailed(false);
                        setNote("Pick two different times.");
                      }
                    }} />
                ))}
              </span>
            </div>
            <Stepper
              label="At most one every"
              hint="A cat that comes and goes is one alert."
              value={cats.cooldown_min}
              downLabel="Cat alerts more often"
              upLabel="Cat alerts less often"
              onStep={(dir) => change({ cooldown_min: stepCooldown(cats.cooldown_min, dir, cats.limits.cooldown_min) })}
              canDown={cats.cooldown_min > cats.limits.cooldown_min.min}
              canUp={cats.cooldown_min < cats.limits.cooldown_min.max}
            />
          </>
        )}
      </div>
      <p class="section-p" role="status" style={{ marginTop: "8px", minHeight: "19px", color: failed ? "var(--coral)" : undefined }}>{note}</p>
    </section>
  );
}
