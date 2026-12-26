package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// doorbellAlert is one event read from the doorbell's alertStream, reduced to
// what a client needs to show: what happened, when, and for access events the
// major/minor code and the device that reported it.
type doorbellAlert struct {
	Type   string `json:"type"`
	State  string `json:"state,omitempty"`
	Time   string `json:"time,omitempty"`
	Major  int    `json:"major,omitempty"`
	Minor  int    `json:"minor,omitempty"`
	Serial int64  `json:"serial,omitempty"`
	Device string `json:"device,omitempty"`
	Text   string `json:"text,omitempty"`
}

// rawAlert is the device document as sent. AccessControllerEvent carries the
// access details nested under its own name; currentEvent is false for the
// backlog the device replays when a stream is opened and true for live events.
type rawAlert struct {
	EventType        string `json:"eventType"`
	EventState       string `json:"eventState"`
	DateTime         string `json:"dateTime"`
	EventDescription string `json:"eventDescription"`
	AccessController struct {
		DeviceName     string `json:"deviceName"`
		MajorEventType int    `json:"majorEventType"`
		SubEventType   int    `json:"subEventType"`
		SerialNo       int64  `json:"serialNo"`
		CurrentEvent   *bool  `json:"currentEvent"`
	} `json:"AccessControllerEvent"`
}

func (r rawAlert) toAlert() (doorbellAlert, bool) {
	acc := r.AccessController
	if acc.CurrentEvent != nil && !*acc.CurrentEvent {
		return doorbellAlert{}, false
	}
	return doorbellAlert{
		Type:   r.EventType,
		State:  r.EventState,
		Time:   r.DateTime,
		Major:  acc.MajorEventType,
		Minor:  acc.SubEventType,
		Serial: acc.SerialNo,
		Device: acc.DeviceName,
		Text:   r.EventDescription,
	}, r.EventType != ""
}

// parseAlertStream reads the multipart alertStream. The device's framing is
// not a clean multipart document (it repeats the Content-Type header between
// parts and omits the closing boundary), so instead of a multipart.Reader it
// follows the one line that always precedes a body: Content-Length, then a
// blank line, then exactly that many bytes of JSON.
func parseAlertStream(r io.Reader, emit func(doorbellAlert)) error {
	br := bufio.NewReader(r)
	length := 0
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				return io.EOF
			}
			return err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if v, ok := strings.CutPrefix(trimmed, "Content-Length:"); ok {
			n, convErr := strconv.Atoi(strings.TrimSpace(v))
			if convErr != nil || n < 0 || n > 4<<20 {
				length = 0
				continue
			}
			length = n
			continue
		}
		if trimmed != "" || length == 0 {
			continue
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(br, body); err != nil {
			return err
		}
		length = 0
		var raw rawAlert
		if err := json.Unmarshal(body, &raw); err != nil {
			continue
		}
		if ev, ok := raw.toAlert(); ok {
			emit(ev)
		}
	}
}

// alertHub runs one alertStream reader while at least one client is listening
// and fans every event out to them. A client that cannot keep up loses the
// oldest queued event, never the connection: an alert is news, not state.
//
// The station takes a single alertStream at a time and answers any other with
// 500 deviceError until it lets the previous one go (#89). So the reader stays
// up for [alertLinger] after the last client leaves, a new reader waits for the
// old one to finish, and failures back off instead of hammering the station.
type alertHub struct {
	log  *slog.Logger
	bell *doorbellClient
	// linger keeps the stream open this long after the last client leaves.
	linger time.Duration

	mu     sync.Mutex
	subs   map[chan doorbellAlert]bool
	cancel context.CancelFunc // non-nil while a reader is wanted
	done   chan struct{}      // closed when the current reader has finished
	idle   *time.Timer
}

const (
	alertLinger     = time.Minute
	alertBackoffMin = 2 * time.Second
	alertBackoffMax = 30 * time.Second
)

func newAlertHub(log *slog.Logger, bell *doorbellClient) *alertHub {
	return &alertHub{
		log:    log,
		bell:   bell,
		linger: alertLinger,
		subs:   make(map[chan doorbellAlert]bool),
	}
}

func (h *alertHub) subscribe() (<-chan doorbellAlert, func()) {
	ch := make(chan doorbellAlert, 16)

	h.mu.Lock()
	h.subs[ch] = true
	if h.idle != nil {
		h.idle.Stop()
		h.idle = nil
	}
	if h.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		h.cancel = cancel
		prev, done := h.done, make(chan struct{})
		h.done = done
		go func() {
			defer close(done)
			// The station would refuse a second stream: let the old one close.
			if prev != nil {
				<-prev
			}
			h.run(ctx)
		}()
	}
	h.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.subs, ch)
			if len(h.subs) > 0 || h.cancel == nil {
				return
			}
			if h.linger <= 0 {
				h.stopLocked()
				return
			}
			if h.idle == nil {
				h.idle = time.AfterFunc(h.linger, func() {
					h.mu.Lock()
					defer h.mu.Unlock()
					h.idle = nil
					if len(h.subs) == 0 {
						h.stopLocked()
					}
				})
			}
		})
	}
	return ch, unsubscribe
}

// close stops the reader now, without waiting out the linger.
func (h *alertHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.idle != nil {
		h.idle.Stop()
		h.idle = nil
	}
	h.stopLocked()
}

func (h *alertHub) stopLocked() {
	if h.cancel != nil {
		h.cancel()
		h.cancel = nil
	}
}

func (h *alertHub) publish(ev doorbellAlert) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
			// Full buffer: drop the oldest event so the newest still gets in.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func (h *alertHub) run(ctx context.Context) {
	wait := alertBackoffMin
	failures := 0
	for ctx.Err() == nil {
		began := time.Now()
		err := h.follow(ctx)
		if ctx.Err() != nil {
			return
		}
		// A stream that stayed up a while was healthy: start over gently.
		if time.Since(began) > alertBackoffMax {
			wait, failures = alertBackoffMin, 0
		}
		failures++
		// The first failure and then one in ten: a station that is still
		// holding a previous session answers 500 for a while.
		if failures == 1 || failures%10 == 0 {
			h.log.Warn("alert stream closed, reconnecting", "error", err, "failures", failures, "retry_in", wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, alertBackoffMax)
	}
}

func (h *alertHub) follow(ctx context.Context) error {
	res, err := h.bell.openAlertStream(ctx)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("alert stream: %s", res.Status)
	}
	return parseAlertStream(res.Body, h.publish)
}
