// Command portero serves a single-page web doorbell on top of Home Assistant
// and go2rtc. It proxies the WebRTC stream and the Home Assistant REST API so
// the browser never sees the long-lived token and no CORS setup is needed.
package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web
var embeddedWeb embed.FS

var version = "dev"

// relayOffAttempts is how many times the relay turn off is retried before
// giving up and logging the failure.
const relayOffAttempts = 3

// haRetryAfter is how long Home Assistant stays parked after refusing the
// token. Long enough that a revoked token stops costing a request per second,
// short enough that pasting a new one in the config is noticed without a
// restart.
const haRetryAfter = 5 * time.Minute

type config struct {
	listen     string
	haURL      string
	haToken    string
	go2rtcURL  string
	go2rtcUser string
	go2rtcPass string
	stream     string
	authUser   string
	authPass   string
	tokens     []string
	// adminTokens may also manage people and cards on the door station.
	adminTokens []string
	doorURL     string
	devicesRaw  string
	talkMax     time.Duration
	doorUser    string
	doorPass    string
	camera      string
	callState   string
	relay       string
	btnAnswer   string
	btnHangup   string
	btnReject   string
	openPulse   time.Duration
	pollTimout  time.Duration
	proxies     []*net.IPNet
	authLimit   int
	authWindow  time.Duration
	authBlock   time.Duration
	// A Fermax Wi-Box door is served through wibox-daemon when wiboxURL is set.
	wiboxURL      string
	wiboxToken    string
	wiboxDevice   string
	wiboxSnapFile string
	// tokensFile keeps the tokens managed through /api/tokens.
	tokensFile string
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func (c config) doorbellConfigured() bool {
	return c.doorURL != "" && c.doorUser != "" && c.doorPass != ""
}

func loadConfig() (config, error) {
	c := config{
		listen:        env("LISTEN", ":8098"),
		haURL:         strings.TrimRight(env("HA_URL", "http://127.0.0.1:8123"), "/"),
		haToken:       os.Getenv("HA_TOKEN"),
		go2rtcURL:     strings.TrimRight(env("GO2RTC_URL", "http://127.0.0.1:1984"), "/"),
		go2rtcUser:    os.Getenv("GO2RTC_USER"),
		go2rtcPass:    os.Getenv("GO2RTC_PASS"),
		stream:        env("STREAM", "hikvision-doorbell"),
		authUser:      os.Getenv("AUTH_USER"),
		authPass:      os.Getenv("AUTH_PASS"),
		tokens:        splitTokens(os.Getenv("DEVICE_TOKENS")),
		adminTokens:   splitTokens(os.Getenv("ADMIN_TOKENS")),
		doorURL:       strings.TrimRight(env("DOORBELL_URL", ""), "/"),
		devicesRaw:    os.Getenv("DEVICES"),
		talkMax:       120 * time.Second,
		authLimit:     10,
		authWindow:    5 * time.Minute,
		authBlock:     15 * time.Minute,
		doorUser:      os.Getenv("DOORBELL_USER"),
		doorPass:      os.Getenv("DOORBELL_PASS"),
		camera:        env("ENTITY_CAMERA", "camera.doorbell"),
		callState:     env("ENTITY_CALL_STATE", "sensor.videoportero_call_state_2"),
		relay:         env("ENTITY_RELAY", "switch.videoportero_door_1_relay"),
		btnAnswer:     env("ENTITY_BUTTON_ANSWER", "button.videoportero_answer_call"),
		btnHangup:     env("ENTITY_BUTTON_HANGUP", "button.videoportero_hangup_call"),
		btnReject:     env("ENTITY_BUTTON_REJECT", "button.videoportero_reject_call"),
		wiboxURL:      strings.TrimRight(env("WIBOX_URL", ""), "/"),
		wiboxToken:    os.Getenv("WIBOX_TOKEN"),
		wiboxDevice:   os.Getenv("WIBOX_DEVICE"),
		wiboxSnapFile: os.Getenv("WIBOX_SNAPSHOT_FILE"),
		tokensFile:    tokensPath(),
		openPulse:     700 * time.Millisecond,
		pollTimout:    8 * time.Second,
	}
	if c.haToken == "" {
		if path := os.Getenv("HA_TOKEN_FILE"); path != "" {
			raw, err := os.ReadFile(path)
			if err != nil {
				return c, fmt.Errorf("read HA_TOKEN_FILE: %w", err)
			}
			c.haToken = strings.TrimSpace(string(raw))
		}
	}
	if path := os.Getenv("WIBOX_TOKEN_FILE"); c.wiboxToken == "" && path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return c, fmt.Errorf("read WIBOX_TOKEN_FILE: %w", err)
		}
		c.wiboxToken = strings.TrimSpace(string(raw))
	}
	if c.wiboxURL != "" {
		if c.wiboxToken == "" {
			return c, errors.New("WIBOX_TOKEN or WIBOX_TOKEN_FILE is required with WIBOX_URL")
		}
		if _, err := url.Parse(c.wiboxURL); err != nil {
			return c, fmt.Errorf("WIBOX_URL: %w", err)
		}
	}
	// With a doorbell reachable over ISAPI nothing needs Home Assistant: call
	// status, answering and the door itself all go straight to the device. A
	// Wi-Box door goes through wibox-daemon, so it does not need it either.
	if c.haToken == "" && !c.doorbellConfigured() && c.wiboxURL == "" {
		return c, errors.New("HA_TOKEN or HA_TOKEN_FILE is required without DOORBELL_URL or WIBOX_URL")
	}
	if _, err := url.Parse(c.haURL); err != nil {
		return c, fmt.Errorf("bad HA_URL: %w", err)
	}
	if _, err := url.Parse(c.go2rtcURL); err != nil {
		return c, fmt.Errorf("bad GO2RTC_URL: %w", err)
	}
	// Everything public arrives through a reverse proxy, so without this the
	// client address is the proxy for every request and blocking one guesser
	// would block everybody. Unset means trust nobody and use the connection
	// address, which is correct for a LAN-only deployment.
	proxies, err := parseTrustedProxies(os.Getenv("TRUSTED_PROXIES"))
	if err != nil {
		return c, fmt.Errorf("bad TRUSTED_PROXIES: %w", err)
	}
	c.proxies = proxies
	return c, nil
}

func splitTokens(raw string) []string {
	out := make([]string, 0, 4)
	for _, part := range strings.Split(raw, ",") {
		if token := strings.TrimSpace(part); token != "" {
			out = append(out, token)
		}
	}
	return out
}

