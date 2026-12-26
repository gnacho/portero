# portero

Backend and web page for a Hikvision video doorbell, without a vendor cloud.

One small Go binary that:

- serves a single-page doorbell UI (video, audio, answer, hang up, open),
- proxies go2rtc media over HTTPS,
- proxies the Home Assistant REST API so the HA token never reaches a browser,
- reads the call state straight from the doorbell over ISAPI,
- streams the microphone to the doorbell's two-way audio channel,
- emits a Server-Sent Events stream for the [Android app](https://github.com/gnacho/portero-android).

Built because opening the whole Home Assistant UI to answer the door is
unnecessary, and publishing HA itself is not an option.

## What it does

- Live video and camera audio (HLS through `/go2rtc/`, WebRTC/WHEP on the LAN).
- Call state from the doorbell's `callStatus` (`idle` → `ring` → `onCall`),
  exposed as `/api/state` and as `ringing` events on `/api/events`.
- Answer and cancel go straight to the doorbell over ISAPI (`callSignal`); the
  Home Assistant add-on errors on some units. The door relay goes through HA.
- Two-way audio: `POST /api/talk` accepts a G.711 µ-law stream and forwards it to
  the doorbell's ISAPI channel.
- The web page closes the stream when the call ends and offers "Ver cámara" to
  reopen it, so no RTSP session stays open while idle.
- Basic auth for the page and per-device bearer tokens for apps, both accepted
  on every endpoint except `/healthz`.
- Extra cameras declared in `DEVICES`, listed by `/api/devices` with a
  thumbnail each.

## What it does not do

- No recording, no snapshots archive, no motion notifications.
- No user accounts: tokens per device with a `full` or `open` scope, no roles
  beyond admin.
- No cloud dependency of any kind.

## API

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/healthz` | none | liveness |
| GET | `/api/state` | basic or bearer | current call, camera and relay state |
| GET | `/api/capabilities` | basic or bearer | door `type` (`hikvision`, `home_assistant` or `fermax_wibox`), what it can do (`ring`, `open`, `door_state`, `keep_open`, `video`, `listen`, `talk`, `answer`, `history`, `motion`, `audio`, `cards`, `wake`) filtered by the caller's `scope` (`full` or `open`), and whether the token is `admin` |
| GET | `/api/events` | basic or bearer | SSE stream of state changes |
| GET | `/api/alerts` | basic or bearer | SSE stream of live doorbell events (door, card, motion, videoloss) |
| GET | `/api/history?limit=20&major=0` | basic or bearer | doorbell access log, newest first (limit 1-100, major 0 = all) |
| POST | `/api/action` | basic or bearer | `answer`, `hangup`, `reject`, `open`, `close`, `alwaysOpen`, `resume`; a Wi-Box door takes `open` and `open_when_awake` |
| GET | `/api/motion` | basic or bearer | motion detection `{enabled, sensitivity}` (1-6) |
| PUT | `/api/motion` | basic or admin bearer | change `enabled` and/or `sensitivity`; motion events then arrive on `/api/alerts` |
| GET | `/api/audio` | basic or bearer | station volumes `{speaker, talk, microphone}` (0-10) |
| PUT | `/api/audio` | basic or admin bearer | change any of `speaker` (chime and prompts), `talk` (speaker while talking), `microphone` |
| GET | `/api/info` | basic or bearer | `{version, type, model, firmware}`; model and firmware only with a reachable station |
| GET | `/api/users` | basic or admin bearer | people on the door station with validity and card numbers |
| POST | `/api/users` | basic or admin bearer | add a person `{name, employeeNo?, validFrom?, validTo?}` (times `YYYY-MM-DDTHH:MM:SS`) |
| PUT / DELETE | `/api/users/{id}` | basic or admin bearer | change name/validity, or delete the person and their cards |
| POST | `/api/users/{id}/cards` | basic or admin bearer | bind a card `{cardNo}` |
| DELETE | `/api/cards/{cardNo}` | basic or admin bearer | revoke a card |
| POST | `/api/cards/capture` | basic or admin bearer | wait (about 10 s) for a card at the station reader and return its number; 408 if none |
| GET | `/api/tokens` | basic or admin bearer | `{store, tokens: [...]}`: managed tokens and the env tokens (read-only), never a secret |
| POST | `/api/tokens` | basic or admin bearer | create `{name, scope?, expires_at?}` (scope `full` by default, `expires_at` RFC 3339); `201` with the `token`, shown only this once |
| PATCH | `/api/tokens/{id}` | basic or admin bearer | change any of `name`, `scope`, `expires_at` (`null` = never expires) |
| DELETE | `/api/tokens/{id}` | basic or admin bearer | revoke; the next request with it gets `401` |
| POST | `/api/talk` | basic or bearer | µ-law audio to the doorbell |
| POST | `/api/webrtc` | basic or bearer | WHEP proxy to go2rtc |
| GET | `/api/snapshot.jpg` | basic or bearer | still frame |
| GET | `/api/devices` | basic or bearer | doorbell and cameras declared in `DEVICES` |
| GET | `/api/devices/{id}/snapshot.jpg` | basic or bearer | thumbnail: Home Assistant camera proxy, then a go2rtc frame |
| GET | `/go2rtc/api/stream.m3u8` | basic or bearer | HLS playlist for a configured stream |
| GET | `/go2rtc/api/stream.mp4` | basic or bearer | progressive fMP4 of a configured stream |
| GET | `/go2rtc/api/hls/playlist.m3u8` | basic or bearer | HLS media playlist |
| GET | `/go2rtc/api/hls/segment.ts` | basic or bearer | HLS segment |

Only those four go2rtc paths are proxied, with a sanitised query: `src` has to
name the configured stream or one declared in `DEVICES`. The rest of the go2rtc
API, `/api/config` included, stays private. The entry points default to the
configured stream when `src` is missing, so the page never has to name it.

### Video transport

The page tries WHEP first, which gives the lowest latency on the LAN. go2rtc
only offers host candidates on UDP 8555, so outside the LAN the negotiation
cannot complete. After six seconds without a connection, or on a failure, the
page falls back to the progressive fMP4 endpoint, which carries video and audio
over the same HTTP connection as the page and therefore works through the
tunnel. A manual reconnect tries WHEP again, in case the browser is back on the
LAN.

## Configuration

Environment based. See `deploy/portero.conf.example`.

| Variable | Default | Meaning |
|---|---|---|
| `LISTEN` | `:8098` | listen address |
| `HA_URL` | `http://127.0.0.1:8123` | Home Assistant base URL |
| `HA_TOKEN` / `HA_TOKEN_FILE` | required without `DOORBELL_URL` or `WIBOX_URL` | long-lived access token |
| `GO2RTC_URL` | `http://127.0.0.1:1984` | go2rtc base URL |
| `GO2RTC_USER` / `GO2RTC_PASS` | empty | go2rtc API credentials, when it has them |
| `STREAM` | `hikvision-doorbell` | go2rtc stream name |
| `DOORBELL_URL` | empty | doorbell base URL; enables ISAPI call state, audio, answering and door opening |
| `DOORBELL_USER` / `DOORBELL_PASS` | empty | ISAPI credentials |
| `DEVICE_TOKENS` | empty | comma-separated bearer tokens |
| `ADMIN_TOKENS` | empty | bearer tokens that can also manage people, cards and tokens; a device token cannot |
| `TOKENS_FILE` | `$STATE_DIRECTORY/tokens.json` | where the tokens managed through `/api/tokens` live; without it and without a systemd state directory none can be created |
| `AUTH_USER` / `AUTH_PASS` | empty | HTTP basic auth, required unless `LISTEN` is loopback |
| `TRUSTED_PROXIES` | empty | addresses or CIDRs whose `X-Forwarded-For` is believed |
| `DEVICES` | the doorbell only | JSON list of `{"id","name","kind","camera","stream"}`; `kind` is `doorbell` or `camera` |
| `ENTITY_CAMERA` | `camera.doorbell` | camera entity |
| `ENTITY_CALL_STATE` | `sensor.videoportero_call_state_2` | fallback call sensor |
| `ENTITY_RELAY` | `switch.videoportero_door_1_relay` | door relay |
| `ENTITY_BUTTON_ANSWER` / `_HANGUP` / `_REJECT` | `button.videoportero_*_call` | Home Assistant buttons, used when no `DOORBELL_URL` is set |
| `WIBOX_URL` | empty | wibox-daemon base URL (`http://<haos>:8087`); turns this server into a Fermax Wi-Box door |
| `WIBOX_TOKEN` / `WIBOX_TOKEN_FILE` | required with `WIBOX_URL` | wibox-daemon `api_token`; it never leaves this server |
| `WIBOX_DEVICE` | the daemon's own | Wi-Box device id, when the daemon knows more than one |
| `WIBOX_SNAPSHOT_FILE` | empty | where to keep the last real picture across restarts |

### Managed tokens

Admins create, rename, rescope, expire and revoke bearer tokens through
`/api/tokens` without touching the config or restarting. They live in
`TOKENS_FILE` (by default `tokens.json` in the systemd `StateDirectory`),
written atomically with mode 0600. Only the sha256 of each token is stored; the
token itself is returned once, by `POST`. `DEVICE_TOKENS` and `ADMIN_TOKENS`
keep working as before and are listed read-only. A managed token is never admin.

A token has one of two scopes:

- `full`: everything a device token can do.
- `open`: state, capabilities, events, devices, snapshots, `/api/info` and the
  `open` action (`open_when_awake` on a Wi-Box door). Live video, listening,
  talking, history, alerts, answering, door modes and settings answer `403`
  with `code: "scope"`, and `/api/capabilities` only lists `ring`, `open`,
  `door_state` and `wake`.

Expired and revoked tokens get `401` and count as failed logins. The last use
and client address of each token are kept in memory and written at most once a
minute and on shutdown.

### Fermax Wi-Box door

With `WIBOX_URL` set, the server speaks to [wibox-daemon](https://github.com/gnacho/wibox-daemon)
instead of a Hikvision station or Home Assistant. Run one server per door: the
app treats each server as one door with its own capabilities.

- `/api/state` stays `idle` (the daemon cannot tell a ring) and adds
  `wibox: {awake, checked_at, cloud_ok, live, opening, last_open, image_at}`.
  `awake` is the vendor cloud's last check, so it can lag by minutes.
- `open` opens only if the doorbell is awake and answers `409 asleep` otherwise.
  `open_when_awake` answers `202` and waits in the background (up to six minutes)
  for the doorbell to wake; `opening` and `last_open` report it.
- The picture is taken from the daemon only while a video session is up (it
  serves a placeholder otherwise) and the last real one is kept, with its time
  in `X-Image-At`.
- Live video goes through go2rtc like the Hikvision: give it a stream pointing
  at the add-on's RTSP (`rtsp://<user>:<pass>@<haos>:8556/wibox`) and set
  `STREAM` to its name.
- Capabilities: `open`, `wake`, `video`, `listen`. No ring, talk, cards or log.

With a doorbell configured, the door is opened on the device itself
(`PUT /ISAPI/AccessControl/RemoteControl/door/1`), which owns the unlock window.
Nothing else is needed, and a restart cannot leave the door unlocked.

Without one, the Home Assistant relay is pulsed instead: on for 700 ms, then
off. The turn off is retried, and a relay found on at startup is closed, so a
restart inside the pulse window cannot leave the door unlocked.

The service refuses to start without `AUTH_PASS` when `LISTEN` is not a loopback
address, so a missing password cannot publish the door opener.

Failed logins are counted per client: ten within five minutes and that address
gets `429` for fifteen minutes, the real password included. Failures are logged
with the address, at most one line per address per window plus the one that
announces the block, so a phone looping on a revoked token cannot flood the
journal. Behind a proxy, set `TRUSTED_PROXIES`: without it every request carries
the proxy's address and one guesser would lock out the whole house.

`X-Forwarded-For` is read only on connections from those proxies, and the list
is walked from the right, skipping trusted entries and stopping at the first
that is not one. List every hop your chain adds, loopback included when a tunnel
terminates TLS locally: miss one and the block lands on the hop instead of the
client, which is every remote user at once. Anything to the left of the first
untrusted entry is ignored, so a client cannot claim an address by sending its
own header.

Requests a browser sends on behalf of another site are refused with `403`
before they reach the doorbell: a hostile page cannot post to `/api/action`
with the credentials the browser has cached. Apps that send no `Origin` or
`Sec-Fetch-Site` header are unaffected. Every response also carries a content
security policy with `frame-ancestors 'none'` and `X-Frame-Options: DENY`, so
the page cannot be framed and its open button clickjacked.

## Public exposure

The reference deployment publishes this backend through the home FRP chain
without opening router ports:

```
Internet -> <domain> (edge Caddy, Let's Encrypt)
  -> 127.0.0.1:8280 (frps)
  -> frpc-portero.service on the LAN proxy host
  -> <lan-host>:8098
```

Two gotchas found in production:

- WebSocket upgrades only work over HTTP/1.1 on this chain; HTTP/2 clients get a
  400. That is why call events use SSE instead of a WebSocket.
- frpc runs as its own unit so the other home tunnels are never restarted when
  this proxy changes.

## Build and test

```sh
make build
go test ./...
```

## Deploy

`deploy/portero.service` is a hardened systemd unit. Copy the binary to
`/usr/local/bin/portero`, the config to `/etc/portero/portero.conf` (mode 0640)
and the unit to `/etc/systemd/system/`. The unit's `StateDirectory=portero`
gives managed tokens a home in `/var/lib/portero`.

## Android app

[gnacho/portero-android](https://github.com/gnacho/portero-android): incoming-call
screen, video, actions and microphone over one HTTPS connection.

## License

[AGPL-3.0](LICENSE), the same license as the Android client. If you run a
modified version of this server for other people, they are entitled to its
source.
