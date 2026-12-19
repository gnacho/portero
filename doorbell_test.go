package main

import (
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

// The digest transport replays the request after the challenge, so a fake
// device has to answer 401 once before serving the real response.
func fakeDoorbell(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	var seen bool
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !seen {
			seen = true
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