type app struct {
	cfg     config
	log     *slog.Logger
	client  *http.Client
	whep    *httputil.ReverseProxy
	snap    *httputil.ReverseProxy
	media   *httputil.ReverseProxy
	bell    *doorbellClient
	wibox   *wiboxClient
	alerts  *alertHub
	guard   *authGuard
	tokens  *tokenStore
	devices []Device
	streams map[string]bool

	// closing is closed when the server starts shutting down, so the
	// long-lived responses (SSE, video) end at once instead of holding up
	// srv.Shutdown until its deadline (#93).
	closing   chan struct{}
	closeOnce sync.Once

	errMu      sync.Mutex
	lastErrors string
	hub        *stateHub
	detail     bellDetail
	haAuth     haAuthState

	// stateMu serialises polls and guards the last result, so concurrent
	// callers share one round of requests to the doorbell.
	stateMu sync.Mutex
	stateAt time.Time
	stateV  stateResponse
}

// stateTTL is how long a poll answers for. Just under the hub interval, so the
// hub always asks afresh and /api/state requests in between reuse its result:
// a ring still shows within a second, and the doorbell sees one digest
// handshake per second however many pages and apps are open.
const stateTTL = 900 * time.Millisecond

// errHAUnauthorized marks a token Home Assistant refuses. A 401 is not
// transient: retrying it once per second will never succeed, it just fills
// errors[] forever and paints a warning the user cannot act on from the page.
var errHAUnauthorized = errors.New("home assistant rejected the token")

// haAuthState parks Home Assistant after a 401 and lets it back in after
// haRetryAfter, so replacing the token does not need a restart.
type haAuthState struct {
	mu         sync.Mutex
	rejectedAt time.Time
}

func (s *haAuthState) reject(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := s.rejectedAt.IsZero()
	s.rejectedAt = now
	return first
}

func (s *haAuthState) accept() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectedAt = time.Time{}
}

func (s *haAuthState) allowed(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejectedAt.IsZero() || now.Sub(s.rejectedAt) >= haRetryAfter
}

// listensOnLoopback reports whether the address only accepts local clients.
// An empty host (":8098") binds every interface, so it is not loopback.
func listensOnLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func newApp(cfg config, log *slog.Logger) (*app, error) {
	if cfg.authPass == "" && !listensOnLoopback(cfg.listen) {
		return nil, fmt.Errorf("AUTH_PASS is required to listen on %q, which is not loopback", cfg.listen)
	}
	transport := &http.Transport{
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	a := &app{
		cfg:     cfg,
		log:     log,
		client:  &http.Client{Timeout: 10 * time.Second, Transport: transport},
		closing: make(chan struct{}),
	}

	whepTarget, err := url.Parse(cfg.go2rtcURL + "/api/webrtc")
	if err != nil {
		return nil, err
	}
	a.whep = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = whepTarget.Scheme
			r.Out.URL.Host = whepTarget.Host
			r.Out.URL.Path = whepTarget.Path
			r.Out.URL.RawQuery = url.Values{"src": {cfg.stream}}.Encode()
			r.Out.Host = whepTarget.Host
			a.useOwnCredentials(r)
		},
		Transport:      transport,
		FlushInterval:  100 * time.Millisecond,
		ModifyResponse: watchUpstreamAuth(log, "whep", nil),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Error("whep proxy", "err", err)
			http.Error(w, "stream unavailable", http.StatusBadGateway)
		},
	}

	snapTarget, err := url.Parse(cfg.go2rtcURL + "/api/frame.jpeg")
	if err != nil {
		return nil, err
	}
	mediaTarget, err := url.Parse(cfg.go2rtcURL)
	if err != nil {
		return nil, err
	}
	a.media = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = mediaTarget.Scheme
			r.Out.URL.Host = mediaTarget.Host
			r.Out.URL.Path = strings.TrimPrefix(r.In.URL.Path, "/go2rtc")
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			r.Out.Host = mediaTarget.Host
			a.useOwnCredentials(r)
		},
		Transport:      transport,
		ModifyResponse: watchUpstreamAuth(log, "media", rewriteMediaRedirect(log)),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Error("media proxy", "err", err)
			http.Error(w, "media unavailable", http.StatusBadGateway)
		},
	}

	// One proxy for every still frame, device or not. The stream is chosen by
	// the handler and arrives in the query already, so nothing a caller sends
	// reaches go2rtc: not the stream name, and not the credentials.
	a.snap = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = snapTarget.Scheme
			r.Out.URL.Host = snapTarget.Host
			r.Out.URL.Path = snapTarget.Path
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			r.Out.Host = snapTarget.Host
			a.useOwnCredentials(r)
		},
		Transport:      transport,
		ModifyResponse: watchUpstreamAuth(log, "snap", nil),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "snapshot unavailable", http.StatusBadGateway)
		},
	}
	devices, err := parseDevices(cfg.devicesRaw, cfg.camera, cfg.stream)
	if err != nil {
		return nil, err
	}
	a.devices = devices
	a.streams = map[string]bool{}
	if cfg.stream != "" {
		a.streams[cfg.stream] = true
	}
	for _, d := range devices {
		if d.Stream != "" {
			a.streams[d.Stream] = true
		}
	}
	log.Info("devices", "count", len(devices), "streams", len(a.streams))

	if cfg.wiboxURL != "" {
		a.wibox = newWiboxClient(cfg.wiboxURL, cfg.wiboxToken, cfg.wiboxDevice, cfg.wiboxSnapFile, transport, log)
		log.Info("Fermax Wi-Box door through wibox-daemon", "url", cfg.wiboxURL)
	} else if cfg.doorbellConfigured() {
		a.bell = newDoorbellClient(cfg.doorURL, cfg.doorUser, cfg.doorPass)
		a.alerts = newAlertHub(log, a.bell)
		log.Info("call status from the doorbell", "url", cfg.doorURL)
	} else {
		log.Info("call status from Home Assistant", "entity", cfg.callState)
	}

	a.tokens, err = newTokenStore(cfg.tokensFile, log)
	if err != nil {
		return nil, err
	}
	if a.tokens.enabled() {
		log.Info("managed tokens", "file", cfg.tokensFile, "count", len(a.tokens.list()))
	}

	a.guard = newAuthGuard(log, cfg.proxies, cfg.authLimit, cfg.authWindow, cfg.authBlock)
	if len(cfg.proxies) > 0 {
		log.Info("trusting forwarded client addresses", "proxies", len(cfg.proxies))
	}

	a.hub = newStateHub(log, a.sharedState, time.Second)
	if a.bell != nil {
		// A Hikvision station tells the call state over ISAPI, so polling it is
		// cheap; a ring nobody listens to still leaves a trace (#99).
		a.hub.keepPolling()
	}
	return a, nil
}

