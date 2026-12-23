package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// snapshotSources is one server playing both Home Assistant and go2rtc. It
// counts camera proxy requests and answers them with the given status.
func snapshotSources(t *testing.T, haStatus int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var proxied atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/camera_proxy/"):
			proxied.Add(1)
			if haStatus != http.StatusOK {
				http.Error(w, "nope", haStatus)
				return
			}
			_, _ = io.WriteString(w, "jpeg-from-ha")
		case r.URL.Path == "/api/frame.jpeg":
			_, _ = io.WriteString(w, "jpeg-from-go2rtc")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &proxied
}

func snapshotApp(t *testing.T, srv *httptest.Server, token string) *app {
	t.Helper()
	a, err := newApp(config{
		listen: "127.0.0.1:0", haURL: srv.URL, haToken: token, go2rtcURL: srv.URL,
		stream: "s1", camera: "camera.door", relay: "switch.relay",
		pollTimout: 2 * time.Second, devicesRaw: `[{"id":"jardin","camera":"camera.a","stream":"s2"}]`,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func getThumb(a *app) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/devices/jardin/snapshot.jpg", nil)
	r.SetPathValue("id", "jardin")
	a.handleDeviceSnapshot(rec, r)
	return rec
}

func TestDeviceSnapshotWithoutTokenSkipsHomeAssistant(t *testing.T) {
	srv, proxied := snapshotSources(t, http.StatusOK)
	rec := getThumb(snapshotApp(t, srv, ""))
	if n := proxied.Load(); n != 0 {
		t.Fatalf("asked home assistant %d times with no token", n)
	}
	if !strings.Contains(rec.Body.String(), "jpeg-from-go2rtc") {
		t.Fatalf("body = %q, want the go2rtc frame", rec.Body.String())
	}
}

// A refused token is parked here too: the first thumbnail pays the 401, the
// following ones go straight to go2rtc until the retry window passes.
func TestDeviceSnapshotParksARefusedToken(t *testing.T) {
	srv, proxied := snapshotSources(t, http.StatusUnauthorized)
	a := snapshotApp(t, srv, "revoked")
	for i := range 5 {
		rec := getThumb(a)
		if !strings.Contains(rec.Body.String(), "jpeg-from-go2rtc") {
			t.Fatalf("thumbnail %d body = %q, want the go2rtc frame", i+1, rec.Body.String())
		}
	}
	if n := proxied.Load(); n != 1 {
		t.Fatalf("asked home assistant %d times with a refused token, want 1", n)
	}
	if a.haAuth.allowed(time.Now()) {
		t.Fatal("the refused token was not parked")
	}
}
