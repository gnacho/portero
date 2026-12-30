package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHA records the service calls and camera proxy requests the app makes.
type fakeHA struct {
	mu       sync.Mutex
	services []string
	srv      *httptest.Server
	fail     map[string]bool
}

func newFakeHA(t *testing.T) *fakeHA {
	t.Helper()
	ha := &fakeHA{fail: map[string]bool{}}
	ha.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ha.mu.Lock()
		defer ha.mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/services/"):
			call := strings.TrimPrefix(r.URL.Path, "/api/services/")
			ha.services = append(ha.services, call)
			if ha.fail[call] {
				http.Error(w, "nope", http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, "[]")
		case strings.HasPrefix(r.URL.Path, "/api/camera_proxy/"):
			if ha.fail["camera_proxy"] {
				http.Error(w, "nope", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = io.WriteString(w, "jpeg-from-ha")
		default:
			_, _ = io.WriteString(w, `{"entity_id":"x","state":"off"}`)
		}
	}))
	t.Cleanup(ha.srv.Close)
	return ha
}

func (f *fakeHA) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.services...)
}

func testApp(t *testing.T, ha *fakeHA, devices string) *app {
	t.Helper()
	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		haURL:      ha.srv.URL,
		haToken:    "ha-tok",
		go2rtcURL:  ha.srv.URL,
		stream:     "s1",
		camera:     "camera.door",
		relay:      "switch.relay",
		btnAnswer:  "button.answer",
		btnHangup:  "button.hangup",
		btnReject:  "button.reject",
		authUser:   "nacho",
		authPass:   "secret",
		tokens:     []string{"tok-a"},
		openPulse:  10 * time.Millisecond,
		pollTimout: 2 * time.Second,
		devicesRaw: devices,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func postAction(t *testing.T, a *app, action string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/action", strings.NewReader(`{"action":"`+action+`"}`))
	rec := httptest.NewRecorder()
	a.handleAction(rec, r)
	return rec
}

func TestHandleActionPressesTheRightButton(t *testing.T) {
	cases := map[string]string{
		"answer": "button/press",
		"hangup": "button/press",
		"reject": "button/press",
	}
	for action, want := range cases {
		t.Run(action, func(t *testing.T) {
			ha := newFakeHA(t)
			a := testApp(t, ha, "")
			if rec := postAction(t, a, action); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			calls := ha.calls()
			if len(calls) != 1 || calls[0] != want {
				t.Fatalf("calls = %v, want [%s]", calls, want)
			}
		})
	}
}

func TestHandleActionOpenPulsesTheRelay(t *testing.T) {
	ha := newFakeHA(t)
	a := testApp(t, ha, "")
	if rec := postAction(t, a, "open"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if calls := ha.calls(); len(calls) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	calls := ha.calls()
	if len(calls) != 2 || calls[0] != "switch/turn_on" || calls[1] != "switch/turn_off" {
		t.Fatalf("calls = %v, want [switch/turn_on switch/turn_off]", calls)
	}
}

func TestHandleActionRejectsGarbage(t *testing.T) {
	ha := newFakeHA(t)
	a := testApp(t, ha, "")

	if rec := postAction(t, a, "fly"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown action status = %d, want 400", rec.Code)
	}
	rec := httptest.NewRecorder()
	a.handleAction(rec, httptest.NewRequest(http.MethodPost, "/api/action", strings.NewReader("not json")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d, want 400", rec.Code)
	}
	if calls := ha.calls(); len(calls) != 0 {
		t.Fatalf("called %v on an invalid request, want nothing", calls)
	}
}

func TestHandleActionReportsHomeAssistantFailures(t *testing.T) {
	ha := newFakeHA(t)
	ha.fail["button/press"] = true
	a := testApp(t, ha, "")
	rec := postAction(t, a, "answer")
	if rec.Code < 500 {
		t.Fatalf("status = %d, want a server error", rec.Code)
	}
}

func TestRoutingAndAuth(t *testing.T) {
	ha := newFakeHA(t)
	a := testApp(t, ha, "")
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	cases := []struct {
		name   string
		path   string
		auth   func(*http.Request)
		want   int
		method string
	}{
		{name: "healthz needs no credentials", path: "/healthz", want: http.StatusOK},
		{name: "page needs credentials", path: "/", want: http.StatusUnauthorized},
		{name: "state needs credentials", path: "/api/state", want: http.StatusUnauthorized},
		{name: "media needs credentials", path: "/go2rtc/api/stream.m3u8", want: http.StatusUnauthorized},
		{
			name: "basic auth opens the page", path: "/",
			auth: func(r *http.Request) { r.SetBasicAuth("nacho", "secret") }, want: http.StatusOK,
		},
		{
			name: "bearer opens the state", path: "/api/state",
			auth: func(r *http.Request) { r.Header.Set("Authorization", "Bearer tok-a") }, want: http.StatusOK,
		},
		{
			name: "wrong bearer stays out", path: "/api/state",
			auth: func(r *http.Request) { r.Header.Set("Authorization", "Bearer tok-z") }, want: http.StatusUnauthorized,
		},
		{
			name: "devices list", path: "/api/devices",
			auth: func(r *http.Request) { r.SetBasicAuth("nacho", "secret") }, want: http.StatusOK,
		},
		{
			name: "unknown device", path: "/api/devices/nope/snapshot.jpg",
			auth: func(r *http.Request) { r.SetBasicAuth("nacho", "secret") }, want: http.StatusNotFound,
		},
	}

	client := srv.Client()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			req, err := http.NewRequest(method, srv.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.auth != nil {
				tc.auth(req)
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", res.StatusCode, tc.want)
			}
		})
	}
}

func TestHandleDevicesListsTheConfiguredDevices(t *testing.T) {
	ha := newFakeHA(t)
	a := testApp(t, ha, `[{"id":"portero","kind":"doorbell","camera":"camera.a","stream":"s1"},{"id":"jardin","camera":"camera.b"}]`)

	rec := httptest.NewRecorder()
	a.handleDevices(rec, httptest.NewRequest(http.MethodGet, "/api/devices", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var devices []Device
	if err := json.Unmarshal(rec.Body.Bytes(), &devices); err != nil {
		t.Fatal(err)
	}
	if len(devices) != 2 || devices[0].ID != "portero" || devices[1].ID != "jardin" {
		t.Fatalf("unexpected devices: %+v", devices)
	}
}

func TestDeviceSnapshotUsesHomeAssistantFirst(t *testing.T) {
	ha := newFakeHA(t)
	a := testApp(t, ha, `[{"id":"portero","camera":"camera.a","stream":"s1"}]`)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/devices/portero/snapshot.jpg", nil)
	r.SetPathValue("id", "portero")
	a.handleDeviceSnapshot(rec, r)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "jpeg-from-ha") {
		t.Fatalf("body = %q, want the Home Assistant frame", body)
	}
}

func TestDeviceSnapshotWithoutCameraOrStreamIs404(t *testing.T) {
	ha := newFakeHA(t)
	ha.fail["camera_proxy"] = true
	a := testApp(t, ha, `[{"id":"portero","camera":"camera.a"}]`)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/devices/portero/snapshot.jpg", nil)
	r.SetPathValue("id", "portero")
	a.handleDeviceSnapshot(rec, r)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 when neither source answers", rec.Code)
	}
}

func TestSplitTokens(t *testing.T) {
	cases := map[string][]string{
		"":                 nil,
		"  ":               nil,
		"a":                {"a"},
		"a,b":              {"a", "b"},
		" a , b ,, c ":     {"a", "b", "c"},
		"a,,,\t\nb":        {"a", "b"},
		"only-one-with-, ": {"only-one-with-"},
	}
	for raw, want := range cases {
		got := splitTokens(raw)
		if len(got) != len(want) {
			t.Fatalf("splitTokens(%q) = %v, want %v", raw, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("splitTokens(%q)[%d] = %q, want %q", raw, i, got[i], want[i])
			}
		}
	}
}

func TestHandleEventsStreamsStateChanges(t *testing.T) {
	ha := newFakeHA(t)
	a := testApp(t, ha, "")
	srv := httptest.NewServer(http.HandlerFunc(a.handleEvents))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	if got := res.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content type = %q, want text/event-stream", got)
	}

	// The hub sends the current state to every new subscriber, so the first
	// event arrives without anybody touching the doorbell.
	line := make([]byte, 512)
	n, err := res.Body.Read(line)
	if err != nil {
		t.Fatalf("reading the stream: %v", err)
	}
	got := string(line[:n])
	if !strings.HasPrefix(got, "data: ") || !strings.Contains(got, `"online"`) {
		t.Fatalf("stream = %q, want a data frame with the state", got)
	}
}