func (a *app) handler() http.Handler {
	web, err := fs.Sub(embeddedWeb, "web")
	if err != nil {
		panic(err)
	}
	static := http.FileServer(http.FS(web))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	// Routes left unwrapped are open to every scope; fullScope keeps the rest
	// from tokens that may only open the door.
	full := a.fullScopeFunc
	mux.HandleFunc("GET /api/state", a.handleState)
	mux.HandleFunc("GET /api/capabilities", a.handleCapabilities)
	mux.HandleFunc("GET /api/events", a.handleEvents)
	mux.HandleFunc("GET /api/alerts", full(a.handleAlerts))
	mux.HandleFunc("GET /api/stream", a.handleStream)
	mux.HandleFunc("GET /api/history", full(a.handleHistory))
	mux.HandleFunc("GET /api/devices", a.handleDevices)
	mux.HandleFunc("GET /api/devices/{id}/snapshot.jpg", a.handleDeviceSnapshot)
	mux.HandleFunc("POST /api/action", a.handleAction)
	mux.HandleFunc("GET /api/motion", full(a.handleMotion))
	mux.HandleFunc("PUT /api/motion", full(a.adminOnly(a.handleSetMotion)))
	mux.HandleFunc("GET /api/audio", full(a.handleAudio))
	mux.HandleFunc("PUT /api/audio", full(a.adminOnly(a.handleSetAudio)))
	mux.HandleFunc("GET /api/info", a.handleInfo)
	mux.HandleFunc("GET /api/users", full(a.adminOnly(a.handleListPeople)))
	mux.HandleFunc("POST /api/users", full(a.adminOnly(a.handleAddPerson)))
	mux.HandleFunc("PUT /api/users/{id}", full(a.adminOnly(a.handleModifyPerson)))
	mux.HandleFunc("DELETE /api/users/{id}", full(a.adminOnly(a.handleDeletePerson)))
	mux.HandleFunc("POST /api/users/{id}/cards", full(a.adminOnly(a.handleAddCard)))
	mux.HandleFunc("DELETE /api/cards/{card}", full(a.adminOnly(a.handleDeleteCard)))
	mux.HandleFunc("POST /api/cards/capture", full(a.adminOnly(a.handleCaptureCard)))
	mux.HandleFunc("GET /api/tokens", full(a.adminGate(a.handleListTokens)))
	mux.HandleFunc("POST /api/tokens", full(a.adminGate(a.handleCreateToken)))
	mux.HandleFunc("PATCH /api/tokens/{id}", full(a.adminGate(a.handleUpdateToken)))
	mux.HandleFunc("DELETE /api/tokens/{id}", full(a.adminGate(a.handleRevokeToken)))
	mux.HandleFunc("POST /api/talk", full(a.handleTalk))
	mux.Handle("POST /api/webrtc", a.fullScope(a.whep))
	mux.HandleFunc("GET /api/snapshot.jpg", a.handleSnapshot)
	mux.HandleFunc("GET /go2rtc/", full(a.handleMedia))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			page, err := fs.ReadFile(web, "index.html")
			if err != nil {
				http.Error(w, "missing index", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = w.Write(page)
			return
		}
		static.ServeHTTP(w, r)
	})

	return withSecurityHeaders(sameOriginOnly(a.withAuth(mux)))
}

// pageCSP is the content security policy for everything this service serves.
// The page loads its script, styles and icons from here, plays media from here
// or from a MediaStream, and talks to nothing else. frame-ancestors 'none' is
// the part that matters most: the page carries a button that opens a street
// door, and embedded in someone else's site it can be clickjacked.
const pageCSP = "default-src 'self'; script-src 'self'; style-src 'self'; " +
	"img-src 'self' data: blob:; media-src 'self' blob:; connect-src 'self'; " +
	"worker-src 'self'; manifest-src 'self'; object-src 'none'; base-uri 'none'; " +
	"form-action 'self'; frame-ancestors 'none'"

// withSecurityHeaders sets the headers every response carries, errors and the
// 401 challenge included.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", pageCSP)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// sameOriginOnly refuses state-changing requests a browser sends on behalf of
// another site. Basic credentials are cached by the browser and attached to a
// cross-site form post like any other request, and /api/action reads the body
// as JSON whatever its type, so without this a text/plain form on any page the
// user visits could open the door. Browsers say where a request comes from in
// Sec-Fetch-Site, or failing that in Origin; the Android app sends neither and
// is let through, as are GET, HEAD and OPTIONS.
func sameOriginOnly(next http.Handler) http.Handler {
	guard := http.NewCrossOriginProtection()
	guard.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "Petición rechazada: no viene de esta página",
			"code":  "cross_origin",
		})
	}))
	return guard.Handler(next)
}

