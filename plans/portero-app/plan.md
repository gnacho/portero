---
type: planning
entity: plan
plan: "portero-app"
status: active
created: "2026-11-15"
updated: "2026-11-15"
---

# Plan: portero-app

## Problem / Context

The Hikvision doorbell (`DS-KV6113-WPE1(C)`, `192.168.1.114`) already reaches Home
Assistant through the Hikvision Doorbell add-on and go2rtc, and `gnacho/portero`
serves a web page for LAN/WireGuard use. Two gaps remain:

- When someone rings, nothing reaches the phone. The HA companion app only gets
  local push while it maintains a websocket to HA, and HA is not published to
  the internet. Measured on 2026-11-15: the notify call fails with
  "device not connected to local push notifications".
- There is no incoming-call experience. The third-party `ha-doorbell` app is
  only a viewer opened from an HA notification, and it needs HTTPS to HA.

An ntfy publish was wired in HA (`rest_command.portero_ntfy`) as a stopgap, but
the user rejected ntfy: the alert must arrive directly on the phone, like a
phone call.

## Target Outcome

Pressing the doorbell produces, anywhere in the world and without a VPN:

1. An incoming-call style full-screen notification on the Android phone with a
   ringtone, within a couple of seconds.
2. Tapping it opens a call screen with live video, the doorbell audio, the
   answer/hangup/reject/open actions, and the ability to talk back.

No ntfy, no FCM, no third-party push distributor, no VPN, no exposure of Home
Assistant.

## Guiding Decisions & Constraints

- Public exposure goes through the existing FRP chain: `frps` on npm2
  (`94.23.84.171`, `bindPort 7000`, `vhostHTTPPort 8080`) ← `frpc` on CT 201 ←
  backend on CT 226. NPM terminates TLS per domain with a Let's Encrypt cert.
- Media travels over TCP only: MSE over WSS from go2rtc. No UDP, no TURN, no new
  open ports on the Flint2. Accepted trade-off: ~1 s latency.
- The phone app keeps one connection to the backend; the backend emits the call
  event and the app runs a foreground service so Android does not kill it.
- Audio back to the doorbell uses the documented ISAPI two-way audio channel
  (`G.711 µ-law`, 8 kHz mono) through the backend, because the camera rejects
  RTSP backchannel (tested 2026-11-15).
- FOSS only: Kotlin + Jetpack Compose app, sideloaded APK, no Google services.
- The web page from `gnacho/portero` stays as-is and keeps working on LAN.

### Scope-Bounding Assumptions

- The doorbell's ISAPI two-way audio channel accepts a streamed G.711 µ-law body
  once opened. Not yet verified; if it does not, the mic falls back to v2 and the
  rest of the plan is unaffected.
- Android 14+ may require the user to grant full-screen intent permission to a
  sideloaded app. If denied, the call screen opens from a high-priority
  heads-up notification instead.

## Requirements

### Functional

- [ ] Ringing triggers an incoming-call UI on the phone within ~2 s.
- [ ] The call screen shows live video and plays the doorbell audio.
- [ ] Answer, hangup, reject and open door work from the call screen.
- [ ] The user can talk to the doorbell from the phone.
- [ ] Works from mobile data, without VPN, with the page/app not already open.

### Non-Functional

- [ ] All traffic is TCP over HTTPS/WSS on one domain, protected by a per-device
      token.
- [ ] Home Assistant is not published; only the portero backend endpoint is.
- [ ] No secrets in the repository (HA token, tokens, device credentials stay in
      the deployed config file).

## Scope

### In Scope

- Public exposure of the portero backend through FRP with TLS.
- Backend: device tokens, call event channel, actions, ISAPI audio bridge.
- Android app `gnacho/portero-android` (Kotlin + Compose): foreground service,
  call screen, video/audio playback, actions, microphone.
- Deployment on CT 226 and validation from outside the house.

### Out of Scope

- Replacing the HA Lovelace card or the web page.
- iOS.
- Public store distribution.
- Notifications through ntfy, FCM or any push distributor.
- Two-way video (doorbell does not send video over SIP in this design).

## Definition of Done

- [ ] With the phone on mobile data, pressing the doorbell shows the incoming
      call within 2 s and rings audibly.
- [ ] Video and doorbell audio are visible/audible in the call screen.
- [ ] Answer, hangup, reject and open door work against the real doorbell.
- [ ] Talking from the phone is audible in the doorbell speaker.
- [ ] `https://<domain>/healthz` answers 200 and unauthenticated API calls are
      rejected.
- [ ] The deployed backend keeps running across a reboot (`systemctl is-active`).

## Testing Strategy

- [ ] Backend: unit tests for token auth, event fan-out and ISAPI framing;
      `go vet` plus `go test ./...` in CI.
- [ ] Each phase ends with a real check against the hardware (frame, audio,
      button press) and, when relevant, from outside the house.
- [ ] App: unit tests for the call-state machine; manual acceptance on the Honor
      Magic V5 with mobile data only.

## Phases

| Phase | Title | Contribution | Why Separate | Detail | Status |
|-------|-------|--------------|--------------|--------|--------|
| 1 | Exposición pública por FRP con TLS y WSS | The backend is reachable from the internet and MSE video plays through the tunnel | Everything else depends on a working public path; it also validates the media transport decision before any app code | [Phase](phases/phase-1.md) | pending |
| 2 | Evento de llamada y autorización por token | The backend reports ringing and accepts actions from an untrusted network | Needed before the app exists; testable with curl and the web page | [Phase](phases/phase-2.md) | pending |
| 3 | Puente de audio ISAPI | The backend can speak G.711 µ-law into the doorbell | Hardest unknown of the project, isolated so it cannot block the app | [Phase](phases/phase-3.md) | pending |
| 4 | App Android con pantalla de llamada | Phone rings like a call and shows video plus actions | Depends on phases 1 and 2 only | [Phase](phases/phase-4.md) | pending |
| 5 | Micrófono en la app y validación fuera de casa | Talking back works and the whole flow is accepted end to end | Depends on phase 3 and a working app | [Phase](phases/phase-5.md) | pending |

## Risks & Open Questions

| Risk/Question | Impact | Mitigation/Answer |
|---------------|--------|-------------------|
| Android 14+ restricts full-screen intent for sideloaded apps | The call screen may need a manual permission or fall back to a heads-up notification | Detect and guide the user; keep a loud heads-up notification as fallback |
| ISAPI two-way audio may not accept streamed audio | The mic (phase 3/5) would be blocked | Verify with curl/ffmpeg before writing app code; fall back to v2 |
| A persistent connection costs battery | User-visible battery drain | Foreground service with a low-priority notification, disconnect on request |
| frp HTTP vhost adds latency and does not carry UDP | Video latency ~1 s, WebRTC not viable | MSE over WSS; measure in phase 1 |
| NPM/frpc are shared infrastructure for other home apps | A mistake breaks other tunnels | Backup configs, add one proxy and one vhost, verify the rest still answers 200 |

## Changelog

### 2026-11-15

- Plan created after the user chose an own Android app with its own push and FRP
  exposure, and asked for the microphone in v1.
