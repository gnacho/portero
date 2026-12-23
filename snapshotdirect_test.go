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

// snapSources stands in for both the doorbell (ISAPI picture) and go2rtc
// (frame.jpeg), counting who answered.
func snapSources(t *testing.T, bellStatus int) (bell *httptest.Server, go2rtc *httptest.Server, go2rtcCalls *atomic.Int64) {
	t.Helper()
	var bellCalls atomic.Int64
	bell = fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ISAPI/Streaming/channels/101/picture" {
			http.NotFound(w, r)
			return
		}
		bellCalls.Add(1)
		if bellStatus != http.StatusOK {
			http.Error(w, "nope", bellStatus)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = io.WriteString(w, "\xff\xd8\xff\xe0jpeg-from-doorbell")
	})
	t.Cleanup(bell.Close)
	go2rtcCalls = &atomic.Int64{}
	go2rtc = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		go2rtcCalls.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = io.WriteString(w, "\xff\xd8\xff\xe0jpeg-from-go2rtc")
	}))
	t.Cleanup(go2rtc.Close)
	return bell, go2rtc, go2rtcCalls
}

func directSnapshotApp(t *testing.T, bellURL, go2rtcURL, devices string) *app {
	t.Helper()
	a, err := newApp(config{
		listen: "127.0.0.1:0", haURL: "http://127.0.0.1:1", go2rtcURL: go2rtcURL,
		stream: "s1", camera: "camera.door", relay: "switch.relay",
		doorURL: bellURL, doorUser: "admin", doorPass: "secret",
		authUser: "nacho", authPass: "secret", pollTimout: 2 * time.Second,
		devicesRaw: devices, openPulse: 10 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestSnapshotComesFromTheDoorbell(t *testing.T) {
	bell, go2rtc, go2rtcCalls := snapSources(t, http.StatusOK)
	a := directSnapshotApp(t, bell.URL, go2rtc.URL, `[{"id":"portero","kind":"doorbell","stream":"s1"}]`)

	rec := httptest.NewRecorder()
	a.handleSnapshot(rec, httptest.NewRequest(http.MethodGet, "/api/snapshot.jpg", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "jpeg-from-doorbell") {
		t.Fatalf("body = %q, want the doorbell picture", rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("content type = %q", rec.Header().Get("Content-Type"))
	}
	if n := go2rtcCalls.Load(); n != 0 {
		t.Fatalf("go2rtc was asked %d times when the doorbell answered", n)
	}
}

func TestSnapshotFallsBackToGo2rtcWhenTheDoorbellRefuses(t *testing.T) {
	bell, go2rtc, _ := snapSources(t, http.StatusInternalServerError)
	a := directSnapshotApp(t, bell.URL, go2rtc.URL, `[{"id":"portero","kind":"doorbell","stream":"s1"}]`)

	rec := httptest.NewRecorder()
	a.handleSnapshot(rec, httptest.NewRequest(http.MethodGet, "/api/snapshot.jpg", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "jpeg-from-go2rtc") {
		t.Fatalf("status = %d body = %q, want the go2rtc frame", rec.Code, rec.Body.String())
	}
}

func TestDeviceSnapshotUsesTheDoorbellForItsOwnDevice(t *testing.T) {
	bell, go2rtc, go2rtcCalls := snapSources(t, http.StatusOK)
	a := directSnapshotApp(t, bell.URL, go2rtc.URL,
		`[{"id":"portero","kind":"doorbell","stream":"s1"},{"id":"jardin","kind":"camera","stream":"s2"}]`)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/devices/portero/snapshot.jpg", nil)
	r.SetPathValue("id", "portero")
	a.handleDeviceSnapshot(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "jpeg-from-doorbell") {
		t.Fatalf("doorbell thumbnail = %d %q, want the doorbell picture", rec.Code, rec.Body.String())
	}
	if n := go2rtcCalls.Load(); n != 0 {
		t.Fatalf("go2rtc was asked %d times for the doorbell thumbnail", n)
	}

	rec = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/api/devices/jardin/snapshot.jpg", nil)
	r.SetPathValue("id", "jardin")
	a.handleDeviceSnapshot(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "jpeg-from-go2rtc") {
		t.Fatalf("camera thumbnail = %d %q, want the go2rtc frame", rec.Code, rec.Body.String())
	}
}
