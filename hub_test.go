package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func quietHub(fetch func(context.Context) stateResponse, interval time.Duration) *stateHub {
	return newStateHub(slog.New(slog.NewTextHandler(io.Discard, nil)), fetch, interval)
}

// A client that stops reading for a few polls must still end up on the current
// state. Before, the broadcast was a plain non-blocking send: the new state was
// dropped, h.last had already moved on, so the next poll saw no change and sent
// nothing. The ring was lost permanently, however long the client waited.
func TestHubKeepsASlowClientOnTheLatestState(t *testing.T) {
	states := []string{"idle", "onCall", "idle", "onCall", "idle", "ringing"}
	var polls atomic.Int64
	hub := quietHub(func(context.Context) stateResponse {
		i := int(polls.Add(1)) - 1
		return stateResponse{Call: states[min(i, len(states)-1)], Online: true}
	}, time.Millisecond)

	events, cancel := hub.subscribe()
	defer cancel()

	// Do not read anything until every scripted state has been polled, so the
	// ring is broadcast while the client is busy.
	deadline := time.Now().Add(5 * time.Second)
	for polls.Load() <= int64(len(states)) {
		if time.Now().After(deadline) {
			t.Fatal("the poller never got through the scripted states")
		}
		time.Sleep(2 * time.Millisecond)
	}

	select {
	case got := <-events:
		if got.Call != "ringing" {
			t.Fatalf("slow client saw %q, want the latest state %q", got.Call, "ringing")
		}
	case <-time.After(time.Second):
		t.Fatal("slow client got nothing at all")
	}
}

// The token going bad has to reach a connected page: it is the one thing that
// makes the camera stop working, and it changes nothing else in the state.
func TestHubBroadcastsTheTokenGoingBad(t *testing.T) {
	var polls atomic.Int64
	hub := quietHub(func(context.Context) stateResponse {
		res := stateResponse{Call: "idle", Online: true}
		if polls.Add(1) > 1 {
			res.HAAuth = "unauthorized"
		}
		return res
	}, time.Millisecond)

	events, cancel := hub.subscribe()
	defer cancel()

	timeout := time.After(2 * time.Second)
	for {
		select {
		case got := <-events:
			if got.HAAuth == "unauthorized" {
				return
			}
		case <-timeout:
			t.Fatal("ha_auth never reached the client: it is not part of the change check")
		}
	}
}

// safeBuffer collects logs written from the poller goroutine.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// With nobody subscribed a ring still has to leave a trace: the poller keeps
// going and the ring is logged as heard by nobody (#99).
func TestHubKeepsPollingWithNoListenerAndLogsTheRing(t *testing.T) {
	var logs safeBuffer
	var polls atomic.Int64
	hub := newStateHub(slog.New(slog.NewTextHandler(&logs, nil)), func(context.Context) stateResponse {
		if polls.Add(1) < 4 {
			return stateResponse{Call: "idle", Online: true}
		}
		return stateResponse{Call: "ringing", Online: true}
	}, time.Millisecond)
	hub.keepPolling()
	defer hub.close()

	deadline := time.Now().Add(3 * time.Second)
	for polls.Load() < 6 {
		if time.Now().After(deadline) {
			t.Fatalf("the poller stopped with no listener: %d polls", polls.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "ring with no listener") {
		t.Fatalf("the ring was not logged with no listener:\n%s", logs.String())
	}
}

// A monitor can tell a phone that went deaf: listeners drops to zero and
// last_listener_at stops moving.
func TestHubReportsListenersAndWhenTheLastOneLeft(t *testing.T) {
	hub := quietHub(func(context.Context) stateResponse {
		return stateResponse{Call: "idle", Online: true}
	}, time.Millisecond)
	hub.keepPolling()
	defer hub.close()

	if n, at := hub.listeners(); n != 0 || !at.IsZero() {
		t.Fatalf("before any listener: listeners=%d last=%v, want 0 and zero time", n, at)
	}
	_, cancel := hub.subscribe()
	if n, at := hub.listeners(); n != 1 || time.Since(at) > time.Second {
		t.Fatalf("with a listener: listeners=%d last=%v", n, at)
	}
	cancel()
	if n, at := hub.listeners(); n != 0 || time.Since(at) > time.Second {
		t.Fatalf("after the listener left: listeners=%d last=%v, want 0 and just now", n, at)
	}
}