func (a *app) withAuth(next http.Handler) http.Handler {
	if a.cfg.authPass == "" {
		a.log.Warn("AUTH_PASS is empty, serving the loopback address without authentication")
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		client := a.guard.clientIP(r)
		if blocked, left := a.guard.blocked(client); blocked {
			w.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
			http.Error(w, "too many failed logins", http.StatusTooManyRequests)
			return
		}
		_, _, password := r.BasicAuth()
		if who, ok := a.authenticate(r, client); ok {
			a.guard.succeed(client, password)
			w.Header().Set("Cache-Control", "no-store")
			next.ServeHTTP(w, withPrincipal(r, who))
			return
		}
		// A request without credentials is not a guess: it is how every
		// browser starts, waiting for the challenge to learn the realm. Only
		// credentials that were presented and refused count and get logged.
		if r.Header.Get("Authorization") != "" {
			a.guard.fail(client, r.URL.Path, password)
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="portero", charset="UTF-8"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

func (a *app) authorized(r *http.Request) bool {
	client := ""
	if a.guard != nil {
		client = a.guard.clientIP(r)
	}
	_, ok := a.authenticate(r, client)
	return ok
}

// authenticate resolves who is calling. Env tokens and basic auth are full,
// admin tokens and basic auth are admin, managed tokens carry their own scope
// and are never admin. A revoked or expired managed token is just unknown.
func (a *app) authenticate(r *http.Request, client string) (principal, bool) {
	if header := r.Header.Get("Authorization"); strings.HasPrefix(header, "Bearer ") {
		token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		for _, want := range a.cfg.adminTokens {
			if subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1 {
				return principal{scope: scopeFull, admin: true}, true
			}
		}
		for _, want := range a.cfg.tokens {
			if subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1 {
				return principal{scope: scopeFull}, true
			}
		}
		if t, ok := a.tokens.lookup(token, client); ok {
			return principal{scope: t.Scope, tokenID: t.ID}, true
		}
		return principal{}, false
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		return principal{}, false
	}
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(a.cfg.authUser)) == 1
	passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(a.cfg.authPass)) == 1
	if userOK && passOK {
		return principal{scope: scopeFull, admin: true}, true
	}
	return principal{}, false
}

type haState struct {
	EntityID   string          `json:"entity_id"`
	State      string          `json:"state"`
	Attributes json.RawMessage `json:"attributes"`
}

func (a *app) haGet(ctx context.Context, entity string) (haState, error) {
	var out haState
	ctx, cancel := context.WithTimeout(ctx, a.cfg.pollTimout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.haURL+"/api/states/"+url.PathEscape(entity), nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.haToken)
	req.Header.Set("Accept", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		if a.haAuth.reject(time.Now()) {
			a.log.Error("home assistant rejected the token, parking it",
				"status", res.Status, "retry_in", haRetryAfter)
		}
		return out, fmt.Errorf("ha %s: %w", entity, errHAUnauthorized)
	}
	if res.StatusCode != http.StatusOK {
		return out, fmt.Errorf("ha %s: %s", entity, res.Status)
	}
	a.haAuth.accept()
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out)
	return out, err
}

// detailGrace is how long a poll waits for the caller and door detail. They are
// extras: a unit slow to answer them must not delay the ring.
const detailGrace = 250 * time.Millisecond

// bellDetail is the last caller and door detail, read at most once at a time.
type bellDetail struct {
	mu      sync.Mutex
	pending chan struct{}
	caller  *callerInfo
	door    *doorStatus
}

// refreshDetail starts a read unless one is still going, and returns a channel
// that closes when it ends. What fails is left out instead of kept stale.
func (a *app) refreshDetail(ctx context.Context) <-chan struct{} {
	d := &a.detail
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending != nil {
		return d.pending
	}
	done := make(chan struct{})
	d.pending = done
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cfg.pollTimout)
		defer cancel()
		var wg sync.WaitGroup
		wg.Go(func() {
			info, err := a.bell.callerInfo(ctx)
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.caller = nil; err == nil {
				d.caller = &info
			}
		})
		wg.Go(func() {
			st, err := a.bell.doorStatus(ctx)
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.door = nil; err == nil {
				d.door = &st
			}
		})
		wg.Wait()
		d.mu.Lock()
		d.pending = nil
		d.mu.Unlock()
		close(done)
	}()
	return done
}

type stateResponse struct {
	Call      string    `json:"call"`
	Camera    string    `json:"camera"`
	Relay     string    `json:"relay"`
	Online    bool      `json:"online"`
	UpdatedAt time.Time `json:"updated_at"`
	Errors    []string  `json:"errors,omitempty"`
	// HAAuth is "unauthorized" while Home Assistant refuses the token, so the
	// page can say what to fix instead of repeating a status code.
	HAAuth string `json:"ha_auth,omitempty"`
	// Caller and Door come from the doorbell itself and are omitted when the
	// unit does not answer them; they are extra detail, not a failing source.
	Caller *callerInfo `json:"caller,omitempty"`
	Door   *doorStatus `json:"door,omitempty"`
	// Wibox is the sleep and open state of a Fermax Wi-Box door.
	Wibox *wiboxState `json:"wibox,omitempty"`
	// Listeners is how many streams are watching and LastListenerAt when one
	// was last seen, so a monitor can alert when the phone goes deaf (#99).
	Listeners      int       `json:"listeners"`
	LastListenerAt time.Time `json:"last_listener_at,omitzero"`
}

func (a *app) fetchState(ctx context.Context) stateResponse {
	var (
		wg                  sync.WaitGroup
		call, camera, relay haState
		errs                = make([]string, 0, 3)
		refused             int
		mu                  sync.Mutex
	)
	fetch := func(entity string, dst *haState) {
		st, err := a.haGet(ctx, entity)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			// A refused token is reported once, as a condition, and not as a
			// failing source: counting it in errors[] made the next poll, which
			// no longer asks, look like a recovery.
			if errors.Is(err, errHAUnauthorized) {
				refused++
				dst.State = "unauthorized"
				return
			}
			errs = append(errs, err.Error())
			dst.State = "unknown"
			return
		}
		*dst = st
	}
	// Home Assistant is skipped with no token at all, and also while a token it
	// already refused is parked: a 401 is not transient, so asking again this
	// second cannot help.
	rejected := a.cfg.haToken != "" && !a.haAuth.allowed(time.Now())
	useHA := a.cfg.haToken != "" && !rejected
	unreachable := "unavailable"
	if rejected {
		unreachable = "unauthorized"
	}
	// Only the sources actually in use are polled, so "online" means the ones
	// we asked, not a fixed three. A poll refused for the credential is not
	// counted either: it never reached a source.
	tasks := 0
	if a.bell != nil || useHA {
		tasks++
	}
	if useHA {
		tasks += 2
	}
	wg.Add(tasks)
	// Caller info and door status are extra detail for the page, not one of
	// the sources online is counted from: they are read alongside the poll,
	// and a unit that refuses them just leaves the two fields out. One that is
	// slow gets the last known detail.
	var detail <-chan struct{}
	if a.bell != nil {
		detail = a.refreshDetail(ctx)
	}
	if a.bell != nil {
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(ctx, a.cfg.pollTimout)
			defer cancel()
			raw, err := a.bell.callStatus(ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, "doorbell: "+err.Error())
				call.State = "unknown"
				return
			}
			call.State = normaliseCall(raw)
		}()
	} else if useHA {
		go func() {
			defer wg.Done()
			fetch(a.cfg.callState, &call)
			// The sensor speaks whatever the integration chose; the clients
			// only know idle, ringing and onCall, same as the doorbell path.
			mu.Lock()
			defer mu.Unlock()
			if call.State != "unknown" && call.State != "unauthorized" {
				call.State = normaliseCall(call.State)
			}
		}()
	} else {
		call.State = unreachable
	}
	// Without a usable token these two would fail on every poll, once a second,
	// and paint a permanent warning on a page that works perfectly well: the
	// video comes from go2rtc and the door from the device.
	if useHA {
		go func() { defer wg.Done(); fetch(a.cfg.camera, &camera) }()
		go func() { defer wg.Done(); fetch(a.cfg.relay, &relay) }()
	} else {
		camera.State, relay.State = unreachable, unreachable
	}
	wg.Wait()
	var caller *callerInfo
	var door *doorStatus
	if detail != nil {
		select {
		case <-detail:
		case <-time.After(detailGrace):
		}
		a.detail.mu.Lock()
		caller, door = a.detail.caller, a.detail.door
		a.detail.mu.Unlock()
	}
	// The call state is what both clients ring on, so it only ever carries a
	// call word or a plain "unknown". A refused token is a condition of its own,
	// reported in ha_auth below; written here it read as an incoming call and the
	// page beeped until somebody replaced the token.
	if call.State == "unauthorized" {
		call.State = "unknown"
	}
	// The journal gets the errors as they are, with the address and entity that
	// failed. The caller gets what it can act on, which is not the same thing:
	// three copies of "dial tcp 127.0.0.1:8123" named this deployment's inside
	// and told nobody anything.
	a.logStateErrors(errs)

	polled := tasks - refused
	res := stateResponse{
		Call:      call.State,
		Camera:    camera.State,
		Relay:     relay.State,
		Online:    polled > 0 && len(errs) < polled,
		UpdatedAt: time.Now().UTC(),
		Errors:    summariseErrors(errs),
		Caller:    caller,
		Door:      door,
	}
	// A distinct condition, not a line in errors[]: the page can ask for a new
	// token instead of showing a raw 401 nobody can act on from there.
	if rejected || refused > 0 {
		res.HAAuth = "unauthorized"
	}
	return res
}

