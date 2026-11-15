// Intentionally minimal: the app needs an active service worker to be
// installable, but every request goes to the network so nothing is served
// stale after a deployment.
self.addEventListener("install", () => self.skipWaiting());

self.addEventListener("activate", (event) => event.waitUntil(self.clients.claim()));

self.addEventListener("fetch", (event) => {
  event.respondWith(fetch(event.request));
});
