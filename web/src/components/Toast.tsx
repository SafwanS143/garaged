import { useEffect } from "preact/hooks";
import { Icon } from "./Icon";

const NOTE_MS = 7000;

/** What a tap in Settings did, above the tab bar: the page is long, and the
 * button is often far from its top. Good news leaves by itself; a problem
 * stays until it's dismissed or the next tap. */
export function Toast({ error, note, onClear }: { error: string; note: string; onClear: () => void }) {
  useEffect(() => {
    if (error || !note) return;
    const t = setTimeout(onClear, NOTE_MS);
    return () => clearTimeout(t);
  }, [error, note]);
  const text = error || note;
  return (
    <div class="toasts" role="status">
      {text && (
        <p class={`toast ${error ? "t-coral" : "t-teal"}`} key={text}>
          <Icon name={error ? "warn" : "check"} size={18} width={2.4} />
          <span>{text}</span>
          <button type="button" aria-label="Dismiss" onClick={onClear}><Icon name="x" size={16} width={2.4} /></button>
        </p>
      )}
    </div>
  );
}
