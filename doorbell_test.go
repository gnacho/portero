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
	"sync/atomic"
	"testing"
	"time"
)

// The digest transport replays the request after the challenge, so a fake
// device has to answer 401 once before serving the real response.
func fakeDoorbell(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Challenge any request without credentials, so the handler is safe
		// when a poll fires several doorbell reads at once.
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate",
				`Digest realm="test", nonce="abc", qop="auth", algorithm=MD5`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler(w, r)
	}))
}

func TestDoorbellOpenDoor(t *testing.T) {
	var method, path, body string
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ResponseStatus>`+
			`<statusCode>1</statusCode><statusString>OK</statusString>`+
			`<subStatusCode>ok</subStatusCode></ResponseStatus>`)
	})
	defer dev.Close()

	bell := newDoorbellClient(dev.URL, "admin", "secret")
	if err := bell.openDoor(context.Background()); err != nil {
		t.Fatalf("openDoor() = %v, want nil", err)
	}
	if method != http.MethodPut {
		t.Fatalf("method = %s, want PUT", method)
	}
	if path != "/ISAPI/AccessControl/RemoteControl/door/1" {
		t.Fatalf("path = %s", path)
	}
	if !strings.Contains(body, "<cmd>open</cmd>") {
		t.Fatalf("body = %q, want an open command", body)
	}
}

// A refusal comes back as 200 with an error document, so the status code alone
// would report a door that never opened as opened.
func TestDoorbellOpenDoorRejectedWithHTTP200(t *testing.T) {
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ResponseStatus>`+
			`<statusCode>4</statusCode><statusString>Invalid Operation</statusString>`+
			`<subStatusCode>notSupport</subStatusCode></ResponseStatus>`)
	})
	defer dev.Close()

	bell := newDoorbellClient(dev.URL, "admin", "secret")
	if err := bell.openDoor(context.Background()); err == nil {
		t.Fatal("openDoor() = nil, want an error on a rejected command")
	}
}

func TestOpenDoorPrefersTheDoorbellOverTheRelay(t *testing.T) {
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<ResponseStatus><statusString>OK</statusString></ResponseStatus>`)
	})
	defer dev.Close()

	var haCalls int
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		haCalls++
		fmt.Fprintln(w, "[]")
	}))
	defer ha.Close()

	a := &app{
		cfg:    config{haURL: ha.URL, relay: "switch.relay", pollTimout: 2 * time.Second, openPulse: 50 * time.Millisecond},
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: ha.Client(),
		bell:   newDoorbellClient(dev.URL, "admin", "secret"),
	}
	if err := a.openDoor(context.Background()); err != nil {
		t.Fatalf("openDoor() = %v, want nil", err)
	}
	time.Sleep(150 * time.Millisecond)
	if haCalls != 0 {
		t.Fatalf("home assistant calls = %d, want 0 when the doorbell handles the door", haCalls)
	}
}

// With ISAPI in charge there is no relay to reconcile, and asking Home
// Assistant about it only produces a 401 warning on every start.
func TestReconcileRelaySkippedWithADoorbell(t *testing.T) {
	var haCalls int
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		haCalls++
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer ha.Close()

	a := &app{
		cfg:    config{haURL: ha.URL, relay: "switch.relay", pollTimout: time.Second},
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: ha.Client(),
		bell:   newDoorbellClient("http://127.0.0.1:1", "admin", "secret"),
	}
	a.reconcileRelay(context.Background())
	if haCalls != 0 {
		t.Fatalf("home assistant calls = %d, want 0", haCalls)
	}
}

// Nothing in the call path needs Home Assistant when the doorbell answers over
// ISAPI, so a missing token must not be a startup error any more.
func TestLoadConfigAllowsNoTokenWithADoorbell(t *testing.T) {
	for _, k := range []string{"HA_TOKEN", "HA_TOKEN_FILE", "AUTH_PASS", "DEVICE_TOKENS"} {
		t.Setenv(k, "")
	}
	t.Setenv("DOORBELL_URL", "http://192.0.2.10")
	t.Setenv("DOORBELL_USER", "admin")
	t.Setenv("DOORBELL_PASS", "secret")
	if _, err := loadConfig(); err != nil {
		t.Fatalf("loadConfig() = %v, want nil with a doorbell configured", err)
	}

	t.Setenv("DOORBELL_URL", "")
	if _, err := loadConfig(); err == nil {
		t.Fatal("loadConfig() = nil, want an error without a token and without a doorbell")
	}
}

func TestFetchStateSkipsHomeAssistantWithoutAToken(t *testing.T) {
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"CallStatus":{"status":"idle"}}`)
	})
	defer dev.Close()

	var haCalls int
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		haCalls++
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer ha.Close()

	a := &app{
		cfg:    config{haURL: ha.URL, relay: "switch.relay", camera: "camera.door", pollTimout: 2 * time.Second},
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: ha.Client(),
		bell:   newDoorbellClient(dev.URL, "admin", "secret"),
	}
	got := a.fetchState(context.Background())
	if haCalls != 0 {
		t.Fatalf("home assistant calls = %d, want 0", haCalls)
	}
	if got.Call != "idle" {
		t.Fatalf("call = %q, want idle", got.Call)
	}
	if got.Camera != "unavailable" || got.Relay != "unavailable" {
		t.Fatalf("camera/relay = %q/%q, want unavailable", got.Camera, got.Relay)
	}
	if len(got.Errors) != 0 || !got.Online {
		t.Fatalf("errors = %v online = %v, want none and true", got.Errors, got.Online)
	}
}