// stripCallerCredentials removes what proves who the caller is before the
// request leaves for go2rtc. go2rtc does not authenticate these endpoints and
// has no use for the header, while Basic is the password in clear text once the
// base64 comes off, and on a split deployment it would cross the network on
// every frame and every HLS segment. A session cookie is the same problem
// wearing a different name, and arrives whenever something like a reverse proxy
// with its own login sits in front. Whatever upstream needs for itself is
// configured here, never borrowed from the caller.
func stripCallerCredentials(r *httputil.ProxyRequest) {
	r.Out.Header.Del("Authorization")
	r.Out.Header.Del("Cookie")
}

// useOwnCredentials replaces the caller's credentials with this service's own,
// in that order: whatever arrived is dropped first, and what go2rtc asks for is
// configured here. Unset means no header at all, which is what an
// unauthenticated go2rtc expects and what it ignores if it is not asking.
func (a *app) useOwnCredentials(r *httputil.ProxyRequest) {
	stripCallerCredentials(r)
	if a.cfg.go2rtcUser == "" && a.cfg.go2rtcPass == "" {
		return
	}
	r.Out.SetBasicAuth(a.cfg.go2rtcUser, a.cfg.go2rtcPass)
}

// mediaPaths are the only go2rtc paths the clients need through the tunnel.
// Everything else, and /api/config above all, stays private.
var mediaPaths = map[string][]string{
	"/api/stream.m3u8":       {"src"},
	"/api/stream.mp4":        {"src"},
	"/api/hls/playlist.m3u8": {"id"},
	"/api/hls/segment.ts":    {"id", "n"},
}

// errUpstreamUnauthorized is go2rtc refusing our credentials. Passing its 401
// on would be worse than useless: the browser would open a login box for an
// account the user does not have, on this service's domain, and a caller
// cannot tell our 401 from go2rtc's. The difference is the whole diagnosis, so
// it goes in the journal and the caller gets the honest answer, which is that
// the stream is unavailable.
var errUpstreamUnauthorized = errors.New("go2rtc refused our credentials")

// watchUpstreamAuth turns that refusal into a logged error, and otherwise hands
// over to next.
func watchUpstreamAuth(log *slog.Logger, name string, next func(*http.Response) error) func(*http.Response) error {
	return func(res *http.Response) error {
		if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
			log.Error("go2rtc refused our credentials, check GO2RTC_USER and GO2RTC_PASS",
				"proxy", name, "status", res.StatusCode)
			return errUpstreamUnauthorized
		}
		if next == nil {
			return nil
		}
		return next(res)
	}
}

// errRedirectNotAllowed is a redirect to somewhere the tunnel does not reach.
// Handing it to the browser would send it off to a path that answers 404 at
// best, and go2rtc's private API at worst.
var errRedirectNotAllowed = errors.New("media redirect outside the allowed paths")

// rewriteMediaRedirect puts the /go2rtc prefix back on a redirect from
// go2rtc. It answers stream.mp4 with a redirect to HLS for Safari, and the
// Location it sends is a path of its own namespace: unchanged, the browser
// asks this service for /api/stream.m3u8, which it does not serve, and the
// video element stops there. An iPhone away from home saw nothing at all.
//
// The target is checked rather than trusted: only the paths already public
// through the tunnel are rewritten, so a redirect cannot become a way into
// /api/config.
func rewriteMediaRedirect(log *slog.Logger) func(*http.Response) error {
	return func(res *http.Response) error {
		location := res.Header.Get("Location")
		if res.StatusCode < 300 || res.StatusCode >= 400 || location == "" {
			return nil
		}
		target, err := url.Parse(location)
		if err != nil {
			log.Error("media proxy got an unparseable redirect", "err", err)
			return errRedirectNotAllowed
		}
		if _, ok := mediaPaths[target.Path]; !ok {
			log.Warn("media proxy refused a redirect", "path", target.Path)
			return errRedirectNotAllowed
		}
		// Relative to this service, whatever go2rtc used: its own host is not
		// reachable from where the browser is, and must never be suggested.
		next := url.URL{Path: "/go2rtc" + target.Path, RawQuery: target.RawQuery}
		res.Header.Set("Location", next.String())
		return nil
	}
}

