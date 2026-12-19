package main

import (
	"context"
	"io"
	"log/slog"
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
