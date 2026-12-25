/** Rows still on their way, about the size they'll be. */
export function SkeletonRows({ rows = 2, icon = false }: { rows?: number; icon?: boolean }) {
  return (
    <div role="status">
      <span class="visually-hidden">Loading…</span>
      {Array.from({ length: rows }, (_, i) => (
        <div class="row skeleton" key={i} aria-hidden="true">
          {icon && <span class="bone round" />}
          <span class="grow"><span class="bone" /><span class="bone short" /></span>
        </div>
      ))}
    </div>
  );
}
