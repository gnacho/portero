---
type: planning
entity: todo
plan: "portero-app"
updated: "2026-11-15"
---

# Todo: portero-app

> Tracking [portero-app](plan.md)

## Active Phase: 3 - Puente de audio ISAPI

### Phase Context

- **Scope**: [Phase 3](phases/phase-3.md)
- **Implementation**: Not authored yet
- **Latest Handover**: None
- **Relevant Docs**: `README.md` of `gnacho/portero`, FRP section in the house memory
  (`proxmox.md`), DNS skill

### Pending

- [ ] Confirm a real button press arrives as `ringing` over SSE
- [ ] Verify HLS video from the phone with mobile data only
- [ ] Close phase 2 and start phase 3 (ISAPI audio bridge)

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

### Blocked

- [ ] none

## Changelog

### 2026-11-15

- Plan created; phase 1 queued.
