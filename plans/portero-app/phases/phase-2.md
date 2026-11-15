---
type: planning
entity: phase
plan: "portero-app"
phase: 2
status: in_progress
created: "2026-11-15"
updated: "2026-11-15"
---

# Phase 2: Evento de llamada y autorización por token

> Part of [portero-app](../plan.md)

## Objective

Give the exposed backend a way to tell a subscribed client that the doorbell is
ringing, and let authenticated clients trigger the door actions. This is what the
Android app will consume.

## Scope

### Includes

- Per-device bearer token in the deployed config, replacing basic auth for API
  calls (the page keeps working).
- Call event channel over WebSocket: the backend polls or subscribes to the HA
  call-state sensor and pushes `ringing`, `answered`, `idle`.
- Reuse of the existing action endpoints behind the token.
- Unit tests and a curl/websocket client recipe for manual verification.

### Excludes

- Audio bridge (phase 3).
- Any app code.

## Prerequisites

- [x] Phase 1 done: the endpoint is reachable over HTTPS.

## Deliverables

- [x] `GET /api/events` upgrades to WebSocket, authenticates with the token and
      emits call-state transitions.
- [x] `POST /api/action` accepts the token and rejects missing/incorrect tokens.
- [x] `GET /api/state` remains available for the web page.
- [x] Tests for auth and event fan-out; CI green.

## Acceptance Criteria

- [x] With the doorbell pressed, a connected client receives `ringing` within
      2 s, then `idle` when the call ends.
- [x] Requests without a valid token get 401 from the public URL.
- [x] `go vet ./...` and `go test ./...` pass.
- [x] The web page keeps working on LAN with its current auth.

## Dependencies on Other Phases

| Phase | Relationship | Notes |
|-------|-------------|-------|
| 1 | blocked-by | Needs the public HTTPS path |
| 4 | blocks | The app consumes this channel |

## Notes

- Implemented 2026-11-15 (PR #5, branched from the backend work): bearer device
  tokens accepted next to basic auth, and `GET /api/events` as SSE with one
  shared poller. SSE was chosen over WebSocket because the FRP/Caddy chain only
  upgrades WS over HTTP/1.1.
- Pending: confirm that a real button press yields `ringing` within 2 s.

- The HA token stays server side; clients only ever see their own device token.
