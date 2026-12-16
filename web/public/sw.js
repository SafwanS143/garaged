// A small service worker: the app opens instantly (and shows its "offline"
// state) even with no signal. It never caches the API or sign-in: door
// state must always be live. It also shows door alerts (Web Push).
const SHELL = "garage-shell-v1";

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

self.addEventListener("install", (e) => {
  e.waitUntil(caches.open(SHELL).then((c) => c.addAll(["/", "/manifest.webmanifest", "/icon-192.png"])));
  self.skipWaiting();
});

self.addEventListener("activate", (e) => {
  e.waitUntil(
    caches.keys().then((keys) => Promise.all(keys.filter((k) => k !== SHELL).map((k) => caches.delete(k)))),
  );
  self.clients.claim();
});

self.addEventListener("fetch", (e) => {
  const url = new URL(e.request.url);
  if (e.request.method !== "GET" || url.origin !== self.location.origin) return;
  if (e.request.mode === "navigate") {
    // Network first, so a new version shows up; the cached shell offline.
    e.respondWith(
      fetch(e.request)
        .then((r) => {
          const copy = r.clone();
          caches.open(SHELL).then((c) => c.put("/", copy));
          return r;
        })
        .catch(() => caches.match("/")),
    );
    return;
  }
  if (url.pathname.startsWith("/assets/")) {
    // Hashed file names never change: cache first.
    e.respondWith(
      caches.match(e.request).then(
        (hit) =>
          hit ||
          fetch(e.request).then((r) => {
            const copy = r.clone();
            caches.open(SHELL).then((c) => c.put(e.request, copy));
            return r;
          }),
      ),
    );
  }
});
