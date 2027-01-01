package main

import (
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// authGuard throttles and records failed authentication. The service opens a
// street door and is published on the internet, where constant-time comparison
// only buys so much: before this, a hundred wrong passwords took 408 ms and left
// no trace in the journal at all.
type authGuard struct {
	log      *slog.Logger
	limit    int
	window   time.Duration
	block    time.Duration
	trusted  []*net.IPNet
	nowFn    func() time.Time
	mu       sync.Mutex
	failures map[string]*authRecord
}

type authRecord struct {
	count      int
	passwords  int // how many of count were passwords
	first      time.Time
	blockedAt  time.Time
	lastLogged time.Time
	quiet      int
}

func newAuthGuard(log *slog.Logger, trusted []*net.IPNet, limit int, window, block time.Duration) *authGuard {
	return &authGuard{
		log:      log,
		limit:    limit,
		window:   window,
		block:    block,
		trusted:  trusted,
		nowFn:    time.Now,
		failures: make(map[string]*authRecord),
	}
}

func (g *authGuard) now() time.Time {
	if g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
}

// clientIP is the address to hold responsible. Everything arrives through a
// reverse proxy here, so RemoteAddr is the proxy for every request and limiting
// on it would lock out every user at once on the first guesser.
//
// The forwarded header is only read when the connection itself comes from a
// configured proxy, and then the list is walked from the right, skipping
// entries that are themselves trusted proxies and stopping at the first that is
// not. Each proxy appends the address that connected to it, so everything a
// client sent of its own accord sits to the left of the entries our own
// infrastructure added: reading right to left cannot be steered from outside,
// while taking the leftmost entry would let a client claim any address it likes.
//
// Skipping rather than taking the last entry matters with a chain. Here the
// tunnel terminates TLS locally in front of frps, so frps appends 127.0.0.1
// after the real client and a blind last-entry read holds loopback responsible
// for every remote user at once.
func (g *authGuard) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil || !g.isTrusted(ip) {
		return host
	}
	forwarded := r.Header.Get("X-Forwarded-For")
	if forwarded == "" {
		return host
	}
	parts := strings.Split(forwarded, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		candidate := strings.TrimSpace(parts[i])
		parsed := net.ParseIP(candidate)
		if parsed == nil {
			// A malformed entry breaks the chain of custody: nothing to its
			// left can be attributed to a proxy we trust.
			return host
		}
		if g.isTrusted(parsed) {
			continue
		}
		return candidate
	}
	// Every hop was one of ours, which happens on a LAN request that went
	// through the proxy. The connection address is the honest answer.
	return host
}

func (g *authGuard) isTrusted(ip net.IP) bool {
	for _, netw := range g.trusted {
		if netw.Contains(ip) {
			return true
		}
	}
	return false
}

// blocked reports whether an address is serving out a block, and for how long.
func (g *authGuard) blocked(ip string) (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rec, ok := g.failures[ip]
	if !ok || rec.blockedAt.IsZero() {
		return false, 0
	}
	left := g.block - g.now().Sub(rec.blockedAt)
	if left <= 0 {
		delete(g.failures, ip)
		return false, 0
	}
	return true, left
}

// fail records one failed attempt and reports whether the address has just run
// out of attempts. password is false for a refused token.
func (g *authGuard) fail(ip, path string, password bool) {
	g.mu.Lock()
	now := g.now()
	rec, ok := g.failures[ip]
	if !ok || now.Sub(rec.first) > g.window {
		// Attempts start over, but what the log already swallowed does not:
		// carrying it across means the next line can still say how much went
		// unreported instead of quietly losing the count.
		fresh := &authRecord{first: now}
		if ok {
			fresh.quiet = rec.quiet
			fresh.lastLogged = rec.lastLogged
		}
		rec = fresh
		g.failures[ip] = rec
	}
	rec.count++
	if password {
		rec.passwords++
	}
	justBlocked := rec.count >= g.limit && rec.blockedAt.IsZero()
	if justBlocked {
		rec.blockedAt = now
	}
	// One line per address per window at most, plus the one that announces the
	// block. A phone looping on a stale token must not be able to flood the
	// journal, and neither must a wordlist.
	count, quiet := rec.count, rec.quiet
	report := justBlocked || rec.lastLogged.IsZero() || now.Sub(rec.lastLogged) > g.window
	if report {
		rec.lastLogged = now
		rec.quiet = 0
	} else {
		rec.quiet++
	}
	g.sweepLocked(now)
	g.mu.Unlock()

	if !report {
		return
	}
	attrs := []any{"client", ip, "path", path, "failures", count}
	if quiet > 0 {
		attrs = append(attrs, "suppressed", quiet)
	}
	if justBlocked {
		g.log.Warn("too many failed logins, blocking", append(attrs, "block_for", g.block)...)
		return
	}
	g.log.Warn("failed login", attrs...)
}

// succeed forgets the failures of an address. A good token only forgets refused
// tokens: a phone that works says nothing about who is typing passwords behind
// the same address.
func (g *authGuard) succeed(ip string, password bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if rec, ok := g.failures[ip]; ok && !password && rec.passwords > 0 {
		rec.count = rec.passwords
		return
	}
	delete(g.failures, ip)
}

// sweepLocked drops records nobody is going to look at again, so a long run of
// addresses cannot grow the map without bound.
func (g *authGuard) sweepLocked(now time.Time) {
	if len(g.failures) < 1024 {
		return
	}
	for ip, rec := range g.failures {
		expired := now.Sub(rec.first) > g.window
		if !rec.blockedAt.IsZero() {
			expired = now.Sub(rec.blockedAt) > g.block
		}
		if expired {
			delete(g.failures, ip)
		}
	}
}

// parseTrustedProxies reads a comma separated list of addresses or CIDRs. A bare
// address becomes a single-host network.
func parseTrustedProxies(raw string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, netw, err := net.ParseCIDR(part); err == nil {
			out = append(out, netw)
			continue
		}
		ip := net.ParseIP(part)
		if ip == nil {
			return nil, &net.ParseError{Type: "trusted proxy", Text: part}
		}
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		out = append(out, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	return out, nil
}
