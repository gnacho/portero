package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testGuard(t *testing.T, trusted string) *authGuard {
	t.Helper()
	proxies, err := parseTrustedProxies(trusted)
	if err != nil {
		t.Fatalf("parseTrustedProxies(%q) = %v", trusted, err)
	}
	return newAuthGuard(slog.New(slog.NewTextHandler(io.Discard, nil)), proxies,
		3, time.Minute, 10*time.Minute)
}

func TestAuthGuardClientIP(t *testing.T) {
	cases := []struct {
		name      string
		trusted   string
		remote    string
		forwarded string
		want      string
	}{
		{"no proxy configured", "", "203.0.113.9:40000", "198.51.100.7", "203.0.113.9"},
		{"untrusted sender forging the header", "192.168.1.201",
			"203.0.113.9:40000", "198.51.100.7", "203.0.113.9"},
		{"trusted proxy", "192.168.1.201", "192.168.1.201:51000", "203.0.113.9", "203.0.113.9"},
		{"trusted proxy, no header", "192.168.1.201", "192.168.1.201:51000", "", "192.168.1.201"},
		// The proxy appends the address that connected to it, so a client that
		// sends its own X-Forwarded-For only pushes junk in front of the real
		// one. Taking the first entry would let it rotate identity per request
		// and dodge the block entirely.
		{"client prepends junk", "192.168.1.201", "192.168.1.201:51000",
			"10.0.0.1, 8.8.8.8, 203.0.113.9", "203.0.113.9"},
		{"garbage in the header", "192.168.1.201", "192.168.1.201:51000",
			"not-an-ip", "192.168.1.201"},
		// The deployed chain: TLS terminates locally in front of frps, so frps
		// appends 127.0.0.1 after the real client. Taking the last entry made
		// loopback the client for every remote user at once.
		{"tunnel hop after the client", "192.168.1.201,127.0.0.1",
			"192.168.1.201:51000", "79.117.128.141, 127.0.0.1", "79.117.128.141"},
		{"several trusted hops", "192.168.1.0/24,127.0.0.1",
			"192.168.1.201:51000", "203.0.113.9, 127.0.0.1, 192.168.1.5", "203.0.113.9"},
		// Forging still gets nowhere: junk to the left of our own hops is never
		// reached, because the walk stops at the first untrusted entry.
		{"forged address behind the tunnel hop", "192.168.1.201,127.0.0.1",
			"192.168.1.201:51000", "8.8.8.8, 79.117.128.141, 127.0.0.1", "79.117.128.141"},
		{"every hop is ours", "192.168.1.0/24,127.0.0.1",
			"192.168.1.201:51000", "127.0.0.1, 192.168.1.5", "192.168.1.201"},
		{"malformed entry breaks the chain", "192.168.1.201,127.0.0.1",
			"192.168.1.201:51000", "203.0.113.9, nonsense, 127.0.0.1", "192.168.1.201"},
		{"cidr range", "192.168.1.0/24", "192.168.1.77:51000", "203.0.113.9", "203.0.113.9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := testGuard(t, tc.trusted)
			r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
			r.RemoteAddr = tc.remote
			if tc.forwarded != "" {
				r.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			if got := g.clientIP(r); got != tc.want {
				t.Errorf("clientIP() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestAuthGuardBlocksAfterTheLimit(t *testing.T) {
	g := testGuard(t, "")
	now := time.Now()
	g.nowFn = func() time.Time { return now }

	for i := 0; i < 2; i++ {
		g.fail("203.0.113.9", "/api/state", true)
		if blocked, _ := g.blocked("203.0.113.9"); blocked {
			t.Fatalf("blocked after %d failures, limit is 3", i+1)
		}
	}
	g.fail("203.0.113.9", "/api/state", true)
	blocked, left := g.blocked("203.0.113.9")
	if !blocked {
		t.Fatal("not blocked after reaching the limit")
	}
	if left <= 9*time.Minute {
		t.Errorf("block has %v left, want about 10m", left)
	}

	// Another address is unaffected: one guesser must not lock out the house.
	if blocked, _ := g.blocked("203.0.113.10"); blocked {
		t.Error("an unrelated address was blocked too")
	}

	now = now.Add(11 * time.Minute)
	if blocked, _ := g.blocked("203.0.113.9"); blocked {
		t.Error("still blocked after the block expired")
	}
}

func TestAuthGuardForgetsOldFailuresAndSuccesses(t *testing.T) {
	g := testGuard(t, "")
	now := time.Now()
	g.nowFn = func() time.Time { return now }

	// Spread over more than the window: a wrong password now and then is a
	// person, not an attack.
	for i := 0; i < 5; i++ {
		g.fail("203.0.113.9", "/api/state", true)
		now = now.Add(2 * time.Minute)
		if blocked, _ := g.blocked("203.0.113.9"); blocked {
			t.Fatalf("blocked by failures %v apart, window is 1m", 2*time.Minute)
		}
	}

	g.fail("203.0.113.9", "/api/state", true)
	g.fail("203.0.113.9", "/api/state", true)
	g.succeed("203.0.113.9", true)
	g.fail("203.0.113.9", "/api/state", true)
	if blocked, _ := g.blocked("203.0.113.9"); blocked {
		t.Error("a successful login did not clear the earlier failures")
	}
}

// The journal must survive a phone looping on a stale token: one line per
// address per window, plus the one announcing the block.
func TestAuthGuardLogsAreRateLimited(t *testing.T) {
	var sink strings.Builder
	proxies, _ := parseTrustedProxies("")
	g := newAuthGuard(slog.New(slog.NewTextHandler(&sink, nil)), proxies,
		50, time.Minute, 10*time.Minute)
	now := time.Now()
	g.nowFn = func() time.Time { return now }

	for i := 0; i < 40; i++ {
		g.fail("203.0.113.9", "/api/state", true)
	}
	if lines := strings.Count(sink.String(), "failed login"); lines != 1 {
		t.Errorf("40 failures logged %d lines, want 1", lines)
	}

	now = now.Add(2 * time.Minute)
	g.fail("203.0.113.9", "/api/state", true)
	if lines := strings.Count(sink.String(), "failed login"); lines != 2 {
		t.Errorf("after the window a failure logged %d lines in total, want 2", lines)
	}
	if !strings.Contains(sink.String(), "suppressed=") {
		t.Error("the log does not say how many failures it swallowed")
	}
}

func TestWithAuthRefusesAfterTooManyFailures(t *testing.T) {
	a := &app{
		cfg:   config{authUser: "nacho", authPass: "secret"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		guard: testGuard(t, ""),
	}
	handler := a.withAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	call := func(user, pass string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
		r.RemoteAddr = "203.0.113.9:40000"
		r.SetBasicAuth(user, pass)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	for i := 0; i < 3; i++ {
		if got := call("nacho", "wrong").Code; got != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", i+1, got)
		}
	}
	// Even the real password is refused now: that is the point, the door is
	// closed to this address until the block expires.
	res := call("nacho", "secret")
	if res.Code != http.StatusTooManyRequests {
		t.Errorf("after the limit = %d, want 429", res.Code)
	}
	if res.Header().Get("Retry-After") == "" {
		t.Error("429 without Retry-After: the client cannot tell how long to wait")
	}

	// healthz stays open, it is what the deployment checks.
	r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	r.RemoteAddr = "203.0.113.9:40000"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Errorf("healthz while blocked = %d, want 200", w.Code)
	}
}

// A browser opening the page sends its first requests without credentials and
// waits for the challenge. Those must get the challenge, and must neither count
// towards a block nor reach the journal as failed logins.
func TestWithAuthIgnoresRequestsWithoutCredentials(t *testing.T) {
	var logged bytes.Buffer
	a := &app{
		cfg:   config{authUser: "nacho", authPass: "secret"},
		log:   slog.New(slog.NewTextHandler(&logged, nil)),
		guard: newAuthGuard(slog.New(slog.NewTextHandler(&logged, nil)), nil, 3, time.Minute, time.Minute),
	}
	handler := a.withAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	call := func(auth func(*http.Request)) int {
		r := httptest.NewRequest(http.MethodGet, "/styles.css", nil)
		r.RemoteAddr = "203.0.113.9:40000"
		if auth != nil {
			auth(r)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
			t.Fatal("401 without a challenge: the browser would never ask")
		}
		return w.Code
	}

	for i := range 10 {
		if got := call(nil); got != http.StatusUnauthorized {
			t.Fatalf("anonymous request %d = %d, want 401", i+1, got)
		}
	}
	if logged.Len() != 0 {
		t.Fatalf("anonymous requests were logged:\n%s", logged.String())
	}
	if got := call(func(r *http.Request) { r.SetBasicAuth("nacho", "secret") }); got != http.StatusOK {
		t.Fatalf("real password after anonymous requests = %d, want 200", got)
	}

	// Wrong credentials still count, a bearer as much as a password.
	call(func(r *http.Request) { r.SetBasicAuth("nacho", "wrong") })
	call(func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") })
	call(func(r *http.Request) { r.SetBasicAuth("nacho", "wrong") })
	if got := call(func(r *http.Request) { r.SetBasicAuth("nacho", "secret") }); got != http.StatusTooManyRequests {
		t.Fatalf("after three wrong credentials = %d, want 429", got)
	}
	if !strings.Contains(logged.String(), "failed login") {
		t.Fatalf("wrong credentials were not logged:\n%s", logged.String())
	}
}

// A good token forgets refused tokens from its address, never wrong passwords.
func TestAuthGuardTokenKeepsPasswordFailures(t *testing.T) {
	g := testGuard(t, "")
	const ip = "203.0.113.9"
	for range 5 {
		g.fail(ip, "/api/state", false)
		g.fail(ip, "/api/state", false)
		g.succeed(ip, false)
	}
	if blocked, _ := g.blocked(ip); blocked {
		t.Fatal("blocked by refused tokens a good one had cleared")
	}
	for range 3 {
		g.fail(ip, "/", true)
		g.succeed(ip, false)
	}
	if blocked, _ := g.blocked(ip); !blocked {
		t.Fatal("a good token cleared the wrong passwords")
	}
}

func TestPasswordFailuresAddUpBetweenTokenRequests(t *testing.T) {
	a, _ := tokenApp(t)
	a.guard = newAuthGuard(a.log, nil, 10, time.Minute, time.Minute)
	v := createToken(t, a, `{"name":"Phone","scope":"open"}`)
	h := a.handler()
	for range 100 {
		r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
		r.SetBasicAuth("admin", "wrong")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code == http.StatusTooManyRequests {
			return
		}
		call(a, http.MethodGet, "/api/capabilities", v.Token, "")
	}
	t.Fatal("never blocked")
}