func TestFetchStateParksARejectedToken(t *testing.T) {
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"CallStatus":{"status":"idle"}}`)
	})
	defer dev.Close()

	// Counted atomically: the two entities are polled in parallel.
	var haCalls atomic.Int64
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		haCalls.Add(1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer ha.Close()

	var logged bytes.Buffer
	a := &app{
		cfg: config{
			haURL: ha.URL, haToken: "stale", relay: "switch.relay",
			camera: "camera.door", pollTimout: 2 * time.Second,
		},
		log:    slog.New(slog.NewTextHandler(&logged, nil)),
		client: ha.Client(),
		bell:   newDoorbellClient(dev.URL, "admin", "secret"),
	}

	first := a.fetchState(context.Background())
	if n := haCalls.Load(); n != 2 {
		t.Fatalf("first poll asked home assistant %d times, want 2", n)
	}
	if first.HAAuth != "unauthorized" {
		t.Fatalf("ha_auth = %q, want unauthorized", first.HAAuth)
	}
	if len(first.Errors) != 0 {
		t.Fatalf("errors = %v, want none even on the first poll", first.Errors)
	}

	// The second poll must not ask again: that is the whole point, one 401 per
	// second is what #20 is about.
	second := a.fetchState(context.Background())
	if n := haCalls.Load(); n != 2 {
		t.Fatalf("second poll asked home assistant again, calls = %d, want 2", n)
	}
	if second.HAAuth != "unauthorized" {
		t.Fatalf("ha_auth = %q, want unauthorized", second.HAAuth)
	}
	if second.Camera != "unauthorized" || second.Relay != "unauthorized" {
		t.Fatalf("camera/relay = %q/%q, want unauthorized", second.Camera, second.Relay)
	}
	if len(second.Errors) != 0 {
		t.Fatalf("errors = %v, want none: a parked token is a condition, not a failing source", second.Errors)
	}
	if second.Call != "idle" || !second.Online {
		t.Fatalf("call = %q online = %v, want idle and true: the doorbell still answers", second.Call, second.Online)
	}

	// The park used to read as a recovery, because errors[] emptied out on the
	// poll that stopped asking.
	out := logged.String()
	if strings.Contains(out, "recovered") {
		t.Fatalf("log claims a recovery, nothing recovered:\n%s", out)
	}
	if n := strings.Count(out, "parking it"); n != 1 {
		t.Fatalf("park logged %d times, want 1:\n%s", n, out)
	}
}

func TestHAAuthStateLetsTheTokenBackInAfterTheWait(t *testing.T) {
	var s haAuthState
	now := time.Now()
	if !s.allowed(now) {
		t.Fatal("allowed() = false on a fresh state, want true")
	}
	if !s.reject(now) {
		t.Fatal("reject() = false the first time, want true so it is logged once")
	}
	if s.reject(now) {
		t.Fatal("reject() = true twice, want false: the log line must not repeat")
	}
	if s.allowed(now.Add(haRetryAfter - time.Second)) {
		t.Fatal("allowed() = true before the wait is over, want false")
	}
	if !s.allowed(now.Add(haRetryAfter)) {
		t.Fatal("allowed() = false after the wait, want true: a new token must be picked up without a restart")
	}
	s.accept()
	if !s.allowed(now) {
		t.Fatal("allowed() = false after accept(), want true")
	}
}

func TestDoorbellCallSignal(t *testing.T) {
	var method, path, body string
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		fmt.Fprint(w, `{"statusCode":1,"statusString":"OK","subStatusCode":"ok"}`)
	})
	defer dev.Close()

	bell := newDoorbellClient(dev.URL, "admin", "secret")
	if err := bell.callSignal(context.Background(), "answer"); err != nil {
		t.Fatalf("callSignal() = %v, want nil", err)
	}
	if method != http.MethodPut {
		t.Errorf("method = %s, want PUT", method)
	}
	if want := "/ISAPI/VideoIntercom/callSignal"; path != want {
		t.Errorf("path = %s, want %s", path, want)
	}
	if want := `{"CallSignal":{"cmdType":"answer"}}`; body != want {
		t.Errorf("body = %s, want %s", body, want)
	}
}

// The shapes below are what the real DS-KV6113-WPE1(C) on FW V3.7.0 build
// 250929 returns, captured with no call in progress. It rejects with an HTTP
// error here rather than 200 plus an error document, but the door endpoint does
// the latter, so neither signal is checked on its own.
func TestDoorbellCallSignalRejections(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"unknown command", http.StatusBadRequest,
			`{"statusCode":6,"statusString":"InvalidContent","subStatusCode":"badJsonContent","errorMsg":"cmdType"}`},
		// No "notSupport" in this one on purpose: the old substring check
		// looked for exactly that word and waved everything else through.
		{"error document with 200", http.StatusOK,
			`{"statusCode":4,"statusString":"Invalid Operation","subStatusCode":"invalidOperation"}`},
		{"no status at all", http.StatusOK, `{"CallSignal":{"cmdType":"answer"}}`},
		{"not even json", http.StatusOK, `<html>410 Gone</html>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			defer dev.Close()

			bell := newDoorbellClient(dev.URL, "admin", "secret")
			err := bell.callSignal(context.Background(), "answer")
			if err == nil {
				t.Fatalf("callSignal() = nil, want an error for %s", tc.body)
			}
			if !strings.Contains(err.Error(), "callSignal answer") {
				t.Errorf("error does not name the command: %v", err)
			}
		})
	}
}

func TestDoorbellDoorCommands(t *testing.T) {
	for _, cmd := range []string{"close", "alwaysOpen", "resume"} {
		var got string
		dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			got = string(body)
			fmt.Fprint(w, `<ResponseStatus><statusString>OK</statusString></ResponseStatus>`)
		})
		bell := newDoorbellClient(dev.URL, "admin", "secret")
		if err := bell.doorCommand(context.Background(), cmd); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		if !strings.Contains(got, "<cmd>"+cmd+"</cmd>") {
			t.Errorf("%s: body = %q", cmd, got)
		}
		dev.Close()
	}
	bell := newDoorbellClient("http://127.0.0.1:1", "admin", "secret")
	if err := bell.doorCommand(context.Background(), "bogus"); err == nil {
		t.Fatal("bogus command accepted")
	}
}

func TestActionDoorCommandsNeedADoorbell(t *testing.T) {
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, action := range []string{"close", "alwaysOpen", "resume"} {
		rec := postAction(t, a, action)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", action, rec.Code)
		}
	}
}
