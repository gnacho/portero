package main

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// stateHub polls the doorbell state while at least one client is subscribed and
// broadcasts every change. One poller keeps the load on Home Assistant constant
// no matter how many clients are connected.
//
// A doorbell that rings with nobody listening still has to leave a trace: with
// always set (a Hikvision station polled over ISAPI) the poller keeps going
// with zero subscribers and the ring is logged as such (#99).
type stateHub struct {
	log      *slog.Logger
	fetch    func(context.Context) stateResponse
	interval time.Duration

	mu      sync.Mutex
	subs    map[chan stateResponse]bool
	last    *stateResponse
	running bool
	always  bool
	// lastListener is when a subscriber was last seen: connected or, when the
	// last one leaves, gone. Zero listeners and an old time is a deaf phone.
	lastListener time.Time
	stop         chan struct{}
}

func newStateHub(log *slog.Logger, fetch func(context.Context) stateResponse, interval time.Duration) *stateHub {
	return &stateHub{
		log:      log,
		fetch:    fetch,
		interval: interval,
		subs:     make(map[chan stateResponse]bool),
		stop:     make(chan struct{}),
	}
}

// keepPolling makes the hub poll even with no subscriber and starts it now.
func (h *stateHub) keepPolling() {
	h.mu.Lock()
	h.always = true
	start := !h.running
	h.running = true
	h.mu.Unlock()
	if start {
		go h.run()
	}
}

// close stops the poller for good.
func (h *stateHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.stop:
	default:
		close(h.stop)
	}
}

// listeners reports how many streams are listening and when one was last seen.
func (h *stateHub) listeners() (int, time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs), h.lastListener
}

// subscribe registers a client. The returned cancel function removes it; the
// channel is never closed so the poller can send without checking membership.
//
// The buffer holds exactly one state, the current one. A client that cannot
// keep up should fall behind by losing intermediate states, never by losing the
// latest one: nobody needs to know the door was idle four seconds ago, and
// everybody needs to know it is ringing now.
func (h *stateHub) subscribe() (<-chan stateResponse, func()) {
	ch := make(chan stateResponse, 1)

	h.mu.Lock()
	h.subs[ch] = false
	h.lastListener = time.Now()
	start := !h.running
	h.running = true
	h.mu.Unlock()

	if start {
		go h.run()
	}

	cancel := func() {
		h.mu.Lock()
		delete(h.subs, ch)
		if len(h.subs) == 0 {
			h.lastListener = time.Now()
		}
		h.mu.Unlock()
	}
	return ch, cancel
}

func (h *stateHub) run() {
	for {
		select {
		case <-h.stop:
			return
		default:
		}
		h.mu.Lock()
		if len(h.subs) == 0 && !h.always {
			h.running = false
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()

		state := h.fetch(context.Background())

		h.mu.Lock()
		changed := h.last == nil ||
			h.last.Call != state.Call ||
			h.last.Camera != state.Camera ||
			h.last.Relay != state.Relay ||
			h.last.Online != state.Online ||
			h.last.HAAuth != state.HAAuth
		if changed {
			h.last = &state
			h.log.Info("call state changed", "call", state.Call, "subscribers", len(h.subs))
			// The phone failed to hear the doorbell (hung listener, no phone at
			// all): at least the ring is on the record and says nobody was there.
			if state.Call == "ringing" && len(h.subs) == 0 {
				h.log.Warn("ring with no listener")
			}
		}
		// Every subscriber gets the current state at least once; after that,
		// only changes are sent.
		for ch, sent := range h.subs {
			if !changed && sent {
				continue
			}
			// Replace whatever the client has not picked up yet. Dropping the
			// new state instead, which is what a plain non-blocking send does,
			// loses it for good: h.last has already moved on, so the next poll
			// sees no change and sends nothing.
			select {
			case <-ch:
			default:
			}
			ch <- state
			h.subs[ch] = true
		}
		h.mu.Unlock()

		select {
		case <-h.stop:
			return
		case <-time.After(h.interval):
		}
	}
}