// handleMedia proxies the HLS paths to go2rtc with a sanitised query: an
// unknown path is a 404 and src has to name a configured stream.
func (a *app) handleMedia(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/go2rtc")
	allowed, ok := mediaPaths[path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	in := r.URL.Query()
	out := url.Values{}
	for _, key := range allowed {
		if value := in.Get(key); value != "" {
			out.Set(key, value)
		}
	}
	// The page asks for the stream without naming it, so the configured one is
	// the default for the entry points. The HLS sub-requests carry an id instead.
	if _, given := out["src"]; !given && slices.Contains(allowed, "src") {
		out.Set("src", a.cfg.stream)
	}
	if src := out.Get("src"); src != "" && !a.streams[src] {
		a.log.Warn("media proxy rejected an unknown stream", "src", src)
		http.NotFound(w, r)
		return
	}
	r.URL.RawQuery = out.Encode()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-a.closing:
			cancel()
		case <-ctx.Done():
		}
	}()
	a.media.ServeHTTP(w, r.WithContext(ctx))
}

// beginShutdown ends the long-lived responses. Safe to call more than once.
func (a *app) beginShutdown() {
	a.closeOnce.Do(func() {
		close(a.closing)
		if a.hub != nil {
			a.hub.close()
		}
	})
}

// summariseErrors replaces each raw failure with the sentence for its cause,
// keeping the order and dropping repeats: three sources behind the same broken
// connection are one piece of news, not three.
func summariseErrors(errs []string) []string {
	if len(errs) == 0 {
		return nil
	}
	out := make([]string, 0, len(errs))
	seen := make(map[string]bool, len(errs))
	for _, raw := range errs {
		_, _, msg := describeFailure(classifyRawError(raw))
		if seen[msg] {
			continue
		}
		seen[msg] = true
		out = append(out, msg)
	}
	return out
}

// classifyRawError recovers the cause from a message that has already been
// flattened into a string. The poll collects errors as text, from goroutines
// that have long returned, so there is no error value left to inspect.
func classifyRawError(raw string) error {
	switch {
	case strings.Contains(raw, errHAUnauthorized.Error()):
		return errHAUnauthorized
	case strings.Contains(raw, "context deadline exceeded"), strings.Contains(raw, "Client.Timeout"):
		return context.DeadlineExceeded
	default:
		return errors.New(raw)
	}
}

// logStateErrors logs the broken sources once per change: the state is polled
// every second, so logging each poll would flood the journal.
func (a *app) logStateErrors(errs []string) {
	current := strings.Join(errs, " | ")
	a.errMu.Lock()
	previous := a.lastErrors
	a.lastErrors = current
	a.errMu.Unlock()
	if current == previous {
		return
	}
	if current == "" {
		a.log.Info("state sources recovered")
		return
	}
	a.log.Error("state sources failing", "count", len(errs), "errors", current)
}

// sharedState returns a poll younger than stateTTL, or runs one. Callers that
// arrive while a poll is in flight wait for it instead of starting their own.
// The poll is detached from the caller's context: its result is shared, so one
// client hanging up must not turn everybody's answer into "unknown". Every
// request inside it carries its own timeout already.
func (a *app) sharedState(ctx context.Context) stateResponse {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if !a.stateAt.IsZero() && time.Since(a.stateAt) < stateTTL {
		return a.stateV
	}
	if a.wibox != nil {
		a.stateV = a.wibox.state(context.WithoutCancel(ctx))
	} else {
		a.stateV = a.fetchState(context.WithoutCancel(ctx))
	}
	a.stateAt = time.Now()
	return a.stateV
}

func (a *app) handleState(w http.ResponseWriter, r *http.Request) {
	state := a.sharedState(r.Context())
	if a.hub != nil {
		state.Listeners, state.LastListenerAt = a.hub.listeners()
	}
	writeJSON(w, http.StatusOK, state)
}

func (a *app) handleDevices(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.devices)
}

// handleDeviceSnapshot tries the Home Assistant camera proxy first, which works
// for every camera integration, and falls back to a go2rtc frame.
func (a *app) handleDeviceSnapshot(w http.ResponseWriter, r *http.Request) {
	device, ok := a.findDevice(r.PathValue("id"))
	if !ok {
		http.Error(w, "unknown device", http.StatusNotFound)
		return
	}
	if a.wibox != nil && device.Kind == "doorbell" {
		a.wibox.serveImage(w, r)
		return
	}
	// The doorbell serves its own still, which is the freshest and cheapest
	// answer for it; the other sources stay for cameras and as a fallback.
	if device.Kind == "doorbell" && a.writeDoorbellPicture(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Home Assistant is only asked with a token it has not refused lately:
	// the page loads every thumbnail on a timer, and a revoked token would
	// otherwise cost one 401 per device per refresh.
	if device.Camera != "" && a.cfg.haToken != "" && a.haAuth.allowed(time.Now()) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			a.cfg.haURL+"/api/camera_proxy/"+url.PathEscape(device.Camera), nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+a.cfg.haToken)
			if res, err := a.client.Do(req); err == nil {
				defer res.Body.Close()
				switch res.StatusCode {
				case http.StatusOK:
					a.haAuth.accept()
					w.Header().Set("Content-Type", "image/jpeg")
					w.Header().Set("Cache-Control", "no-store")
					_, _ = io.Copy(w, io.LimitReader(res.Body, 8<<20))
					return
				case http.StatusUnauthorized, http.StatusForbidden:
					if a.haAuth.reject(time.Now()) {
						a.log.Error("home assistant rejected the token, parking it",
							"status", res.Status, "retry_in", haRetryAfter)
					}
				}
			}
		}
	}

	if device.Stream == "" {
		http.Error(w, "no snapshot available", http.StatusNotFound)
		return
	}
	a.serveFrame(w, r, device.Stream)
}

// handleSnapshot is the single-doorbell endpoint the page and the app still use.
func (a *app) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if a.wibox != nil {
		a.wibox.serveImage(w, r)
		return
	}
	if a.writeDoorbellPicture(w, r) {
		return
	}
	a.serveFrame(w, r, a.cfg.stream)
}

