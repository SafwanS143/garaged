// Stroke icons (24 px grid), drawn for the design. Decorative unless labelled.

const paths = {
  closed: "M3 21V10l9-6 9 6v11M7 21v-8h10v8M7 17h10",
  open: "M3 21V10l9-6 9 6v11M7 21v-8M17 21v-8M7 13h10v2H7z",
  partial: "M3 21V10l9-6 9 6v11M7 21v-8M17 21v-8M7 13h10v4H7z",
  up: "M12 19V5M5 12l7-7 7 7",
  down: "M12 5v14M19 12l-7 7-7-7",
  stop: "M7 7h10v10H7z",
  power: "M12 3v8M17.66 6.34a8 8 0 1 1-11.32 0",
  warn: "M12 9v4M12 17h.01M10.3 3.9 1.8 18a2 2 0 0 0 1.7 3h17a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0z",
  question: "M9.1 9a3 3 0 0 1 5.8 1c0 2-3 3-3 3M12 17h.01M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0z",
  clock: "M12 7v5l3 2M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0z",
  offline: "M3 3l18 18M8.5 16.4a5 5 0 0 1 7 0M5 12.9a10 10 0 0 1 4.2-2.5M14.8 10.4A10 10 0 0 1 19 12.9M2 8.8a15 15 0 0 1 3.6-2.4M10.4 5.1A15 15 0 0 1 22 8.8M12 20h.01",
  wifi: "M5 12.6a10 10 0 0 1 14 0M8.5 16.1a5 5 0 0 1 7 0M2 8.8a15 15 0 0 1 20 0M12 20h.01",
  camera: "M14.5 4h-5L7 7H4a2 2 0 0 0-2 2v9a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2V9a2 2 0 0 0-2-2h-3zM12 16.5a3.5 3.5 0 1 0 0-7 3.5 3.5 0 0 0 0 7z",
  refresh: "M21 12a9 9 0 1 1-2.64-6.36M21 3v6h-6",
  play: "M8 5v14l11-7z",
  pause: "M9 5v14M15 5v14",
  check: "M20 6 9 17l-5-5",
  bell: "M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9M10.3 21a1.94 1.94 0 0 0 3.4 0",
  cat: "M4 20V5l5 4h6l5-4v15H4zM9 14h.01M15 14h.01M11 17h2",
  phone: "M7 2h10a2 2 0 0 1 2 2v16a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2zM11 18h2",
  plus: "M12 5v14M5 12h14",
  minus: "M5 12h14",
  shield: "M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z",
  key: "M2.6 18.6A2 2 0 0 0 2 20v2a1 1 0 0 0 1 1h3a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h1a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h.2a2 2 0 0 0 1.4-.6l.8-.8a6.5 6.5 0 1 0-4-4zM16.5 7.5h.01",
  copy: "M9 9h11v11H9zM5 15H4V4h11v1",
  userx: "M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2M9 11a4 4 0 1 0 0-8 4 4 0 0 0 0 8zM17 8l5 5M22 8l-5 5",
  home: "M3 21V10l9-6 9 6v11M7 21v-8h10v8M7 17h10",
  sliders: "M4 21v-7M4 10V3M12 21v-9M12 8V3M20 21v-5M20 12V3M1 14h6M9 8h6M17 16h6",
};

export type IconKey = keyof typeof paths;

export function Icon({ name, size = 24, width = 2, label }: { name: IconKey; size?: number; width?: number; label?: string }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      stroke-width={width}
      stroke-linecap="round"
      stroke-linejoin="round"
      {...(label ? { role: "img", "aria-label": label } : { "aria-hidden": "true" })}
    >
      <path d={paths[name]} />
    </svg>
  );
}

/** The app icon: a plain teal garage door on graphite. */
export function Logo({ size = 40 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 100 100" aria-hidden="true">
      <rect width="100" height="100" rx="24" fill="#121821" />
      <path d="M18 80V42L50 20l32 22v38" fill="none" stroke="#2DD4BF" stroke-width="7" stroke-linecap="round" stroke-linejoin="round" />
      <rect x="30" y="48" width="40" height="8" rx="2" fill="#2DD4BF" />
      <rect x="30" y="59" width="40" height="8" rx="2" fill="#2DD4BF" />
      <rect x="30" y="70" width="40" height="8" rx="2" fill="#2DD4BF" />
    </svg>
  );
}