func TestEnvFallsBackOnBlanks(t *testing.T) {
	t.Setenv("PORTERO_TEST_ENV", "   ")
	if got := env("PORTERO_TEST_ENV", "fallback"); got != "fallback" {
		t.Fatalf("env with blanks = %q, want the fallback", got)
	}
	t.Setenv("PORTERO_TEST_ENV", "  value  ")
	if got := env("PORTERO_TEST_ENV", "fallback"); got != "value" {
		t.Fatalf("env = %q, want the trimmed value", got)
	}
	if got := env("PORTERO_TEST_ENV_MISSING", "fallback"); got != "fallback" {
		t.Fatalf("missing env = %q, want the fallback", got)
	}
}

// Go's errors name the address and path that failed. Handed to the browser,
// that told the caller about the inside of the deployment and told the person
// at the door nothing: "dial tcp 127.0.0.1:8123: connect: connection refused"
// does not say whether the door opened.
func TestActionFailuresSayWhatHappenedWithoutNamingTheInside(t *testing.T) {
	// A Home Assistant that is not there at all, which is the case measured in
	// the browser: the address in the error was the real one.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	addr := dead.URL
	dead.Close()

	var journal strings.Builder
	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		haURL:      addr,
		go2rtcURL:  addr,
		stream:     "s1",
		btnAnswer:  "button.answer",
		relay:      "switch.relay",
		openPulse:  10 * time.Millisecond,
		pollTimout: 2 * time.Second,
	}, slog.New(slog.NewTextHandler(&journal, nil)))
	if err != nil {
		t.Fatal(err)
	}

	rec := postAction(t, a, "answer")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{addr, "dial tcp", "connection refused", "/api/services"} {
		if strings.Contains(body["error"], leak) {
			t.Errorf("the answer leaks %q: %q", leak, body["error"])
		}
	}
	if body["error"] == "" {
		t.Error("the answer says nothing at all")
	}
	if body["code"] != "unreachable" {
		t.Errorf("code = %q, want a stable name for the cause", body["code"])
	}
	// And the detail is not lost, it is in the one place it helps.
	if !strings.Contains(journal.String(), "dial tcp") {
		t.Errorf("journal = %q, want the full error", journal.String())
	}
}

