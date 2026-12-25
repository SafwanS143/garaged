import { Icon, type IconKey } from "./Icon";

export type Tab = "home" | "activity" | "settings";

const tabs: { id: Tab; label: string; icon: IconKey; href: string }[] = [
  { id: "home", label: "Home", icon: "home", href: "#/" },
  { id: "activity", label: "Activity", icon: "clock", href: "#/activity" },
  { id: "settings", label: "Settings", icon: "sliders", href: "#/settings" },
];

export function TabBar({ current }: { current: Tab }) {
  return (
    <nav class="tabbar" aria-label="Main">
      <span class="here" style={{ transform: `translateX(${tabs.findIndex((t) => t.id === current) * 100}%)` }} aria-hidden="true" />
      {tabs.map((t) => (
        <a key={t.id} href={t.href} aria-current={t.id === current ? "page" : undefined}>
          <Icon name={t.icon} />
          {t.label}
        </a>
      ))}
    </nav>
  );
}