// writeDoorbellPicture answers with a still from the doorbell itself when one
// is configured and can produce it, and reports whether it did. Any failure is
// left to the caller's usual source, so a unit without the picture endpoint or
// a moment of trouble at the device changes nothing for the page.
func (a *app) writeDoorbellPicture(w http.ResponseWriter, r *http.Request) bool {
	if a.bell == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	data, err := a.bell.picture(ctx)
	if err != nil {
		a.log.Debug("no picture from the doorbell, falling back", "error", err)
		return false
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
	return true
}

// serveFrame asks go2rtc for a still of a stream named here, not by the caller:
// the query is replaced rather than merged, so a request cannot reach a stream
// that is not configured.
func (a *app) serveFrame(w http.ResponseWriter, r *http.Request, stream string) {
	out := r.Clone(r.Context())
	out.URL.RawQuery = url.Values{"src": {stream}}.Encode()
	w.Header().Set("Cache-Control", "no-store")
	a.snap.ServeHTTP(w, out)
}

// handleHistory proxies the device access log, newest first. limit is how many
// rows to return (1-100, default 20) and major filters by event family
// (0 = all): card numbers and door actions are read from here.
func (a *app) handleHistory(w http.ResponseWriter, r *http.Request) {
	if a.bell == nil {
		http.Error(w, "history unavailable", http.StatusNotFound)
		return
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			http.Error(w, "limit must be 1-100", http.StatusBadRequest)
			return
		}
		limit = n
	}
	major := 0
	if raw := r.URL.Query().Get("major"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 10 {
			http.Error(w, "major must be 0-10", http.StatusBadRequest)
			return
		}
		major = n
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	hist, err := a.bell.accessHistory(ctx, major, limit)
	if err != nil {
		a.log.Warn("access history", "error", err)
		http.Error(w, "history unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(hist)
}

// sseKeepalive is how long a stream stays silent before the server writes a
// comment. Two streams at twenty seconds meant a packet every ten seconds,
// which kept the phone's radio awake on mobile data all day (ntfy hit the
// same wall, binwiederhier/ntfy#1195). A minute still spots a dead connection
// in time and leaves the radio idle in between.
var sseKeepalive = time.Minute

// resetKeepalive re-arms the timer so a stream that is already talking sends
// no comment on top of its own events.
func resetKeepalive(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(sseKeepalive)
}

// handleAlerts streams live doorbell events to clients. Unlike /api/events,
// which carries the call state a client rings on, each message here is a
// discrete event (door opened, card, motion...) read from alertStream.
func (a *app) handleAlerts(w http.ResponseWriter, r *http.Request) {
	if a.alerts == nil {
		http.Error(w, "alerts unavailable", http.StatusNotFound)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	a.log.Info("alert subscriber connected", "remote", r.RemoteAddr)
	alerts, cancel := a.alerts.subscribe()
	defer func() {
		a.log.Info("alert subscriber gone", "remote", r.RemoteAddr)
		cancel()
	}()

	keepalive := time.NewTimer(sseKeepalive)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.closing:
			return
		case alert := <-alerts:
			payload, err := json.Marshal(alert)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", payload)
			flusher.Flush()
			resetKeepalive(keepalive)
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
			keepalive.Reset(sseKeepalive)
		}
	}
}

func (a *app) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	a.log.Info("events subscriber connected", "remote", r.RemoteAddr)
	events, cancel := a.hub.subscribe()
	defer func() {
		a.log.Info("events subscriber gone", "remote", r.RemoteAddr)
		cancel()
	}()

	keepalive := time.NewTimer(sseKeepalive)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.closing:
			return
		case state := <-events:
			payload, err := json.Marshal(state)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", payload)
			flusher.Flush()
			resetKeepalive(keepalive)
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
			keepalive.Reset(sseKeepalive)
		}
	}
}

// handleStream carries in one response the two streams a phone listens to:
// call state changes (event: state) and doorbell alerts (event: alert). Two
// streams over one HTTP/2 connection still subscribe twice and wake the
// radio twice for every keepalive; one stream costs half (#102). /api/events
// and /api/alerts stay for phones that predate it.
func (a *app) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	a.log.Info("stream subscriber connected", "remote", r.RemoteAddr)
	events, cancelEvents := a.hub.subscribe()
	defer func() {
		cancelEvents()
		a.log.Info("stream subscriber gone", "remote", r.RemoteAddr)
	}()

	// Alerts follow the same rule as /api/alerts: full-scope callers only. A
	// token that may only open the door still gets the call state it rings on.
	// A nil channel in the select below is never ready, which is what keeps a
	// stream without alerts from spinning.
	var alerts <-chan doorbellAlert
	if a.alerts != nil && scopeOf(r) != scopeOpen {
		ch, cancelAlerts := a.alerts.subscribe()
		defer cancelAlerts()
		alerts = ch
	}

	write := func(event string, payload any) bool {
		data, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		flusher.Flush()
		return true
	}

	keepalive := time.NewTimer(sseKeepalive)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.closing:
			return
		case state := <-events:
			if write("state", state) {
				resetKeepalive(keepalive)
			}
		case alert := <-alerts:
			if write("alert", alert) {
				resetKeepalive(keepalive)
			}
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
			keepalive.Reset(sseKeepalive)
		}
	}
}

// talkBytesPerSecond is G.711 µ-law at 8 kHz mono, plus headroom.
const talkBytesPerSecond = 8 * 1024

func (a *app) handleTalk(w http.ResponseWriter, r *http.Request) {
	if a.bell == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "doorbell audio not configured"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.cfg.talkMax)
	defer cancel()
	// The context does not interrupt a read of the body, so a client that stops
	// sending needs the deadline on the connection too.
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(a.cfg.talkMax)); err != nil &&
		!errors.Is(err, http.ErrNotSupported) {
		a.log.Warn("talk read deadline", "err", err)
	}

	limit := int64(a.cfg.talkMax.Seconds()) * talkBytesPerSecond
	if err := a.bell.talk(ctx, io.LimitReader(r.Body, limit)); err != nil {
		// A held channel is a conflict, not a breakage: the device answered,
		// promptly and correctly, that someone else is talking. Reporting it as
		// 502 told the caller this service could not reach the doorbell, which
		// reads as a fault nobody can act on.
		if errors.Is(err, errChannelBusy) {
			// Not an error of ours, so it is logged as what it is. The wording
			// comes from the same place as every other failure: one answer per
			// cause, whichever endpoint hit it.
			a.log.Info("talk refused, the audio channel is in use")
		} else {
			a.log.Error("talk", "err", err)
		}
		status, code, msg := describeFailure(err)
		writeJSON(w, status, map[string]string{"error": msg, "code": code})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "ok"})
}

type actionRequest struct {
	Action string `json:"action"`
}

