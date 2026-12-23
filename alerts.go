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
type alertHub struct {
	log  *slog.Logger
	bell *doorbellClient

	mu      sync.Mutex
	subs    map[chan doorbellAlert]bool
	cancel  context.CancelFunc
	running bool
}

func newAlertHub(log *slog.Logger, bell *doorbellClient) *alertHub {
	return &alertHub{
		log:  log,
		bell: bell,
		subs: make(map[chan doorbellAlert]bool),
	}
}

func (h *alertHub) subscribe() (<-chan doorbellAlert, func()) {
	ch := make(chan doorbellAlert, 16)

	h.mu.Lock()
	h.subs[ch] = true
	if !h.running {
		h.running = true
		ctx, cancel := context.WithCancel(context.Background())
		h.cancel = cancel
		go h.run(ctx)
	}
	h.mu.Unlock()

	unsubscribe := func() {
		h.mu.Lock()
		delete(h.subs, ch)
		if len(h.subs) == 0 && h.cancel != nil {
			h.cancel()
			h.cancel = nil
		}
		h.mu.Unlock()
	}
	return ch, unsubscribe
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
	const backoff = 2 * time.Second
	for ctx.Err() == nil {
		err := h.follow(ctx)
		if err != nil && ctx.Err() == nil {
			h.log.Warn("alert stream closed, reconnecting", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
	}
	h.mu.Lock()
	h.running = false
	h.mu.Unlock()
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
