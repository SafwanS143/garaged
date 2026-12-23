import { useState } from "preact/hooks";
import { api, type BaselineMode } from "../api";
import { cyclesText, nearestDot, pointText, travelDots, travelRange, travelText, type Travel, type TravelDir } from "../travel";
import { Icon } from "./Icon";
import { Sheet } from "./Sheet";

const W = 320, H = 72;

/** One dot per run over the last 90 days, the baseline as a line. Slide a
 * finger (or the mouse, or the arrow keys) along it to read a run. */
function RunsChart({ name, d, now }: { name: string; d: TravelDir; now: number }) {
  const [at, setAt] = useState<number | null>(null); // index into dots
  const dots = travelDots(d, now, W, H);
  if (!dots.length) return null;
  const { lo, hi, mid } = travelRange(d);
  const y = (v: number) => H - 5 - ((v - lo) / (hi - lo)) * (H - 10);
  const since = new Date(dots[0]!.p.at * 1000).toLocaleDateString("en-CA", { month: "short", day: "numeric" });
  const picked = at === null ? undefined : dots[at];
  const move = (e: PointerEvent) => {
    const box = (e.currentTarget as SVGElement).getBoundingClientRect();
    const near = nearestDot(dots, ((e.clientX - box.left) / box.width) * W);
    if (near) setAt(dots.indexOf(near));
  };
  const key = (e: KeyboardEvent) => {
    const step = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
    if (!step) return;
    e.preventDefault();
    setAt(Math.min(dots.length - 1, Math.max(0, (at ?? dots.length) + step)));
  };
  return (
    <div class="runs">
      <svg
        viewBox={`0 0 ${W} ${H}`}
        role="img"
        tabIndex={0}
        aria-label={`${name}: ${dots.length} runs, latest ${pointText(dots[dots.length - 1]!.p)}`}
        onPointerDown={move}
        onPointerMove={move}
        onPointerLeave={() => setAt(null)}
        onKeyDown={key}
        onBlur={() => setAt(null)}
      >
        <line class="mid" x1="0" x2={W} y1={y(mid)} y2={y(mid)} />
        {d.alert_s !== undefined && <line class="limit" x1="0" x2={W} y1={y(mid + d.alert_s)} y2={y(mid + d.alert_s)} />}
        {picked && <line class="cursor" x1={picked.x} x2={picked.x} y1="0" y2={H} />}
        {dots.map((p) => <circle key={p.p.at} class={p === picked ? "on" : ""} cx={p.x} cy={p.y} r={p === picked ? 4.5 : 3} />)}
      </svg>
      <p class="runs-read" aria-live="polite">
        {picked ? pointText(picked.p) : `Each dot is a run since ${since}. ${d.baseline ? "Lines: normal, and the alert level." : "Line: the middle so far."} Higher is slower.`}
      </p>
    </div>
  );
}

export function TravelCard({ travel, now, onChange, onNote, onError }: {
  travel: Travel;
  now: number;
  onChange: (t: Travel) => void;
  onNote: (text: string) => void;
  onError: (e: unknown) => void;
}) {
  const [open, setOpen] = useState(false);
  const refit = (mode: BaselineMode, done: string) => {
    setOpen(false);
    api.refitTravel(mode).then((t) => { onChange(t); onNote(done); }, onError);
  };
  return (
    <div class="card" style={{ marginTop: "12px" }}>
      <ul class="rows">
        {([["Opening", travel.up], ["Closing", travel.down]] as const).map(([name, d]) => {
          const { text, tone } = travelText(d);
          return (
            <li class={`row t-${tone}`} key={name}>
              <span class="grow">
                <span class="name">{name}</span>
                <span class="sub" style={tone === "amber" || tone === "coral" ? { color: "var(--tone)" } : undefined}>{text}</span>
                {d.slow_7d > 0 && <span class="sub">{d.slow_7d} very slow run{d.slow_7d === 1 ? "" : "s"} this week</span>}
                <RunsChart name={name} d={d} now={now} />
              </span>
            </li>
          );
        })}
        <li class="row">
          <span class="grow">
            <span class="name">Open and close cycles</span>
            <span class="sub">{cyclesText(travel)}</span>
          </span>
        </li>
        {travel.timeouts_7d > 0 && (
          <li class="row">
            <span class="grow">
              <span class="name">Stopped part-way, 7 days</span>
              <span class="sub">{travel.timeouts_7d}. Usually the wall button; if nobody did it, check the door's sensors.</span>
            </span>
          </li>
        )}
      </ul>
      {(travel.up.baseline || travel.down.baseline) && (
        <button class="add-row" onClick={() => setOpen(true)}><Icon name="refresh" size={20} />Update what's normal</button>
      )}
      {open && (
        <Sheet title="Update what's normal" onClose={() => setOpen(false)}>
          <span class="tile t-blue"><Icon name="refresh" /></span>
          <h2>Update what's normal</h2>
          <p>
            Use every run so far after a change of season, so it knows more temperatures. Start over after the door was
            serviced: alerts pause until it has seen {travel.up.needed} runs each way.
          </p>
          <button class="btn primary" onClick={() => refit("all", "Updated from every run so far.")}>Use every run so far</button>
          <button class="btn secondary" onClick={() => refit("fresh", "Started over. Learning what's normal from now.")}>Start over after a service</button>
          <button class="btn quiet" onClick={() => setOpen(false)}>Cancel</button>
        </Sheet>
      )}
    </div>
  );
}
