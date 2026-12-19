package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAuthorized(t *testing.T) {
	a := &app{cfg: config{authUser: "nacho", authPass: "secret", tokens: []string{"tok-a", "tok-b"}}}

	cases := []struct {
		name   string
		header string
		user   string
		pass   string
		want   bool
	}{
		{name: "basic ok", user: "nacho", pass: "secret", want: true},
		{name: "basic wrong password", user: "nacho", pass: "nope", want: false},
		{name: "basic wrong user", user: "otro", pass: "secret", want: false},
		{name: "bearer ok", header: "Bearer tok-a", want: true},
		{name: "bearer second token", header: "Bearer tok-b", want: true},
		{name: "bearer unknown", header: "Bearer tok-c", want: false},
		{name: "bearer empty", header: "Bearer ", want: false},
		{name: "no credentials", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
			if tc.header != "" {
				r.Header.Set("Authorization", tc.header)
			}
			if tc.user != "" {
				r.SetBasicAuth(tc.user, tc.pass)
			}
			if got := a.authorized(r); got != tc.want {
				t.Fatalf("authorized() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAuthorizedWithoutDeviceTokensRejectsBearer(t *testing.T) {
	a := &app{cfg: config{authUser: "nacho", authPass: "secret"}}
	r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r.Header.Set("Authorization", "Bearer anything")
	if a.authorized(r) {
		t.Fatal("bearer accepted with no configured tokens")
	}
}

func TestHubBroadcastsOnlyChanges(t *testing.T) {
	states := []stateResponse{
		{Call: "idle", Camera: "idle", Relay: "off", Online: true},
		{Call: "idle", Camera: "idle", Relay: "off", Online: true},
		{Call: "ringing", Camera: "idle", Relay: "off", Online: true},
		{Call: "ringing", Camera: "idle", Relay: "off", Online: true},
		{Call: "idle", Camera: "idle", Relay: "off", Online: true},
	}
	var index int
	var mu chan struct{} = make(chan struct{}, 1)
	mu <- struct{}{}

	fetch := func(context.Context) stateResponse {
		<-mu
		state := states[index]
		if index < len(states)-1 {
			index++
		}
		mu <- struct{}{}
		return state
	}

	hub := newStateHub(slog.New(slog.NewTextHandler(io.Discard, nil)), fetch, 5*time.Millisecond)
	events, cancel := hub.subscribe()
	defer cancel()

	got := make([]string, 0, 4)
	deadline := time.After(2 * time.Second)
	for len(got) < 3 {
		select {
		case state := <-events:
			if len(got) == 0 || got[len(got)-1] != state.Call {
				got = append(got, state.Call)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for events, got %v", got)
		}
	}

	want := []string{"idle", "ringing", "idle"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d = %q, want %q (all: %v)", i, got[i], want[i], got)
		}
	}
}

func TestHubStopsPollingWithoutSubscribers(t *testing.T) {
	var calls int
	fetch := func(context.Context) stateResponse {
		calls++
		return stateResponse{Call: "idle", Online: true}
	}
	hub := newStateHub(slog.New(slog.NewTextHandler(io.Discard, nil)), fetch, 2*time.Millisecond)
	events, cancel := hub.subscribe()
	<-events
	cancel()

	time.Sleep(50 * time.Millisecond)
	before := calls
	time.Sleep(80 * time.Millisecond)
	if calls > before+1 {
		t.Fatalf("poller kept running after cancel: %d -> %d", before, calls)
	}

	hub.mu.Lock()
	running := hub.running
	hub.mu.Unlock()
	if running {
		t.Fatal("hub still marked as running")
	}
}

func TestNormaliseCall(t *testing.T) {
	cases := map[string]string{
		"idle":     "idle",
		"IDLE":     "idle",
		"":         "idle",
		"unknown":  "idle",
		"ringing":  "ringing",
		"onCall":   "onCall",
		"answered": "onCall",
		"weird":    "weird",
	}
	for in, want := range cases {
		if got := normaliseCall(in); got != want {
			t.Fatalf("normaliseCall(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHubSendsCurrentStateToLateSubscriber(t *testing.T) {
	fetch := func(context.Context) stateResponse {
		return stateResponse{Call: "ringing", Online: true}
	}
	hub := newStateHub(slog.New(slog.NewTextHandler(io.Discard, nil)), fetch, 5*time.Millisecond)
	first, cancelFirst := hub.subscribe()
	defer cancelFirst()
	<-first

	second, cancelSecond := hub.subscribe()
	defer cancelSecond()

	select {
	case state := <-second:
		if state.Call != "ringing" {
			t.Fatalf("late subscriber got %q, want ringing", state.Call)
		}
	case <-time.After(time.Second):
		t.Fatal("late subscriber got no initial state")
	}
}

func TestParseDevicesDefault(t *testing.T) {
	devices, err := parseDevices("", "camera.1", "stream-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 || devices[0].ID != "portero" || devices[0].Kind != "doorbell" {
		t.Fatalf("unexpected default device: %+v", devices)
	}
}

func TestParseDevicesJSON(t *testing.T) {
	raw := `[{"id":"portero","name":"Portero","kind":"doorbell","camera":"camera.a","stream":"s1"},
	          {"id":"jardin","camera":"camera.b"}]`
	devices, err := parseDevices(raw, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 2 || devices[1].Kind != "camera" || devices[1].Name != "jardin" {
		t.Fatalf("unexpected devices: %+v", devices)
	}
}

func TestParseDevicesRejects(t *testing.T) {
	if _, err := parseDevices(`[{"camera":"x"}]`, "", ""); err == nil {
		t.Fatal("missing id accepted")
	}
	if _, err := parseDevices(`[{"id":"a","camera":"x"},{"id":"a","stream":"y"}]`, "", ""); err == nil {
		t.Fatal("duplicate id accepted")
	}
	if _, err := parseDevices(`[{"id":"a"}]`, "", ""); err == nil {
		t.Fatal("device without camera or stream accepted")
	}
}

func TestMediaProxyAllowsOnlyTheMediaPaths(t *testing.T) {
	var gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		fmt.Fprintln(w, "ok")
	}))
	defer upstream.Close()

	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		go2rtcURL:  upstream.URL,
		stream:     "s1",
		devicesRaw: `[{"id":"portero","kind":"doorbell","stream":"s1"},{"id":"jardin","stream":"s2"}]`,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		target    string
		wantCode  int
		wantPath  string
		wantQuery string
	}{
		{name: "config is private", target: "/go2rtc/api/config", wantCode: http.StatusNotFound},
		{name: "streams api is private", target: "/go2rtc/api/streams?src=s1", wantCode: http.StatusNotFound},
		{name: "unknown stream", target: "/go2rtc/api/stream.m3u8?src=rtsp://evil/x", wantCode: http.StatusNotFound},
		{
			name: "default stream", target: "/go2rtc/api/stream.m3u8",
			wantCode: http.StatusOK, wantPath: "/api/stream.m3u8", wantQuery: "src=s1",
		},
		{
			name: "second device stream", target: "/go2rtc/api/stream.m3u8?src=s2",
			wantCode: http.StatusOK, wantPath: "/api/stream.m3u8", wantQuery: "src=s2",
		},
		{
			name: "progressive mp4 defaults to the configured stream", target: "/go2rtc/api/stream.mp4",
			wantCode: http.StatusOK, wantPath: "/api/stream.mp4", wantQuery: "src=s1",
		},
		{
			name: "progressive mp4 drops extra parameters", target: "/go2rtc/api/stream.mp4?src=s2&mp4=flac&ts=7",
			wantCode: http.StatusOK, wantPath: "/api/stream.mp4", wantQuery: "src=s2",
		},
		{
			name: "progressive mp4 rejects an unknown stream", target: "/go2rtc/api/stream.mp4?src=s9",
			wantCode: http.StatusNotFound,
		},
		{
			name: "segment keeps only id and n", target: "/go2rtc/api/hls/segment.ts?id=abc&n=3&src=rtsp://evil/x",
			wantCode: http.StatusOK, wantPath: "/api/hls/segment.ts", wantQuery: "id=abc&n=3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPath, gotQuery = "", ""
			rec := httptest.NewRecorder()
			a.handleMedia(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if gotPath != tc.wantPath || gotQuery != tc.wantQuery {
				t.Fatalf("upstream got %q?%q, want %q?%q", gotPath, gotQuery, tc.wantPath, tc.wantQuery)
			}
		})
	}
}

func TestNewAppRequiresAuthOutsideLoopback(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cases := map[string]bool{
		":8098":            false,
		"0.0.0.0:8098":     false,
		"192.168.1.5:8098": false,
		"[::]:8098":        false,
		"127.0.0.1:8098":   true,
		"localhost:8098":   true,
		"[::1]:8098":       true,
	}
	for listen, wantOK := range cases {
		t.Run(listen, func(t *testing.T) {
			_, err := newApp(config{listen: listen, go2rtcURL: "http://127.0.0.1:1984", stream: "s1"}, log)
			if wantOK && err != nil {
				t.Fatalf("loopback bind rejected: %v", err)
			}
			if !wantOK && err == nil {
				t.Fatal("public bind accepted without AUTH_PASS")
			}
		})
	}
}

func TestRelayOffRetriesUntilHomeAssistantAnswers(t *testing.T) {
	var calls int
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 2 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, "[]")
	}))
	defer ha.Close()

	a := &app{
		cfg:    config{haURL: ha.URL, relay: "switch.relay", pollTimout: 2 * time.Second},
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: ha.Client(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.relayOff(ctx); err != nil {
		t.Fatalf("relayOff() = %v, want nil after a retry", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestReconcileRelayClosesAnOpenRelay(t *testing.T) {
	var turnedOff bool
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			fmt.Fprintln(w, `{"entity_id":"switch.relay","state":"on"}`)
		case r.URL.Path == "/api/services/switch/turn_off":
			turnedOff = true
			fmt.Fprintln(w, "[]")
		default:
			http.Error(w, "unexpected call", http.StatusTeapot)
		}
	}))
	defer ha.Close()

	a := &app{
		cfg:    config{haURL: ha.URL, relay: "switch.relay", pollTimout: 2 * time.Second},
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: ha.Client(),
	}
	a.reconcileRelay(context.Background())
	if !turnedOff {
		t.Fatal("an open relay was left open at startup")
	}
}

func TestReconcileRelayLeavesAClosedRelayAlone(t *testing.T) {
	var services int
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			services++
		}
		fmt.Fprintln(w, `{"entity_id":"switch.relay","state":"off"}`)
	}))
	defer ha.Close()

	a := &app{
		cfg:    config{haURL: ha.URL, relay: "switch.relay", pollTimout: 2 * time.Second},
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: ha.Client(),
	}
	a.reconcileRelay(context.Background())
	if services != 0 {
		t.Fatalf("called %d services on a closed relay, want 0", services)
	}
}

