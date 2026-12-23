package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
	defer dev.Close()

	hub := newAlertHub(slog.New(slog.NewTextHandler(io.Discard, nil)), newDoorbellClient(dev.URL, "admin", "secret"))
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
