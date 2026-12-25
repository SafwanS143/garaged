import type { ComponentChildren } from "preact";
import { useLayoutEffect, useRef } from "preact/hooks";

const CURVE = "cubic-bezier(0.32, 0.72, 0, 1)"; // the iOS sheet's
const calm = () => matchMedia("(prefers-reduced-motion: reduce)").matches;
/** What a drag never starts on. */
const CONTROLS = "button, a, input, label, code";

let open = 0; // sheets on screen: the page behind doesn't scroll while there are any
let leaving: HTMLElement | null = null;

/** The sheet itself is gone as soon as its owner says so: what slides away is
 * a picture of it, that can't be tapped, focused or read out. */
function slideAway(sheet: HTMLElement, scrim: HTMLElement, speed: number) {
  leaving?.remove();
  const y = new DOMMatrixReadOnly(getComputedStyle(sheet).transform).m42;
  const ghost = document.createElement("div");
  ghost.className = "leaving";
  ghost.inert = true;
  ghost.setAttribute("aria-hidden", "true");
  const [s, c] = [scrim.cloneNode() as HTMLElement, sheet.cloneNode(true) as HTMLElement];
  c.removeAttribute("role");
  c.querySelectorAll("[id]").forEach((e) => e.removeAttribute("id"));
  const typed = sheet.querySelectorAll("input");
  c.querySelectorAll("input").forEach((e, i) => {
    const v = typed[i]!.value;
    e.value = e.type === "password" ? "0".repeat(v.length) : v; // a PIN isn't copied
  });
  ghost.append(s, c);
  document.body.append(ghost);
  c.scrollTop = sheet.scrollTop;
  const left = Math.max(0, sheet.offsetHeight - y);
  const ms = calm() ? 120 : Math.min(260, Math.max(120, speed > 0 ? left / speed : 260));
  const timing = { duration: ms, easing: CURVE, fill: "forwards" } as const;
  c.animate(calm() ? { opacity: 0 } : { transform: [`translateY(${y}px)`, "translateY(100%)"] }, timing);
  s.animate({ opacity: 0 }, timing);
  leaving = ghost;
  setTimeout(() => {
    ghost.remove();
    if (leaving === ghost) leaving = null;
  }, ms);
}

/** A bottom sheet: modal, closes on the scrim, a drag down, Escape or the
 * caller's Cancel. Focus moves into it, stays there, and goes back out when it
 * closes. */
export function Sheet({ title, onClose, children }: { title: string; onClose: () => void; children: ComponentChildren }) {
  const ref = useRef<HTMLDivElement>(null);
  const scrimRef = useRef<HTMLDivElement>(null);
  const close = useRef(onClose);
  close.current = onClose;
  const drag = useRef<{ id: number; from: number; y: number; at: number; speed: number } | null>(null);
  const flung = useRef(0); // px/ms, when a drag closed it

  useLayoutEffect(() => {
    const sheet = ref.current!, scrim = scrimRef.current!;
    const before = document.activeElement as HTMLElement | null;
    if (++open === 1) document.documentElement.classList.add("locked");
    // One sheet taking over from another keeps the page dimmed.
    if (leaving) leaving.firstElementChild?.remove();
    else scrim.animate({ opacity: [0, 1] }, { duration: 240, easing: "ease-out" });
    sheet.animate(calm() ? { opacity: [0, 1] } : { transform: ["translateY(100%)", "none"] }, { duration: calm() ? 120 : 420, easing: CURVE });
    sheet.querySelector<HTMLElement>("input, button:not(.close-only)")?.focus({ preventScroll: true });

    // A sheet that fits has nothing to scroll, so a finger anywhere on it can
    // drag it. Otherwise the browser takes the touch for scrolling.
    const fit = new ResizeObserver(() => {
      sheet.style.touchAction = sheet.scrollHeight > sheet.clientHeight + 1 ? "" : "none";
    });
    [sheet, ...sheet.children].forEach((e) => fit.observe(e));

    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") return close.current();
      if (e.key !== "Tab") return;
      const stops = [...sheet.querySelectorAll<HTMLElement>("button:not(:disabled), a[href], input")];
      const [first, last] = [stops[0], stops[stops.length - 1]];
      const at = document.activeElement;
      if (!first || !last) return;
      if (!sheet.contains(at)) e.preventDefault(), first.focus();
      else if (e.shiftKey && at === first) e.preventDefault(), last.focus();
      else if (!e.shiftKey && at === last) e.preventDefault(), first.focus();
    };
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("keydown", onKey);
      fit.disconnect();
      if (--open === 0) document.documentElement.classList.remove("locked");
      slideAway(sheet, scrim, flung.current);
      before?.focus?.({ preventScroll: true });
    };
  }, []);

  function down(e: PointerEvent) {
    const sheet = ref.current!;
    const on = e.target as Element;
    if (drag.current || e.button !== 0 || on.closest(CONTROLS)) return;
    // One that's too tall for the screen scrolls; its top still drags.
    if (sheet.scrollHeight > sheet.clientHeight + 1 && !on.closest(".grab")) return;
    const y = new DOMMatrixReadOnly(getComputedStyle(sheet).transform).m42; // caught mid-way
    sheet.getAnimations().forEach((a) => a.cancel());
    drag.current = { id: e.pointerId, from: e.clientY - y, y, at: e.timeStamp, speed: 0 };
    place(y);
    sheet.setPointerCapture(e.pointerId);
  }
  function place(y: number) {
    const sheet = ref.current!;
    sheet.style.transform = `translateY(${y}px)`;
    scrimRef.current!.style.opacity = String(1 - Math.max(0, y) / sheet.offsetHeight);
  }
  function move(e: PointerEvent) {
    const d = drag.current;
    if (d?.id !== e.pointerId) return;
    const raw = e.clientY - d.from;
    const y = raw > 0 ? raw : -14 * (1 - Math.exp(raw / 90)); // up: it gives a little, then holds
    const dt = e.timeStamp - d.at;
    if (dt > 0) Object.assign(d, { speed: 0.6 * ((y - d.y) / dt) + 0.4 * d.speed, at: e.timeStamp });
    d.y = y;
    place(y);
  }
  function up(e: PointerEvent) {
    const d = drag.current;
    if (d?.id !== e.pointerId) return;
    drag.current = null;
    const sheet = ref.current!, scrim = scrimRef.current!;
    const speed = e.timeStamp - d.at > 100 ? 0 : d.speed; // held still before letting go
    if (e.type === "pointerup" && (d.y > sheet.offsetHeight * 0.4 || (speed > 0.25 && d.y > 16))) {
      flung.current = speed;
      return close.current();
    }
    const back = { duration: calm() ? 0 : 320, easing: CURVE };
    sheet.animate({ transform: [sheet.style.transform, "none"] }, back);
    scrim.animate({ opacity: [scrim.style.opacity, 1] }, back);
    sheet.style.transform = scrim.style.opacity = "";
  }

  return (
    <>
      <div class="scrim" onClick={onClose} aria-hidden="true" ref={scrimRef} />
      <div class="sheet" role="dialog" aria-modal="true" aria-label={title} ref={ref}
        onPointerDown={down} onPointerMove={move} onPointerUp={up} onPointerCancel={up}>
        <span class="grab" aria-hidden="true" />
        {children}
      </div>
    </>
  );
}