func TestLogStateErrorsOnlyOnChange(t *testing.T) {
	var buf bytes.Buffer
	a := &app{log: slog.New(slog.NewTextHandler(&buf, nil))}

	a.logStateErrors([]string{"ha switch.relay: 401 Unauthorized"})
	a.logStateErrors([]string{"ha switch.relay: 401 Unauthorized"})
	a.logStateErrors([]string{"ha switch.relay: 401 Unauthorized"})
	if got := strings.Count(buf.String(), "state sources failing"); got != 1 {
		t.Fatalf("logged the same failure %d times, want 1", got)
	}

	a.logStateErrors(nil)
	if !strings.Contains(buf.String(), "state sources recovered") {
		t.Fatal("recovery was not logged")
	}
	a.logStateErrors(nil)
	if got := strings.Count(buf.String(), "state sources recovered"); got != 1 {
		t.Fatalf("logged the recovery %d times, want 1", got)
	}
}

// Credentials prove who the caller is to this service and nothing else. go2rtc
// does not authenticate these endpoints, Basic is the password in clear text
// once the base64 comes off, and on a split deployment the header would cross
// the network on every frame and every HLS segment.
func TestUpstreamNeverReceivesCallerCredentials(t *testing.T) {
	var gotAuth, gotCookie, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
		fmt.Fprintln(w, "ok")
	}))
	defer upstream.Close()

	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		go2rtcURL:  upstream.URL,
		stream:     "s1",
		authUser:   "nacho",
		authPass:   "secretpass",
		tokens:     []string{"device-token"},
		devicesRaw: `[{"id":"portero","kind":"doorbell","stream":"s1"},{"id":"jardin","stream":"s2"}]`,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	cases := []struct {
		name     string
		target   string
		method   string
		wantPath string
	}{
		{"doorbell snapshot", "/api/snapshot.jpg", http.MethodGet, "/api/frame.jpeg?src=s1"},
		{"device snapshot", "/api/devices/jardin/snapshot.jpg", http.MethodGet, "/api/frame.jpeg?src=s2"},
		{"hls playlist", "/go2rtc/api/stream.m3u8", http.MethodGet, "/api/stream.m3u8?src=s1"},
		{"progressive mp4", "/go2rtc/api/stream.mp4", http.MethodGet, "/api/stream.mp4?src=s1"},
		{"webrtc offer", "/api/webrtc", http.MethodPost, ""},
	}

	for _, tc := range cases {
		for _, auth := range []string{"basic", "bearer"} {
			t.Run(tc.name+" with "+auth, func(t *testing.T) {
				gotAuth, gotCookie, gotPath = "", "", ""
				req, err := http.NewRequest(tc.method, srv.URL+tc.target, strings.NewReader(""))
				if err != nil {
					t.Fatal(err)
				}
				if auth == "basic" {
					req.SetBasicAuth("nacho", "secretpass")
				} else {
					req.Header.Set("Authorization", "Bearer device-token")
				}
				// A reverse proxy with its own login in front puts a session
				// cookie on every request to the hostname, so it travels too.
				req.Header.Set("Cookie", "session=supersecret")

				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, want 200: the request never reached upstream", res.StatusCode)
				}
				if gotAuth != "" {
					t.Errorf("upstream received Authorization %q", gotAuth)
				}
				if gotCookie != "" {
					t.Errorf("upstream received Cookie %q", gotCookie)
				}
				if tc.wantPath != "" && gotPath != tc.wantPath {
					t.Errorf("upstream path = %q, want %q", gotPath, tc.wantPath)
				}
			})
		}
	}
}

