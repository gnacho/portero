---
type: planning
entity: todo
plan: "portero-app"
updated: "2026-11-15"
---

# Todo: portero-app

> Tracking [portero-app](plan.md)

## Active Phase: 1 - Exposición pública por FRP con TLS y WSS

### Phase Context

- **Scope**: [Phase 1](phases/phase-1.md)
- **Implementation**: Not authored yet
- **Latest Handover**: None
- **Relevant Docs**: `README.md` of `gnacho/portero`, FRP section in the house memory
  (`proxmox.md`), DNS skill

### Pending

- [ ] Choose and check a free subdomain for the backend
- [ ] Back up `frpc.toml` on CT 201 and the NPM host list
- [ ] Create the DNS A record pointing at the npm2 public IP
- [ ] Add one frpc http proxy: domain -> 192.168.1.226:8098
- [ ] Create the NPM proxy host with a Let's Encrypt certificate
- [ ] Add the MSE/WebSocket media proxy to the backend
- [ ] Verify page, health and MSE video from mobile data
- [ ] Verify the other home tunnels still answer 200
- [ ] Document the domain and chain in the repo README

### In Progress

- [ ] none

### Completed

- [x] Plan and phase documents created (2026-11-15)

### Blocked

- [ ] none

## Changelog

### 2026-11-15

- Plan created; phase 1 queued.
