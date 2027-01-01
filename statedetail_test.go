package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// detailDoorbell answers the three reads a state poll makes.
func detailDoorbell(t *testing.T) *httptest.Server {
	t.Helper()
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ISAPI/VideoIntercom/callStatus":
			fmt.Fprint(w, `{"CallStatus":{"status":"idle"}}`)
		case "/ISAPI/VideoIntercom/callerInfo":
			fmt.Fprint(w, `{"CallerInfo":{"buildingNo":1,"floorNo":2,"zoneNo":3,"unitNo":4,"devNo":5,"devType":5,"lockNum":1,"status":"idle"}}`)
		case "/ISAPI/AccessControl/AcsWorkStatus":
			fmt.Fprint(w, `{"AcsWorkStatus":{"doorLockStatus":[0],"doorStatus":[4],"magneticStatus":[1],"netStatus":"connect"}}`)
		default:
			http.NotFound(w, r)
		}
	})
	t.Cleanup(dev.Close)
	return dev
}

func detailApp(url string) *app {
	return &app{
		cfg:  config{pollTimout: 2 * time.Second},
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		bell: newDoorbellClient(url, "admin", "secret"),
	}
}

func TestStateCarriesCallerAndDoorFromTheDoorbell(t *testing.T) {
	a := detailApp(detailDoorbell(t).URL)
	st := a.fetchState(context.Background())
	if st.Caller == nil {
		t.Fatal("caller missing")
	}
	if st.Caller.Building != 1 || st.Caller.Floor != 2 || st.Caller.Zone != 3 || st.Caller.Unit != 4 ||
		st.Caller.Device != 5 || st.Caller.DevType != 5 || st.Caller.LockNum != 1 || st.Caller.Status != "idle" {
		t.Fatalf("caller = %+v", *st.Caller)
	}
	if st.Door == nil {
		t.Fatal("door missing")
	}
	if st.Door.Lock != 0 || st.Door.Status != 4 || st.Door.Magnet != 1 || st.Door.Net != "connect" {
		t.Fatalf("door = %+v", *st.Door)
	}
	if !st.Online {
		t.Fatal("online = false, the poll's sources answered")
	}
}

// A device without these endpoints is still online and rings as before: the
// two fields are simply absent and no error is added.
func TestStateOmitsDetailWhenTheDoorbellHasNoEndpoints(t *testing.T) {
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ISAPI/VideoIntercom/callStatus" {
			fmt.Fprint(w, `{"CallStatus":{"status":"idle"}}`)
			return
		}
		http.NotFound(w, r)
	})
	defer dev.Close()
	st := detailApp(dev.URL).fetchState(context.Background())
	if st.Call != "idle" || !st.Online {
		t.Fatalf("call = %q online = %v, want a normal poll", st.Call, st.Online)
	}
	if st.Caller != nil || st.Door != nil {
		t.Fatalf("caller = %+v door = %+v, want both omitted", st.Caller, st.Door)
	}
	if len(st.Errors) != 0 {
		t.Fatalf("errors = %v, want none", st.Errors)
	}
}

// A unit that hangs on the detail still rings at once, with the last detail known.
func TestStateRingsWithoutWaitingForTheDetail(t *testing.T) {
	var ringing atomic.Bool
	release := make(chan struct{})
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ISAPI/VideoIntercom/callStatus" {
			status := "idle"
			if ringing.Load() {
				status = "ringing"
			}
			fmt.Fprintf(w, `{"CallStatus":{"status":%q}}`, status)
			return
		}
		if ringing.Load() {
			<-release
			return
		}
		if r.URL.Path == "/ISAPI/VideoIntercom/callerInfo" {
			fmt.Fprint(w, `{"CallerInfo":{"buildingNo":7,"status":"idle"}}`)
			return
		}
		http.NotFound(w, r)
	})
	defer dev.Close()
	defer close(release)
	a := detailApp(dev.URL)
	a.cfg.pollTimout = 5 * time.Second
	if st := a.fetchState(context.Background()); st.Caller == nil {
		t.Fatal("caller missing")
	}
	ringing.Store(true)
	start := time.Now()
	st := a.fetchState(context.Background())
	if took := time.Since(start); st.Call != "ringing" || took > 2*time.Second {
		t.Fatalf("call = %q after %v", st.Call, took)
	}
	if st.Caller == nil || st.Caller.Building != 7 {
		t.Fatalf("caller = %+v, want the last one known", st.Caller)
	}
}
