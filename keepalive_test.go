package main

import (
	"bufio"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Shorter than a minute woke the phone radio on mobile data: two streams at
// twenty seconds meant a packet every ten seconds, all day.
func TestKeepaliveIsGentleOnMobileData(t *testing.T) {
	if sseKeepalive < time.Minute {
		t.Fatalf("sseKeepalive = %v, want at least a minute", sseKeepalive)
	}
}

// silentAlertDoorbell answers the alertStream and never sends anything.
func silentAlertDoorbell(t *testing.T) *doorbellClient {
	t.Helper()
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ISAPI/Event/notification/alertStream" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "multipart/form-data; boundary=MIME_boundary")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	t.Cleanup(dev.Close)
	return newDoorbellClient(dev.URL, "admin", "secret")
}

// The comment is for silence. A stream that just sent an event must wait a
// whole interval before the next one, not keep the old grid.
func TestAlertKeepaliveRestartsAfterAnEvent(t *testing.T) {
	old := sseKeepalive
	sseKeepalive = 400 * time.Millisecond
	t.Cleanup(func() { sseKeepalive = old })

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := newAlertHub(log, silentAlertDoorbell(t))
	t.Cleanup(hub.close)
	a := &app{log: log, alerts: hub}
	srv := httptest.NewServer(http.HandlerFunc(a.handleAlerts))
	t.Cleanup(srv.Close)

	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })

	type line struct {
		at time.Time
		s  string
	}
	lines := make(chan line)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			if sc.Text() != "" {
				lines <- line{time.Now(), sc.Text()}
			}
		}
	}()
	next := func(what string) line {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stream ended while waiting for %s", what)
			}
			return l
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s within 5s", what)
		}
		var zero line
		return zero
	}

	first := next("first keepalive")
	if first.s != ": keepalive" {
		t.Fatalf("first line = %q, want a keepalive comment", first.s)
	}

	// Halfway through the next interval, publish an alert: the handler must
	// restart the timer, so the next keepalive lands a full interval later.
	time.Sleep(sseKeepalive / 2)
	hub.publish(doorbellAlert{Type: "AccessControllerEvent", Major: 5, Minor: 21, Time: "2026-12-28T10:00:00+01:00"})

	event := next("the event")
	if !strings.HasPrefix(event.s, "data: ") {
		t.Fatalf("got %q, want the event", event.s)
	}
	comment := next("keepalive after the event")
	if comment.s != ": keepalive" {
		t.Fatalf("got %q, want a keepalive comment", comment.s)
	}
	if gap := comment.at.Sub(event.at); gap < 3*sseKeepalive/4 {
		t.Fatalf("keepalive came %v after the event, want the timer restarted (%v)", gap, sseKeepalive)
	}
}