// The stream is named by configuration, never by the caller: a snapshot request
// must not be able to point go2rtc at something that is not set up here.
func TestSnapshotIgnoresTheCallersQuery(t *testing.T) {
	var gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		fmt.Fprintln(w, "ok")
	}))
	defer upstream.Close()

	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		go2rtcURL:  upstream.URL,
		stream:     "s1",
		devicesRaw: `[{"id":"portero","kind":"doorbell","stream":"s1"}]`,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	for _, target := range []string{
		"/api/snapshot.jpg?src=rtsp://evil/x",
		"/api/devices/portero/snapshot.jpg?src=rtsp://evil/x",
	} {
		gotQuery = ""
		res, err := http.Get(srv.URL + target)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if gotQuery != "src=s1" {
			t.Errorf("%s: upstream query = %q, want src=s1", target, gotQuery)
		}
	}
}

// go2rtc answers stream.mp4 with a redirect to HLS for Safari. Measured against
// the real deployment: Chrome gets 200, an iPhone gets
// 301 -> /api/stream.m3u8?src=hikvision-doorbell&mp4, a path this service does
// not serve. The browser followed it into a 404 and gave up, so an iPhone away
// from home, where WebRTC cannot connect, saw no video at all.
func TestMediaProxyRewritesGo2rtcRedirects(t *testing.T) {
	var sendLocation string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sendLocation == "" {
			fmt.Fprintln(w, "ok")
			return
		}
		w.Header().Set("Location", sendLocation)
		w.WriteHeader(http.StatusMovedPermanently)
	}))
	defer upstream.Close()

	a, err := newApp(config{
		listen:    "127.0.0.1:0",
		go2rtcURL: upstream.URL,
		stream:    "s1",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	// Follow nothing: the Location itself is what is under test.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	cases := []struct {
		name         string
		location     string
		wantCode     int
		wantLocation string
	}{
		{
			name:         "the HLS redirect, verbatim from go2rtc",
			location:     "/api/stream.m3u8?src=s1&mp4",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/go2rtc/api/stream.m3u8?src=s1&mp4",
		},
		{
			name:         "an absolute one loses go2rtc's host, unreachable from the browser",
			location:     "http://192.168.1.244:1984/api/stream.m3u8?src=s1",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/go2rtc/api/stream.m3u8?src=s1",
		},
		{
			name:         "the HLS playlist redirect",
			location:     "/api/hls/playlist.m3u8?id=3nnf65D9",
			wantCode:     http.StatusMovedPermanently,
			wantLocation: "/go2rtc/api/hls/playlist.m3u8?id=3nnf65D9",
		},
		{
			// A Location is a path of go2rtc's choosing, and the private API is
			// deliberately out of reach: prefixing it blindly would publish it.
			name:     "a redirect into the private API is refused here",
			location: "/api/config",
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "and so is anywhere else",
			location: "https://evil.example/steal",
			wantCode: http.StatusBadGateway,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sendLocation = tc.location
			res, err := client.Get(srv.URL + "/go2rtc/api/stream.mp4")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.wantCode {
				t.Errorf("status = %d, want %d", res.StatusCode, tc.wantCode)
			}
			if got := res.Header.Get("Location"); got != tc.wantLocation {
				t.Errorf("Location = %q, want %q", got, tc.wantLocation)
			}
		})
	}

	// Nothing changes for the answer that is not a redirect.
	sendLocation = ""
	res, err := client.Get(srv.URL + "/go2rtc/api/stream.mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200 when go2rtc serves the stream", res.StatusCode)
	}
}

