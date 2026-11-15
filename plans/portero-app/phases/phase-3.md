---
type: planning
entity: phase
plan: "portero-app"
phase: 3
status: pending
created: "2026-11-15"
updated: "2026-11-15"
---

# Phase 3: Puente de audio ISAPI

> Part of [portero-app](../plan.md)

## Objective

Speak into the doorbell from the backend: open the ISAPI two-way audio channel,
stream G.711 µ-law audio and close it cleanly, exposing a WebSocket endpoint the
app can feed with microphone audio.

## Scope

### Includes

- Verification of the real ISAPI flow against the device (`open`, stream to
  `audioData`, `close`) with digest auth.
- WebSocket endpoint accepting binary G.711 µ-law 8 kHz frames and pushing them
  to the camera.
- Bounded buffer, session timeout and clean teardown so a hung client does not
  keep the channel busy.
- Unit tests for framing and timeouts.

### Excludes

- App-side microphone capture (phase 5).
- Audio transcoding beyond µ-law (the app sends µ-law).

## Prerequisites

- [ ] Phase 1 and 2 done (public path and token auth).
- [ ] ISAPI channel 1 free (`enabled=false`).

## Deliverables

- [ ] A curl/ffmpeg recipe that makes the doorbell speaker play audio.
- [ ] `WS /api/talk` authenticated by token, accepting µ-law frames.
- [ ] Channel released within 1 s of closing the socket.
- [ ] Failure paths (camera busy, digest error, client abuse) covered by tests.

## Acceptance Criteria

- [ ] Audio sent from a laptop over the public URL is heard at the doorbell.
- [ ] Two concurrent talk sessions: the second is refused, the first unaffected.
- [ ] After closing, the ISAPI channel reports free again.
- [ ] `go test ./...` passes with the new tests.

## Dependencies on Other Phases

| Phase | Relationship | Notes |
|-------|-------------|-------|
| 5 | blocks | The app needs this endpoint for the mic |

## Notes

- Fallback if the device rejects streamed audio: document it and move the mic to
  v2; the rest of the plan keeps working.
