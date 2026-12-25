/** On or off. The thumb slides, and squashes a little under a finger. */
export function Switch({ on, label, disabled, onToggle }: { on: boolean; label: string; disabled?: boolean; onToggle: () => void }) {
  return (
    <button type="button" class="switch" role="switch" aria-checked={on} aria-label={label} disabled={disabled} onClick={onToggle}>
      <span class="track"><span class="thumb" /></span>
    </button>
  );
}
