// The garage door, drawn: four panels that roll up behind the header, with the
// garage's light behind them. It stands in for a status icon, so it only ever
// shows what the app knows (logic.ts drawDoor).

import { useId, useRef } from "preact/hooks";
import { drawDoor, type DoorState, type Drawn } from "../logic";
import { Icon } from "./Icon";

const H = 68; // the opening's height
const PANEL = H / 4;
const LIFT = H - 4; // fully open, the bottom edge still shows, like the real one

export function Door({ state, since = 0, moving = false, dim = false, width = 112 }: {
  state: DoorState;
  /** seconds since the state began */
  since?: number;
  moving?: boolean;
  /** not live: offline, or from before an outage */
  dim?: boolean;
  width?: number;
}) {
  const id = useId();
  const drawn = useRef<Drawn | null>(null);
  // A move cut short by the garage going offline: somewhere in between.
  const shown = !moving && (state === "OPENING" || state === "CLOSING") ? "PARTIAL" : state;
  drawn.current = drawDoor(drawn.current, shown, since);
  const { open } = drawn.current;
  const badge = state === "FAULT" ? "warn" : state === "UNKNOWN" ? "question" : null;
  return (
    <span class={`door-art${moving ? " moving" : ""}${dim || badge ? " dim" : ""}`} style={{ width: `${width}px` }} aria-hidden="true">
      <svg viewBox="0 0 112 92">
        <defs>
          <linearGradient id={`${id}l`} x1="0" y1="0" x2="0" y2="1">
            <stop offset="0" stop-color="#ffe6b5" />
            <stop offset="0.6" stop-color="#fbc86d" />
            <stop offset="1" stop-color="#e9a748" />
          </linearGradient>
          <linearGradient id={`${id}f`} x1="0" y1="0" x2="0" y2="1">
            <stop offset="0" stop-color="#fbbf24" stop-opacity="0.55" />
            <stop offset="1" stop-color="#fbbf24" stop-opacity="0" />
          </linearGradient>
          <linearGradient id={`${id}p`} x1="0" y1="0" x2="0" y2="1">
            <stop offset="0" stop-color="#4d5c71" />
            <stop offset="1" stop-color="#3a4759" />
          </linearGradient>
          <clipPath id={`${id}c`}><rect x="13" y="12" width="86" height={H} /></clipPath>
        </defs>
        <path class="spill" d="M13 80h86l11 12H2z" fill={`url(#${id}f)`} style={{ opacity: open }} />
        <path d="M5 80V9a5 5 0 0 1 5-5h92a5 5 0 0 1 5 5v71z" fill="#1b2430" />
        <path d="M5.5 80V9A4.5 4.5 0 0 1 10 4.5h92a4.5 4.5 0 0 1 4.5 4.5v71" fill="none" stroke="#34425a" />
        <g clip-path={`url(#${id}c)`}>
          {/* a room: side walls, back wall, floor, and the opener's bulb */}
          <rect x="13" y="12" width="86" height={H} fill="#dc9a3c" />
          <path d="M29 12h54v50H29z" fill={`url(#${id}l)`} />
          <path d="M13 80l16-18h54l16 18z" fill="#8a561b" />
          <path d="M34 80l7-18h30l7 18z" fill="#a86b24" />
          <circle cx="56" cy="24" r="2.2" fill="#fff6e0" />
          <g class="panels" style={{ transform: `translateY(${-LIFT * open}px)` }}>
            {[0, 1, 2, 3].map((i) => (
              <g key={i} transform={`translate(13 ${12 + i * PANEL})`}>
                <rect width="86" height={PANEL} fill={`url(#${id}p)`} />
                <path d="M0 .5h86" stroke="#6d7e96" />
                <path d={`M0 ${PANEL - 0.5}h86`} stroke="#1d2632" />
                {[0, 1, 2, 3].map((k) => (
                  <g key={k} transform={`translate(${5 + k * 20} 4.5)`}>
                    <rect width="16" height="7" rx="1" fill="#334052" />
                    <path d="M.5 6.5h15" stroke="#5a6a81" />
                  </g>
                ))}
              </g>
            ))}
            <path d={`M13 ${12 + H}h86v3H13z`} fill="#05080b" opacity="0.45" />
          </g>
          <path d="M13 12h86v3H13z" fill="#05080b" opacity="0.4" />
        </g>
        <path d="M2 80.5h108" stroke="#34425a" stroke-linecap="round" />
      </svg>
      {badge && <span class="badge"><Icon name={badge} size={20} width={2.2} /></span>}
    </span>
  );
}

/** The same door at icon size, for lists: closed, part-way or open. */
export function DoorGlyph({ open }: { open: 0 | 0.5 | 1 }) {
  const edge = open === 0 ? 20 : open === 1 ? 7.5 : 12.5; // where the bottom of the door is
  return (
    <svg class="glyph" width="26" height="26" viewBox="0 0 24 24" aria-hidden="true">
      <path d="M2.5 20V5.5a2 2 0 0 1 2-2h15a2 2 0 0 1 2 2V20z" fill="#202b39" />
      <path d="M5 6h14v14H5z" fill={open ? "#fbbf24" : "#4a596e"} />
      <path d={`M5 6h14v${edge - 6}H5z`} fill="#4a596e" />
      <path d={[9.5, 13, 16.5].filter((y) => y < edge).map((y) => `M5 ${y}h14`).join("")} stroke="#202b39" />
      <path d="M2.5 20V5.5a2 2 0 0 1 2-2h15a2 2 0 0 1 2 2V20M1.5 20.5h21" fill="none" stroke="#5b6b82" stroke-linecap="round" />
    </svg>
  );
}
