# portero

Single-page web doorbell for a Hikvision doorbell exposed through Home
Assistant and go2rtc. One Go binary serves the page, the WebRTC stream and a
thin authenticated proxy to the Home Assistant REST API.

Built because opening the whole Home Assistant UI to answer the door is
unnecessary, and publishing HA to the internet is not an option here.

## What it does

- Live video and camera audio over WebRTC (WHEP against go2rtc).
- Answer, hang up, reject and open the pedestrian door.
- Call state indicator polled from Home Assistant.
- The stream closes when the call ends or when hanging up, and a "Ver cámara"
  button reopens it. While the page is idle no RTSP session is kept open.
- Installable PWA shell (no build step, no framework).

No microphone in v1: this doorbell rejects RTSP backchannel, so two-way audio
needs the ISAPI bridge. The Android app covers that case.

## Configuration

All configuration is environment based. See `deploy/portero.conf.example`.

| Variable | Default | Meaning |
|---|---|---|
| `LISTEN` | `:8098` | Listen address |
| `HA_URL` | `http://127.0.0.1:8123` | Home Assistant base URL |
| `HA_TOKEN` | required | Long-lived access token |
| `HA_TOKEN_FILE` | | Read the token from a file instead |
| `GO2RTC_URL` | `http://127.0.0.1:1984` | go2rtc base URL |
| `STREAM` | `hikvision-doorbell` | go2rtc stream name |
| `AUTH_USER` / `AUTH_PASS` | | HTTP basic auth, disabled when empty |
| `ENTITY_CAMERA` | `camera.192_168_1_114` | Camera entity |
| `ENTITY_CALL_STATE` | `sensor.videoportero_call_state_2` | Call state sensor |
| `ENTITY_RELAY` | `switch.videoportero_door_1_relay` | Door relay switch |
| `ENTITY_BUTTON_ANSWER` | `button.videoportero_answer_call` | Answer button |
| `ENTITY_BUTTON_HANGUP` | `button.videoportero_hangup_call` | Hangup button |
| `ENTITY_BUTTON_REJECT` | `button.videoportero_reject_call` | Reject button |

The door relay is pulsed: on for 700 ms, then off.

## Run

```sh
make build
HA_TOKEN=... LISTEN=:8098 ./portero
```

Open `http://<host>:8098/`. The browser must reach port 8555/UDP of the go2rtc
host for WebRTC, which is why this is meant for LAN or WireGuard access, not
for public exposure.

## Public exposure (FRP)

The backend is published through the home FRP chain, without opening ports on
the router:

```
Internet -> portero.cloudless.club (164.132.81.106)
  -> Caddy on the cloudless edge (TLS, Let's Encrypt)
  -> 127.0.0.1:8280 (frps)
  -> frpc-portero.service on the LAN proxy host
  -> 192.168.1.226:8098
```

`/go2rtc/*` is proxied to go2rtc, so HLS (`/go2rtc/api/stream.m3u8?src=...`)
works from the internet. Two gotchas found in production:

- WebSocket upgrades only work over HTTP/1.1 on this chain. HTTP/2 clients
  (curl, OkHttp by default) must force HTTP/1.1 or the upgrade returns 400.
- frpc runs as its own unit (`frpc-portero`) so the other home tunnels are never
  restarted when this proxy changes.

## Deploy

`deploy/portero.service` is a hardened systemd unit. Copy the binary to
`/usr/local/bin/portero`, the env file to `/etc/portero/portero.conf` (mode
0640) and the unit to `/etc/systemd/system/`.

## License

TBD.
