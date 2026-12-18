package main

import (
	"bytes"
	"context"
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
