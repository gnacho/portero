package main

import (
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

var alertSample = func() string {
	videoloss := `{"eventType":"videoloss","eventState":"inactive","dateTime":"2026-12-24T00:07:47+01:00","eventDescription":"videoloss alarm"}`
	backlog := `{"eventType":"AccessControllerEvent","eventState":"active","dateTime":"2026-12-23T19:10:42+01:00","AccessControllerEvent":{"deviceName":"temiscira","majorEventType":3,"subEventType":1024,"serialNo":175355,"currentEvent":false}}`
	live := `{"eventType":"AccessControllerEvent","eventState":"active","dateTime":"2026-12-24T00:10:01+01:00","AccessControllerEvent":{"deviceName":"temiscira","majorEventType":5,"subEventType":92,"serialNo":175400,"currentEvent":true}}`
	part := func(body string) string {
		return fmt.Sprintf("--MIME_boundary\r\nContent-Type: application/json; charset=\"UTF-8\"\r\nContent-Length: %d\r\n\r\n%s\r\n", len(body), body)
	}
	// The device repeats the multipart header between parts and omits the
	// closing boundary; the parser must cope with both, which is why the
	// sample reproduces them.
	repeated := "Content-Type: multipart/form-data; boundary=MIME_boundary\r\n"
	return part(videoloss) + repeated + strings.Replace(part(backlog), "--MIME_boundary\r\n", "--MIME_boundary\r\nContent-Disposition: form-data; name=\"AccessControllerEvent\"\r\n", 1) +
		"--MIME_boundary--\r\n" + repeated + strings.Replace(part(live), "--MIME_boundary\r\n", "--MIME_boundary\r\nContent-Disposition: form-data; name=\"AccessControllerEvent\"\r\n", 1)
}()

func alertFrames(events []string) string {
	var b strings.Builder
	for _, ev := range events {
		fmt.Fprintf(&b, "--MIME_boundary\r\nContent-Type: application/json; charset=\"UTF-8\"\r\nContent-Length: %d\r\n\r\n%s\r\n", len(ev), ev)
	}
	return b.String()
}

func TestParseAlertStreamSkipsBacklogAndKeepsLiveEvents(t *testing.T) {
	var got []doorbellAlert
	err := parseAlertStream(strings.NewReader(alertSample), func(ev doorbellAlert) { got = append(got, ev) })
	if err != io.EOF {
		t.Fatalf("err = %v, want EOF", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2 (videoloss and the live one): %+v", len(got), got)
	}
	if got[0].Type != "videoloss" || got[0].State != "inactive" {
		t.Errorf("first = %+v, want the videoloss event", got[0])
	}
	live := got[1]
	if live.Type != "AccessControllerEvent" || live.Major != 5 || live.Minor != 92 ||
		live.Serial != 175400 || live.Device != "temiscira" || live.Time != "2026-12-24T00:10:01+01:00" {
		t.Errorf("live = %+v", live)
	}
}

func TestAlertHubForwardsEventsFromTheDoorbell(t *testing.T) {
	live := `{"eventType":"AccessControllerEvent","eventState":"active","dateTime":"2026-12-24T00:10:01+01:00","AccessControllerEvent":{"deviceName":"temiscira","majorEventType":5,"subEventType":92,"serialNo":175400,"currentEvent":true}}`
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ISAPI/Event/notification/alertStream" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "multipart/form-data; boundary=MIME_boundary")
		fmt.Fprint(w, alertFrames([]string{live}))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	t.Cleanup(dev.Close)

	hub := newAlertHub(slog.New(slog.NewTextHandler(io.Discard, nil)), newDoorbellClient(dev.URL, "admin", "secret"))
	t.Cleanup(hub.close)
	ch, cancel := hub.subscribe()
	defer cancel()

	select {
	case ev := <-ch:
		if ev.Type != "AccessControllerEvent" || ev.Major != 5 || ev.Minor != 92 {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event arrived from the alert stream")
	}
}

func TestAlertEndpointNeedsADoorbell(t *testing.T) {
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rec := httptest.NewRecorder()
	a.handleAlerts(rec, httptest.NewRequest(http.MethodGet, "/api/alerts", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// singleSessionDoorbell behaves like the DS-KV6113: one alertStream at a time,
// any other gets 500 deviceError. Every accepted stream sends one live event.
func singleSessionDoorbell(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	live := `{"eventType":"AccessControllerEvent","eventState":"active","dateTime":"2026-12-24T00:10:01+01:00","AccessControllerEvent":{"deviceName":"temiscira","majorEventType":5,"subEventType":92,"serialNo":175400,"currentEvent":true}}`
	var active, opened atomic.Int32
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ISAPI/Event/notification/alertStream" {
			http.NotFound(w, r)
			return
		}
		if !active.CompareAndSwap(0, 1) {
			http.Error(w, "<statusString>Device Error</statusString>", http.StatusInternalServerError)
			return
		}
		defer active.Store(0)
		opened.Add(1)
		w.Header().Set("Content-Type", "multipart/form-data; boundary=MIME_boundary")
		fmt.Fprint(w, alertFrames([]string{live}))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	t.Cleanup(dev.Close)
	return dev, &opened
}

func waitAlert(t *testing.T, ch <-chan doorbellAlert, within time.Duration) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(within):
		t.Fatal("no event arrived from the alert stream")
	}
}

func TestAlertHubKeepsOneStreamAcrossQuickReconnects(t *testing.T) {
	dev, opened := singleSessionDoorbell(t)
	hub := newAlertHub(slog.New(slog.NewTextHandler(io.Discard, nil)), newDoorbellClient(dev.URL, "admin", "secret"))
	t.Cleanup(hub.close)
	ch, cancel := hub.subscribe()
	waitAlert(t, ch, 3*time.Second)
	// A phone opening and closing the call screen: the stream must survive.
	for range 5 {
		cancel()
		_, cancel = hub.subscribe()
	}
	defer cancel()
	// Long enough for a reader that did restart to get past the station's
	// 500 and the first backoff and open a second stream.
	time.Sleep(3500 * time.Millisecond)
	if n := opened.Load(); n != 1 {
		t.Fatalf("opened %d streams, want 1: quick reconnects must reuse the stream", n)
	}
}

func TestAlertHubResubscribeRightAfterStopStillGetsAStream(t *testing.T) {
	dev, _ := singleSessionDoorbell(t)
	hub := newAlertHub(slog.New(slog.NewTextHandler(io.Discard, nil)), newDoorbellClient(dev.URL, "admin", "secret"))
	t.Cleanup(hub.close)
	hub.linger = 0
	ch, cancel := hub.subscribe()
	waitAlert(t, ch, 3*time.Second)
	cancel()
	// Straight back in, while the old reader may still be closing.
	ch, cancel = hub.subscribe()
	defer cancel()
	waitAlert(t, ch, 8*time.Second)
}
