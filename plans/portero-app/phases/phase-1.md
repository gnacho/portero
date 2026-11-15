---
type: planning
entity: phase
plan: "portero-app"
phase: 1
status: pending
created: "2026-11-15"
updated: "2026-11-15"
---

# Phase 1: Exposición pública por FRP con TLS y WSS

> Part of [portero-app](../plan.md)

## Objective

Make the portero backend reachable from the internet over HTTPS on its own
domain, through the existing FRP tunnel, and prove that video and doorbell audio
play over the tunnel with the TCP-only media design.

## Scope

### Includes

- DNS record for the chosen domain pointing at the npm2 public IP.
- One `frpc` http proxy on CT 201 pointing at the backend on CT 226.
- One NPM proxy host plus Let's Encrypt certificate on npm2.
- Backend support for the MSE/WebSocket media path (`/api/mse` proxy to go2rtc)
  and token-free health endpoint.
- Verification from outside the house (mobile data or an external host).

### Excludes

- Any app code.
- Two-way audio.
- Changes to other proxies, certificates or routes.

## Prerequisites

- [ ] Free subdomain confirmed and DNS creation allowed from webs2/nodo2.
- [ ] Backups of `/opt/frpc/frpc.toml` (CT 201) and of the NPM database entry
      list before writing anything.

## Deliverables

- [ ] `https://<domain>/` serves the page with a valid certificate.
- [ ] `https://<domain>/healthz` returns 200.
- [ ] Video and doorbell audio play in a browser over mobile data using the MSE
      path.
- [ ] The proxy for the new domain documented in the repository README.
- [ ] The other home tunnels still answer 200 after the change.

## Acceptance Criteria

- [ ] `curl -sS -o /dev/null -w '%{http_code}' https://<domain>/healthz` is 200
      from an external network.
- [ ] A browser on mobile data shows live video and audio with the tunnel alone
      (no VPN, no LAN).
- [ ] Latency measured and recorded (target under 2 s).
- [ ] NPM certificate valid and auto-renewable by HTTP-01.
- [ ] `helios`, `rentals`, `tutudi`, `dash` and `gym` public URLs still return
      their normal status.

## Dependencies on Other Phases

| Phase | Relationship | Notes |
|-------|-------------|-------|
| 2 | blocks | Token auth is added once the path exists, before any app uses it |

## Notes

- The FRP chain is shared with other home apps: one wrong file breaks them all.
  Change one proxy at a time and verify the rest.
- WebRTC is explicitly not used: `vhostHTTPPort` carries TCP only.