func (a *app) handleAction(w http.ResponseWriter, r *http.Request) {
	var body actionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if scopeOf(r) == scopeOpen && body.Action != "open" && body.Action != "open_when_awake" {
		writeScopeDenied(w)
		return
	}
	if a.wibox != nil {
		a.handleWiboxAction(w, r, body.Action)
		return
	}
	switch body.Action {
	case "answer":
		if err := a.callCommand(r.Context(), a.cfg.btnAnswer, "answer"); err != nil {
			a.fail(w, err)
			return
		}
	case "hangup":
		if err := a.callCommand(r.Context(), a.cfg.btnHangup, "cancel"); err != nil {
			a.fail(w, err)
			return
		}
	case "reject":
		if err := a.callCommand(r.Context(), a.cfg.btnReject, "cancel"); err != nil {
			a.fail(w, err)
			return
		}
	case "open":
		if err := a.openDoor(r.Context()); err != nil {
			a.fail(w, err)
			return
		}
	case "close", "alwaysOpen", "resume":
		// Only the doorbell knows these; the Home Assistant relay just pulses.
		if a.bell == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action needs a configured doorbell"})
			return
		}
		if err := a.bell.doorCommand(r.Context(), body.Action); err != nil {
			a.fail(w, err)
			return
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown action"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "ok"})
}

func (a *app) fail(w http.ResponseWriter, err error) {
	a.log.Error("action", "err", err)
	status, code, msg := describeFailure(err)
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// describeFailure turns a failure into the three things a caller needs and
// nothing else: whose problem it is, a stable name for it, and a sentence a
// person standing at the door can act on.
//
// What it deliberately leaves out is err.Error(). Go's errors name the address
// and path that failed, which told the caller about the inside of the
// deployment and told the person reading the page nothing: "dial tcp
// 127.0.0.1:8123: connect: connection refused" does not say whether the door
// opened. The full error still goes to the journal, which is where it is
// useful and where it already went.
func describeFailure(err error) (status int, code, message string) {
	switch {
	case errors.Is(err, errChannelBusy):
		// The device answered, promptly and correctly. Not our fault, and the
		// caller can do something about it: wait, or tell the other person.
		return http.StatusConflict, "channel_busy", "Ya hay alguien hablando por el portero"
	case errors.Is(err, errWiboxAsleep):
		return http.StatusConflict, "asleep", "El portero está dormido"
	case errors.Is(err, errWiboxCooldown):
		return http.StatusTooManyRequests, "cooldown", "Se acaba de abrir: espera unos segundos"
	case errors.Is(err, errWiboxUnauthorized):
		return http.StatusBadGateway, "wibox_unauthorized", "El servidor no tiene permiso en wibox-daemon. Revisa su token."
	case errors.Is(err, errWiboxCloud):
		return http.StatusBadGateway, "cloud", "La nube de Fermax no responde"
	case errors.Is(err, errHAUnauthorized):
		return http.StatusBadGateway, "ha_unauthorized", "El servidor no tiene permiso en Home Assistant. Revisa su token."
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), isTimeout(err):
		return http.StatusGatewayTimeout, "timeout", "El portero ha tardado demasiado en responder"
	default:
		return http.StatusBadGateway, "unreachable", "No se ha podido contactar con el portero"
	}
}

func isTimeout(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// callCommand prefers the doorbell ISAPI path: the Home Assistant add-on errors
// on this unit when answering or hanging up.
func (a *app) callCommand(ctx context.Context, fallbackEntity, cmd string) error {
	if a.bell != nil {
		return a.bell.callSignal(ctx, cmd)
	}
	return a.press(ctx, fallbackEntity)
}

func (a *app) press(ctx context.Context, entity string) error {
	return a.callService(ctx, "button", "press", entity, nil)
}

// openDoor prefers the doorbell over the Home Assistant relay: the relay needs a
// long-lived token that nobody renews, and the device unlocks on its own timer.
func (a *app) openDoor(ctx context.Context) error {
	if a.bell != nil {
		return a.bell.openDoor(ctx)
	}
	return a.openDoorViaRelay(ctx)
}

func (a *app) openDoorViaRelay(ctx context.Context) error {
	if err := a.callService(ctx, "switch", "turn_on", a.cfg.relay, nil); err != nil {
		return err
	}
	time.AfterFunc(a.cfg.openPulse, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := a.relayOff(ctx); err != nil {
			a.log.Error("relay pulse", "err", err)
		}
	})
	return nil
}

// relayOff insists on closing the relay: a single failed call would leave the
// door unlocked until somebody notices.
func (a *app) relayOff(ctx context.Context) error {
	var err error
	for attempt := range relayOffAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		if err = a.callService(ctx, "switch", "turn_off", a.cfg.relay, nil); err == nil {
			return nil
		}
		a.log.Error("relay turn off failed", "attempt", attempt+1, "err", err)
	}
	return err
}

// reconcileRelay closes the relay if a restart happened inside a pulse window,
// which would otherwise keep the door unlocked for good.
func (a *app) reconcileRelay(ctx context.Context) {
	if a.bell != nil {
		// Nothing to reconcile: the door is opened over ISAPI and the device
		// closes it on its own.
		return
	}
	state, err := a.haGet(ctx, a.cfg.relay)
	if err != nil {
		a.log.Warn("relay reconcile skipped", "err", err)
		return
	}
	if state.State != "on" {
		return
	}
	a.log.Warn("relay was on at startup, closing it")
	if err := a.relayOff(ctx); err != nil {
		a.log.Error("relay reconcile", "err", err)
	}
}

func (a *app) callService(ctx context.Context, domain, service, entity string, extra map[string]any) error {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.pollTimout)
	defer cancel()
	payload := map[string]any{"entity_id": entity}
	for k, v := range extra {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/api/services/%s/%s", a.cfg.haURL, domain, service)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(raw)))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.haToken)
	req.Header.Set("Content-Type", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("ha %s.%s: %s %s", domain, service, res.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := loadConfig()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	a, err := newApp(cfg, log)
	if err != nil {
		log.Error("init", "err", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           a.handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	srv.RegisterOnShutdown(a.beginShutdown)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if a.wibox == nil {
		go func() {
			reconcileCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			a.reconcileRelay(reconcileCtx)
		}()
	}

	go a.tokens.flushLoop(ctx, tokenFlushEvery)

	go func() {
		log.Info("listening", "addr", cfg.listen, "stream", cfg.stream, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	// Let the station go first: it takes one alertStream at a time, and the
	// next process would get 500 until it notices this one is gone (#89).
	if a.alerts != nil {
		a.alerts.close()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("shutdown", "err", err)
	}
	if err := a.tokens.flush(); err != nil {
		log.Error("tokens flush", "err", err)
	}
}
