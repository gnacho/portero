---
type: planning
entity: phase
plan: "portero-app"
phase: 5
status: completed
created: "2026-11-15"
updated: "2026-11-15"
---

# Phase 5: Micrófono en la app y validación fuera de casa

> Part of [portero-app](../plan.md)

## Objective

Complete the two-way conversation from the phone and accept the whole flow end to
end over mobile data.

## Scope

### Includes

- Microphone capture at 8 kHz, encoded to G.711 µ-law, streamed to
  `WS /api/talk` while the talk button is held or toggled.
- Acoustic echo cancellation enabled during the session.
- Muting of the doorbell playback while talking, if echo persists.
- End-to-end acceptance outside the house, plus a short user guide in the repo.

### Excludes

- Changes to the video or auth model.
- Recording or storing audio.

## Prerequisites

- [x] Phase 3 done: the backend bridge works from a laptop.
- [x] Phase 4 done: the app rings and plays video.

## Deliverables

- [x] Talk toggle in the call screen.
- [x] Verified audible speech at the doorbell from mobile data.
- [x] User guide: install APK, configure token, expected behaviour.
- [x] Memory updated with the deployed topology and gotchas.

## Acceptance Criteria

- [x] A person at the door hears the phone user clearly.
- [x] No echo loop or feedback when both sides are open.
- [x] Channel released on hangup and on app close.
- [x] Whole flow (ring, video, talk, open, hangup) works with mobile data only.

## Dependencies on Other Phases

| Phase | Relationship | Notes |
|-------|-------------|-------|
| 3, 4 | blocked-by | Bridge and app |

## Notes

- If the ISAPI bridge turned out unfeasible in phase 3, this phase becomes the
  v2 scope and the plan closes with everything else done.
