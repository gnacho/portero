package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func haOnlyApp(ha *httptest.Server) *app {
	return &app{
		cfg: config{
			haURL: ha.URL, haToken: "tok", callState: "sensor.call",
			camera: "camera.door", relay: "switch.relay", pollTimout: 2 * time.Second,
		},
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		client: ha.Client(),
	}
}

// Without a doorbell, a refused token used to become the call state itself, and
// both clients ring on anything they do not know as idle.
func TestRefusedTokenIsNotACall(t *testing.T) {
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer ha.Close()
	a := haOnlyApp(ha)

	for i, poll := range []string{"refused", "parked"} {
		st := a.fetchState(context.Background())
		if st.Call != "unknown" {
			t.Fatalf("poll %d (%s): call = %q, want unknown", i, poll, st.Call)
		}
		if st.HAAuth != "unauthorized" {
			t.Fatalf("poll %d (%s): ha_auth = %q, want unauthorized", i, poll, st.HAAuth)
		}
	}
}

// The sensor value goes through the same mapping as the doorbell's, so the
// buttons and the app see the words they look for.
func TestHomeAssistantCallStateIsNormalised(t *testing.T) {
	cases := map[string]string{
		"idle":     "idle",
		"ring":     "ringing",
		"Ringing":  "ringing",
		"answered": "onCall",
		"on_call":  "onCall",
	}
	for raw, want := range cases {
		t.Run(raw, func(t *testing.T) {
			ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				state := "off"
				if r.URL.Path == "/api/states/sensor.call" {
					state = raw
				}
				fmt.Fprintf(w, `{"entity_id":"x","state":%q}`, state)
			}))
			defer ha.Close()
			if got := haOnlyApp(ha).fetchState(context.Background()).Call; got != want {
				t.Fatalf("call = %q, want %q", got, want)
			}
		})
	}
}

// A source that fails keeps reporting unknown, not idle: the page shows the
// failure instead of claiming the door is quiet.
func TestFailingCallSensorStaysUnknown(t *testing.T) {
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer ha.Close()
	st := haOnlyApp(ha).fetchState(context.Background())
	if st.Call != "unknown" || len(st.Errors) == 0 {
		t.Fatalf("call = %q errors = %v, want unknown with an error", st.Call, st.Errors)
	}
}
