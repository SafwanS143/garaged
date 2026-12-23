// A small service worker: the app opens instantly (and shows its "offline"
// state) even with no signal. It never caches the API or sign-in: door
// state must always be live. It also shows door alerts (Web Push).
const SHELL = "garage-shell-v2";
// How long opening the app waits for the network before the saved copy: with
// the internet down but the Wi-Fi up, a request can hang for a minute, and
// that's when the app is needed for home access (docs/lan.md).
const SLOW_MS = 3000;

// -- door alerts ---------------------------------------------------------------------
//
// Every push is shown: iPhone stops delivering to apps that receive pushes
// without showing them. The payload is {title, body, tag, url}
// (api/internal/api/push.go Notification).
self.addEventListener("push", (e) => {
  let n = {};
  try {
    n = e.data ? e.data.json() : {};
  } catch {
    n = { body: e.data ? e.data.text() : "" };
  }
  const tag = typeof n.tag === "string" && n.tag ? n.tag : undefined;
  e.waitUntil(
    self.registration.showNotification(typeof n.title === "string" && n.title ? n.title : "Garage", {
      body: typeof n.body === "string" ? n.body : "",
      tag, // a reminder replaces the last alert instead of stacking up
      renotify: Boolean(tag), // ...but still makes a sound
      icon: "/icon-192.png",
      data: { url: typeof n.url === "string" ? n.url : "/" },
    }),
  );
});

// A tap opens the app (or brings it forward) where the message points.
self.addEventListener("notificationclick", (e) => {
  e.notification.close();
  let url = new URL("/", self.location.origin);
  try {
    const want = new URL(e.notification.data?.url ?? "/", self.location.origin);
    if (want.origin === self.location.origin) url = want; // never leave the app
  } catch {
    // keep "/"
  }
  e.waitUntil(
    (async () => {
      const windows = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
      const open = windows.find((w) => new URL(w.url).origin === self.location.origin);
      if (open) {
        await open.focus();
        if (open.url !== url.href && "navigate" in open) await open.navigate(url.href).catch(() => undefined);
        return;
      }
      await self.clients.openWindow(url.href);
    })(),
  );
});

// The page and what it loads, so the app opens offline from the first visit
// (that visit's own files were fetched before this worker was in charge).
self.addEventListener("install", (e) => {
  e.waitUntil(
    (async () => {
      const cache = await caches.open(SHELL);
      const page = await fetch("/", { cache: "reload" });
      if (!page.ok) throw new Error(`the app answered ${page.status}`); // the browser tries again later
      const files = (await page.clone().text()).match(/\/assets\/[\w.-]+/g) ?? [];
      await cache.addAll([...new Set(files), "/manifest.webmanifest", "/icon-192.png"]);
      await cache.put("/", page);
    })(),
  );
  self.skipWaiting();
});

self.addEventListener("activate", (e) => {
  e.waitUntil(
    caches.keys().then((keys) => Promise.all(keys.filter((k) => k !== SHELL).map((k) => caches.delete(k)))),
  );
  self.clients.claim();
});

/** Keep a good answer. An error page must never be saved: it would be
 * served until the next version. */
async function keep(key, response) {
  if (!response.ok) return;
  const copy = response.clone();
  await (await caches.open(SHELL)).put(key, copy);
}

/** Network first, so a new version shows up; the saved copy if there's no
 * answer, a server error, or nothing after SLOW_MS. */
async function openApp(e) {
  const network = fetch(e.request);
  e.waitUntil(network.then((r) => keep("/", r.clone())).catch(() => undefined));
  const saved = await caches.match("/");
  if (!saved) return network;
  const slow = new Promise((ok) => setTimeout(ok, SLOW_MS));
  const r = await Promise.race([network.catch(() => undefined), slow]);
  return r && r.status < 500 ? r : saved;
}

/** Hashed file names never change: saved copy first. */
async function asset(e) {
  const saved = await caches.match(e.request);
  if (saved) return saved;
  const r = await fetch(e.request);
  e.waitUntil(keep(e.request, r.clone()).catch(() => undefined));
  return r;
}

self.addEventListener("fetch", (e) => {
  const url = new URL(e.request.url);
  if (e.request.method !== "GET" || url.origin !== self.location.origin) return;
  if (e.request.mode === "navigate") {
    if (url.pathname === "/") e.respondWith(openApp(e)); // the only page there is
  } else if (url.pathname.startsWith("/assets/")) {
    e.respondWith(asset(e));
  }
});
