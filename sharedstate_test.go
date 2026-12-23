package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingDoorbell answers callStatus and counts the polls that got through the
// digest challenge, which is what the device pays for.
func countingDoorbell(t *testing.T, delay time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var polls atomic.Int64
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		// Only callStatus is counted: the same poll asks the doorbell for
		// caller info and door status too, and those are not what the
		// shared-poll tests are about.
		if r.URL.Path != "/ISAPI/VideoIntercom/callStatus" {
			http.NotFound(w, r)
			return
		}
		polls.Add(1)
		time.Sleep(delay)
		fmt.Fprint(w, `{"CallStatus":{"status":"idle"}}`)
	})
	t.Cleanup(dev.Close)
	return dev, &polls
}

func bellOnlyApp(url string) *app {
	return &app{
		cfg:  config{pollTimout: 2 * time.Second},
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		bell: newDoorbellClient(url, "admin", "secret"),
	}
}

func TestConcurrentStateRequestsShareOnePoll(t *testing.T) {
	dev, polls := countingDoorbell(t, 100*time.Millisecond)
	a := bellOnlyApp(dev.URL)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			a.handleState(rec, httptest.NewRequest(http.MethodGet, "/api/state", nil))
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d", rec.Code)
			}
		}()
	}
	wg.Wait()
	if n := polls.Load(); n != 1 {
		t.Fatalf("eight concurrent requests polled the doorbell %d times, want 1", n)
	}
}

func TestSharedStateExpires(t *testing.T) {
	dev, polls := countingDoorbell(t, 0)
	a := bellOnlyApp(dev.URL)

	a.sharedState(context.Background())
	a.sharedState(context.Background())
	if n := polls.Load(); n != 1 {
		t.Fatalf("a second request inside the TTL polled again, polls = %d", n)
	}
	time.Sleep(stateTTL + 50*time.Millisecond)
	a.sharedState(context.Background())
	if n := polls.Load(); n != 2 {
		t.Fatalf("a request after the TTL did not poll, polls = %d", n)
	}
}

// A caller that hangs up must not poison the shared answer for the others.
func TestSharedStateSurvivesACancelledCaller(t *testing.T) {
	dev, _ := countingDoorbell(t, 50*time.Millisecond)
	a := bellOnlyApp(dev.URL)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if st := a.sharedState(ctx); st.Call != "idle" || !st.Online {
		t.Fatalf("call = %q online = %v, want idle and online despite the cancelled caller", st.Call, st.Online)
	}
}
