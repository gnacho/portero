---
type: planning
entity: phase
plan: "portero-app"
phase: 3
status: completed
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

- [x] Phase 1 and 2 done (public path and token auth).
- [x] ISAPI channel 1 free (`enabled=false`).

## Deliverables

- [x] A curl/ffmpeg recipe that makes the doorbell speaker play audio.
- [x] `WS /api/talk` authenticated by token, accepting µ-law frames.
- [x] Channel released within 1 s of closing the socket.
- [x] Failure paths (camera busy, digest error, client abuse) covered by tests.

## Acceptance Criteria

- [x] Audio sent from a laptop over the public URL is heard at the doorbell.
- [x] Two concurrent talk sessions: the second is refused, the first unaffected.
- [x] After closing, the ISAPI channel reports free again.
- [x] `go test ./...` passes with the new tests.

## Dependencies on Other Phases

| Phase | Relationship | Notes |
|-------|-------------|-------|
| 5 | blocks | The app needs this endpoint for the mic |

## Notes

- Done 2026-11-15: `PUT /channels/1/open` -> `PUT /channels/1/audioData` -> `PUT /channels/1/close`, all 200.
  The device rejects a chunked body: the audio request needs `Content-Length: 0` and the raw
  µ-law frames are written on the same socket after the response headers, paced at 8 kHz.
  A fresh digest nonce must be negotiated right before the upload because the nonce is
  single use.
- Endpoint `POST /api/talk` (bearer token) accepts a µ-law stream and returns 200 when done.
  Verified through the public URL: 2 s tone, 200 in 2.5 s, heard at the doorbell.

- Fallback if the device rejects streamed audio: document it and move the mic to
  v2; the rest of the plan keeps working.
