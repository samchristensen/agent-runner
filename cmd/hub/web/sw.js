"use strict";
// Service worker: shows Web Push notifications and opens the right thread
// when one is tapped. It caches nothing, so the app is never stale.

self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (ev) => ev.waitUntil(self.clients.claim()));

self.addEventListener("push", (ev) => {
  let p = {};
  try { p = ev.data ? ev.data.json() : {}; } catch { p = { title: "hub", body: ev.data ? ev.data.text() : "" }; }
  const n = Number(p.asks) || 0;
  // iOS requires every push to show a notification, so never skip one.
  ev.waitUntil(Promise.all([
    self.registration.showNotification(p.title || "hub", {
      body: p.body || "",
      tag: p.tag || undefined,
      renotify: !!p.tag,
      icon: "icon-192.png",
      badge: "icon-192.png",
      data: { url: p.url || "/", threadId: p.threadId || 0 },
    }),
    self.navigator.setAppBadge ? (n > 0 ? self.navigator.setAppBadge(n) : self.navigator.clearAppBadge()).catch(() => {}) : null,
  ]));
});

self.addEventListener("notificationclick", (ev) => {
  ev.notification.close();
  const { url = "/", threadId = 0 } = ev.notification.data || {};
  const hash = threadId ? `#/t/${threadId}` : "";
  ev.waitUntil((async () => {
    const wins = await self.clients.matchAll({ type: "window", includeUncontrolled: true });
    for (const w of wins) {
      if (new URL(w.url).origin !== self.location.origin) continue;
      await w.focus().catch(() => {});
      w.postMessage({ type: "open", hash });
      return;
    }
    await self.clients.openWindow(url);
  })());
});
