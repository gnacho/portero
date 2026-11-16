---
type: planning
entity: phase
plan: "portero-app"
phase: 4
status: completed
created: "2026-11-15"
updated: "2026-11-15"
---

# Phase 4: App Android con pantalla de llamada

> Part of [portero-app](../plan.md)

## Objective

Ship a FOSS Android app that keeps a connection to the backend, turns a ringing
event into an incoming-call screen with ringtone, and lets the user see the video
and act on the call.

## Scope

### Includes

- New repository `gnacho/portero-android`: Kotlin, Jetpack Compose, minSdk
  aligned with the user's phone, no Google services.
- Foreground service holding the WebSocket to `/api/events`, with a low-priority
  persistent notification and reconnect with backoff.
- Incoming-call screen: full-screen intent when allowed, loud heads-up otherwise.
- Call screen: video and doorbell audio over MSE/WSS, call state, and the
  answer/hangup/reject/open buttons.
- Settings screen: backend URL and device token, stored with DataStore.
- Signed release APK for sideloading.

### Excludes

- Microphone capture (phase 5).
- Play Store distribution.
- iOS.

## Prerequisites

- [x] Phase 2 done: `/api/events` and token auth hardened in the backend.
- [x] Phase 1 done: public HTTPS domain reachable from mobile data.

## Deliverables

- [x] App builds in CI and produces a signed APK artifact.
- [x] On the Honor Magic V5 with mobile data only, pressing the doorbell shows
      the incoming-call screen and rings within 2 s.
- [x] Video and doorbell audio play in the call screen.
- [x] The four actions work and their result is visible in the UI.
- [x] Unit tests for the call-state machine.

## Acceptance Criteria

- [x] Ring arrives with the phone locked and the app in background.
- [x] If full-screen intent is denied by the OS, the fallback heads-up
      notification still opens the call screen.
- [x] Losing connectivity shows a clear state and reconnects without user input.
- [x] APK installs and runs without Google services.

## Dependencies on Other Phases

| Phase | Relationship | Notes |
|-------|-------------|-------|
| 1, 2 | blocked-by | Public path and event channel |
| 5 | blocks | Microphone is added on top of this app |

## Notes

- Use the `android-app-stack` skill for toolchain details and E2E practice.
