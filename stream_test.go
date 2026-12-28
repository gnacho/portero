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

// sseLines hands out the non-empty lines of an SSE response with a deadline.
type sseLines struct {
	ch   chan string
	done chan struct{}
}

func readSSE(t *testing.T, body io.Reader) *sseLines {
	t.Helper()
	l := &sseLines{ch: make(chan string, 32), done: make(chan struct{})}
	go func() {
		defer close(l.done)
		sc := bufio.NewScanner(body)
		for sc.Scan() {
			if s := sc.Text(); s != "" {
				l.ch <- s
			}
		}
	}()
	return l
}

func (l *sseLines) next(t *testing.T, what string) string {
	t.Helper()
	select {
	case s := <-l.ch:
		return s
	case <-l.done:
		t.Fatalf("stream ended while waiting for %s", what)
	case <-time.After(3 * time.Second):
		t.Fatalf("no %s within 3s", what)
	}
	return ""
}

// expectEvent requires an "event: <name>" line followed by its data line and
// returns the data line.
func (l *sseLines) expectEvent(t *testing.T, name string) string {
	t.Helper()
	if got := l.next(t, "event "+name); got != "event: "+name {
		t.Fatalf("got %q, want event: %s", got, name)
	}
	data := l.next(t, "data for "+name)
	if !strings.HasPrefix(data, "data: ") {
		t.Fatalf("got %q, want data for %s", data, name)
	}
	return data
}

// streamApp is an app with a state hub and an alert hub backed by a doorbell
// that never sends anything.
func streamApp(t *testing.T) *app {
	t.Helper()
	a := testApp(t, newFakeHA(t), "")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a.alerts = newAlertHub(log, silentAlertDoorbell(t))
	t.Cleanup(a.alerts.close)
	return a
}

func getStream(t *testing.T, h http.Handler) *http.Response {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if got := res.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content type = %q, want text/event-stream", got)
	}
	return res
}

func TestStreamCarriesStateAndAlertsAsTaggedEvents(t *testing.T) {
	a := streamApp(t)
	res := getStream(t, http.HandlerFunc(a.handleStream))
	lines := readSSE(t, res.Body)

	// A new subscriber gets the current state straight away.
	state := lines.expectEvent(t, "state")
	if !strings.Contains(state, `"call"`) {
		t.Fatalf("state = %q, want the call state", state)
	}

	a.alerts.publish(doorbellAlert{Type: "AccessControllerEvent", Major: 5, Minor: 21, Time: "2026-12-28T10:00:00+01:00"})
	alert := lines.expectEvent(t, "alert")
	if !strings.Contains(alert, `"minor":21`) {
		t.Fatalf("alert = %q, want the alert data", alert)
	}
}

// A token that may only open the door rings on call state but must not see
// door activity, the same rule /api/alerts enforces with 403.
func TestStreamHidesAlertsFromOpenScopeTokens(t *testing.T) {
	a := streamApp(t)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.handleStream(w, withPrincipal(r, principal{scope: scopeOpen}))
	})
	res := getStream(t, h)
	lines := readSSE(t, res.Body)

	lines.expectEvent(t, "state")

	a.alerts.mu.Lock()
	subs := len(a.alerts.subs)
	a.alerts.mu.Unlock()
	if subs != 0 {
		t.Fatalf("alert subscribers = %d, want 0 for an open-scope token", subs)
	}

	a.alerts.publish(doorbellAlert{Type: "AccessControllerEvent", Major: 5, Minor: 21})
	select {
	case s := <-lines.ch:
		t.Fatalf("open-scope stream got %q, want nothing", s)
	case <-time.After(200 * time.Millisecond):
	}
}

// The merged stream still works with a doorbell that has no alert hub yet.
func TestStreamWorksWithoutAlerts(t *testing.T) {
	a := testApp(t, newFakeHA(t), "")
	res := getStream(t, http.HandlerFunc(a.handleStream))
	lines := readSSE(t, res.Body)
	lines.expectEvent(t, "state")
}