func TestFailureClassification(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"busy channel is the device answering correctly", errChannelBusy, http.StatusConflict, "channel_busy"},
		{"a rejected token is ours to fix", errHAUnauthorized, http.StatusBadGateway, "ha_unauthorized"},
		{"a deadline is not the same as unreachable", context.DeadlineExceeded, http.StatusGatewayTimeout, "timeout"},
		{"anything else", errors.New("boom"), http.StatusBadGateway, "unreachable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, code, msg := describeFailure(tc.err)
			if status != tc.status || code != tc.code {
				t.Errorf("got %d/%s, want %d/%s", status, code, tc.status, tc.code)
			}
			if msg == "" {
				t.Error("no message for the person reading it")
			}
			if strings.Contains(msg, tc.err.Error()) && tc.err != errChannelBusy {
				t.Errorf("message repeats the raw error: %q", msg)
			}
		})
	}
}

// The state poll hands its errors to the page, and they had the address and the
// entity of every failing source in them. Summarising them must not change what
// online means: it counts broken sources against sources asked, so folding three
// identical failures into one sentence for the reader cannot fold the count too.
func TestStateErrorsAreSummarisedWithoutChangingOnline(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	addr := dead.URL
	dead.Close()

	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		haURL:      addr,
		haToken:    "t",
		go2rtcURL:  addr,
		stream:     "s1",
		camera:     "camera.door",
		relay:      "switch.relay",
		callState:  "sensor.call",
		pollTimout: 500 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	a.handleState(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	var res struct {
		Online bool     `json:"online"`
		Errors []string `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Online {
		t.Error("online = true with every source broken")
	}
	if len(res.Errors) != 1 {
		t.Errorf("errors = %v, want the three broken sources said once", res.Errors)
	}
	for _, leak := range []string{addr, "dial tcp", "camera.door", "switch.relay", "sensor.call"} {
		for _, got := range res.Errors {
			if strings.Contains(got, leak) {
				t.Errorf("the page would be shown %q, which names %q", got, leak)
			}
		}
	}
}

// /api/state tells a monitor whether anybody is listening (#99).
func TestStateReportsListeners(t *testing.T) {
	a := testApp(t, newFakeHA(t), "")
	rec := call(a, http.MethodGet, "/api/state", "tok-a", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["listeners"]; !ok {
		t.Fatalf("state has no listeners field: %s", rec.Body.String())
	}
	if got, ok := body["listeners"].(float64); !ok || got != 0 {
		t.Fatalf("listeners = %v, want 0", body["listeners"])
	}
	if _, ok := body["last_listener_at"]; ok {
		t.Fatalf("last_listener_at should be omitted when nobody ever listened: %s", rec.Body.String())
	}
}
