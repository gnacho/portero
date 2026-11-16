---
type: planning
entity: todo
plan: "portero-app"
updated: "2026-11-15"
---

# Todo: portero-app

> Tracking [portero-app](plan.md)

## Active Phase: 4 - App Android con pantalla de llamada

### Phase Context

- **Scope**: [Phase 4](phases/phase-4.md)
- **Implementation**: Not authored yet
- **Latest Handover**: None
- **Relevant Docs**: `README.md` of `gnacho/portero`, FRP section in the house memory
  (`proxmox.md`), DNS skill

### Pending

- [ ] Probar en el móvil la portada con tarjetas y snapshots (v0.2.0)
- [ ] Añadir el segundo videoportero cuando exista (segundo servidor en la app)

### In Progress

- [ ] none

### Completed

- [x] Plan and phase documents created (2026-11-15)
- [x] Subdomain `portero.cloudless.club` created, pointed at the cloudless edge
- [x] `frpc-portero.service` on the LAN proxy host (own unit, other tunnels untouched)
- [x] Caddy site block on the edge with a Let's Encrypt certificate
- [x] `/go2rtc/*` media proxy in the backend, HLS verified end to end
- [x] Other public tunnels answer 200 after the change
- [x] Chain documented in the repository README
- [x] Phase 2 code: bearer tokens and SSE events (PR #5)
- [x] Phase 2 accepted: ring detected in under 1 s over SSE (device and event timestamps)
- [x] Phase 3: ISAPI audio bridge and `/api/talk`, verified end to end from the public URL
- [x] Phase 4: app published (public repo, signed releases), home with devices, multiple servers, pinch zoom (v0.2.0)
- [x] Phase 5: microphone working from the phone and clean shutdown of the audio stream
- [x] Backend `/api/devices` and per-device snapshots (HA camera proxy first)

### Blocked

- [ ] none

## Changelog

### 2026-11-15

- Plan created; phase 1 queued.
