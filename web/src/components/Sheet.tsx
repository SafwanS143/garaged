import type { ComponentChildren } from "preact";
import { useEffect, useRef } from "preact/hooks";

/** A bottom sheet: modal, closes on the scrim, Escape or the caller's Cancel.
 * Focus moves into it and back out when it closes. */
export function Sheet({ title, onClose, children }: { title: string; onClose: () => void; children: ComponentChildren }) {
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const before = document.activeElement as HTMLElement | null;
    ref.current?.querySelector<HTMLElement>("input, button:not(.close-only)")?.focus();
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("keydown", onKey);
      before?.focus?.();
    };
  }, []);
  return (
    <>
      <div class="scrim" onClick={onClose} aria-hidden="true" />
      <div class="sheet" role="dialog" aria-modal="true" aria-label={title} ref={ref}>
        <span class="handle" aria-hidden="true" />
        {children}
      </div>
    </>
  );
}