// go2rtc's API is unauthenticated by default, and /api/config hands out the
// doorbell's admin password to anyone on the LAN. Closing that means giving it
// credentials, and this service has to carry its own: it runs on another
// machine, so it is not covered by go2rtc's exemption for local requests.
func TestUpstreamReceivesOurCredentialsAndNeverTheCallers(t *testing.T) {
	type seen struct {
		path string
		auth string
		user string
		pass string
		ok   bool
	}
	got := make(chan seen, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		got <- seen{r.URL.Path, r.Header.Get("Authorization"), user, pass, ok}
		if strings.HasSuffix(r.URL.Path, ".jpeg") {
			w.Header().Set("Content-Type", "image/jpeg")
		}
		fmt.Fprintln(w, "ok")
	}))
	defer upstream.Close()

	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		go2rtcURL:  upstream.URL,
		go2rtcUser: "portero",
		go2rtcPass: "la-de-go2rtc",
		stream:     "s1",
		authUser:   "nacho",
		authPass:   "secret",
		tokens:     []string{"tok-a"},
		pollTimout: 2 * time.Second,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	for _, target := range []string{"/api/snapshot.jpg", "/go2rtc/api/stream.mp4"} {
		t.Run(target, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, srv.URL+target, nil)
			if err != nil {
				t.Fatal(err)
			}
			// The caller logs in here, with credentials that are not go2rtc's.
			req.SetBasicAuth("nacho", "secret")
			req.AddCookie(&http.Cookie{Name: "session", Value: "abc"})
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", res.StatusCode)
			}
			select {
			case s := <-got:
				if !s.ok {
					t.Fatalf("upstream got no credentials at all for %s: %q", s.path, s.auth)
				}
				if s.user != "portero" || s.pass != "la-de-go2rtc" {
					t.Errorf("upstream got %q, want our own configured credentials", s.user)
				}
				if strings.Contains(s.auth, base64.StdEncoding.EncodeToString([]byte("nacho:secret"))) {
					t.Error("the caller's password reached go2rtc")
				}
			default:
				t.Fatal("upstream was never asked")
			}
		})
	}

	// Unset means no header, which is what an unauthenticated go2rtc expects.
	plain, err := newApp(config{
		listen:     "127.0.0.1:0",
		go2rtcURL:  upstream.URL,
		stream:     "s1",
		pollTimout: 2 * time.Second,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	plainSrv := httptest.NewServer(plain.handler())
	defer plainSrv.Close()
	res, err := http.Get(plainSrv.URL + "/api/snapshot.jpg")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	select {
	case s := <-got:
		if s.auth != "" {
			t.Errorf("Authorization = %q, want none when no credentials are configured", s.auth)
		}
	default:
		t.Fatal("upstream was never asked")
	}
}

// A 401 from go2rtc is this service being misconfigured, not the caller being
// logged out. Passed on, the browser opens a login box for an account that does
// not exist, on this service's domain, and the real cause stays invisible.
func TestUpstreamAuthFailureDoesNotReachTheBrowser(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="go2rtc"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer upstream.Close()

	var journal strings.Builder
	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		go2rtcURL:  upstream.URL,
		go2rtcUser: "portero",
		go2rtcPass: "la-equivocada",
		stream:     "s1",
		pollTimout: 2 * time.Second,
	}, slog.New(slog.NewTextHandler(&journal, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	for _, target := range []string{"/api/snapshot.jpg", "/go2rtc/api/stream.mp4"} {
		res, err := http.Get(srv.URL + target)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", target, res.StatusCode)
		}
		if got := res.Header.Get("WWW-Authenticate"); got != "" {
			t.Errorf("%s: WWW-Authenticate = %q, want none: the browser would ask for a password", target, got)
		}
		if strings.Contains(string(body), "la-equivocada") {
			t.Errorf("%s: the body leaks our credentials", target)
		}
	}

	// And the journal says which half is wrong, which is the whole diagnosis.
	if !strings.Contains(journal.String(), "GO2RTC_USER") {
		t.Errorf("journal = %q, want it to name the misconfiguration", journal.String())
	}
	if strings.Contains(journal.String(), "la-equivocada") {
		t.Error("the journal leaks the password")
	}
}
