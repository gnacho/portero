# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- Managed device tokens: admins create, rename, rescope, expire and revoke
  bearer tokens through `/api/tokens`, stored hashed in `TOKENS_FILE`. A token
  can be limited to the `open` scope (see the door and open it), and
  `/api/capabilities` now reports the caller's `scope`. Env tokens and basic
  auth are unchanged. (#95)

### Changed

- The event streams send their keepalive comment every minute instead of every
  twenty seconds, and restart the timer on every event, so a busy stream sends
  no comment at all. Twenty seconds on two streams meant a packet every ten
  seconds, which kept a phone's radio awake on mobile data all day. (#100)

### Added

- A Hikvision station keeps being polled with no client listening, so a ring
  with a deaf phone is logged as `ring with no listener` (WARN) instead of
  leaving no trace; `/api/state` reports `listeners` and `last_listener_at` for
  monitors. (#99)
- `/api/stream` sends call state changes (`event: state`) and doorbell alerts
  (`event: alert`) in a single event stream, so a phone needs one connection
  and one keepalive instead of two. Alert events obey the same rule as
  `/api/alerts`: full-scope tokens only. `/api/events` and `/api/alerts` are
  unchanged for phones that predate it. (#102)

## [0.1.1] - 2026-12-23

### Security

- Refuse state-changing requests a browser sends on behalf of another site, and
  forbid framing the page. A `text/plain` form on a hostile page could open the
  door with the Basic credentials the browser had cached. Advisory
  GHSA-5whr-m574-w98w. (#64)

### Fixed

- The page rings only for `ringing`: it no longer beeps through an answered
  call, and a refused Home Assistant token no longer reads as an incoming call.
  (#59, #65)
- Requests without credentials no longer count as failed logins. (#61, #67)
- Device thumbnails skip Home Assistant when there is no token or it has been
  refused. (#62, #68)

### Changed

- `/api/state` and the event hub share one poll. (#60, #66)
- The `ENTITY_CAMERA` default is now `camera.doorbell`. (#63, #69)
- Building from source needs Go 1.25.

### Documentation

- README covers `/api/devices`, `DEVICES`, the go2rtc credentials and the button
  fallbacks; adds `SECURITY.md`. (#63, #69)

## [0.1.0] - 2026-12-19

First tagged release.

[0.1.1]: https://github.com/gnacho/portero/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/gnacho/portero/releases/tag/v0.1.0
