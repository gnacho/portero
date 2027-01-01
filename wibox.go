package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// A Fermax Wi-Box door is served through wibox-daemon (the Home Assistant
// add-on that speaks the vendor protocol). The daemon URL and token stay here:
// the phone only ever talks to this server.

var (
	errWiboxAsleep       = errors.New("wibox: the doorbell is asleep")
	errWiboxCooldown     = errors.New("wibox: opened a moment ago")
	errWiboxUnauthorized = errors.New("wibox: the daemon rejected the token")
	errWiboxCloud        = errors.New("wibox: the vendor cloud failed")
)

const (
	// wiboxStatusTTL keeps the hub, which asks every second, from asking the
	// daemon every second: its answer only changes on the cloud check anyway.
	wiboxStatusTTL = 3 * time.Second
	// wiboxOpenBudget covers the daemon's own wait for the doorbell to wake
	// (remote_budget, 240 s by default) plus the open itself.
	wiboxOpenBudget = 6 * time.Minute
	// wiboxImageEvery bounds how often a live session refreshes the kept image.
	wiboxImageEvery = 10 * time.Second
)

// wiboxDaemonStatus is the part of wibox-daemon's /status this server reads.
type wiboxDaemonStatus struct {
	DeviceOnline   bool      `json:"device_online"`
	DevicesChecked time.Time `json:"devices_checked"`
	CloudOK        bool      `json:"cloud_ok"`
	CloudError     string    `json:"cloud_error"`
	VideoSession   bool      `json:"video_session"`
	VideoFrames    int       `json:"video_frames"`
	LastOpen       *struct {
		RC    int       `json:"rc"`
		Error string    `json:"error,omitempty"`
		At    time.Time `json:"at"`
	} `json:"last_open"`
}

// wiboxOpen is the outcome of the last open, as the app shows it.
type wiboxOpen struct {
	At    time.Time `json:"at"`
	OK    bool      `json:"ok"`
	Error string    `json:"error,omitempty"`
}

// wiboxState rides on /api/state for a Wi-Box door.
type wiboxState struct {
	// Awake is the vendor cloud's last word on the doorbell, or a live session.
	Awake     bool       `json:"awake"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	CloudOK   bool       `json:"cloud_ok"`
	Live      bool       `json:"live"`
	// Opening is true while an "open when it wakes up" waits for the doorbell.
	Opening  bool       `json:"opening"`
	LastOpen *wiboxOpen `json:"last_open,omitempty"`
	ImageAt  *time.Time `json:"image_at,omitempty"`
}

type wiboxClient struct {
	base, token, device string
	snapFile            string
	client              *http.Client
	long                *http.Client // only for /open, which must never be sent twice
	log                 *slog.Logger

	mu        sync.Mutex
	statusAt  time.Time
	status    wiboxDaemonStatus
	statusErr error
	image     []byte
	imageAt   time.Time
	grabbing  bool
	opening   bool
	ownOpen   *wiboxOpen
}

// singleUse returns the transport without connection reuse. net/http sends a GET
// again by itself when a reused connection drops before the answer, and the
// daemon opens the door on a GET.
func singleUse(transport http.RoundTripper) http.RoundTripper {
	t, ok := transport.(*http.Transport)
	if !ok {
		return transport
	}
	t = t.Clone()
	t.DisableKeepAlives = true
	return t
}

func newWiboxClient(base, token, device, snapFile string, transport http.RoundTripper, log *slog.Logger) *wiboxClient {
	w := &wiboxClient{
		base:     base,
		token:    token,
		device:   device,
		snapFile: snapFile,
		client:   &http.Client{Timeout: 20 * time.Second, Transport: transport},
		long:     &http.Client{Timeout: wiboxOpenBudget, Transport: singleUse(transport)},
		log:      log,
	}
	if snapFile != "" {
		if raw, err := os.ReadFile(snapFile); err == nil && len(raw) > 0 {
			if info, err := os.Stat(snapFile); err == nil {
				w.image, w.imageAt = raw, info.ModTime()
			}
		}
	}
	return w
}

func (w *wiboxClient) request(ctx context.Context, client *http.Client, path string, query url.Values) (*http.Response, error) {
	if w.device != "" && path == "/open" {
		query.Set("device", w.device)
	}
	u := w.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+w.token)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusUnauthorized {
		res.Body.Close()
		return nil, errWiboxUnauthorized
	}
	return res, nil
}

// daemonStatus answers from a short cache; a failed fetch is cached as well,
// so a daemon that is down costs one request per TTL, not one per caller.
func (w *wiboxClient) daemonStatus(ctx context.Context) (wiboxDaemonStatus, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.statusAt.IsZero() && time.Since(w.statusAt) < wiboxStatusTTL {
		return w.status, w.statusErr
	}
	st, err := w.fetchStatus(ctx)
	w.status, w.statusErr, w.statusAt = st, err, time.Now()
	return st, err
}

func (w *wiboxClient) fetchStatus(ctx context.Context) (wiboxDaemonStatus, error) {
	var st wiboxDaemonStatus
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := w.request(ctx, w.client, "/status", url.Values{})
	if err != nil {
		return st, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return st, fmt.Errorf("wibox status: %s", res.Status)
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&st)
	return st, err
}

func (w *wiboxClient) forgetStatus() {
	w.mu.Lock()
	w.statusAt = time.Time{}
	w.mu.Unlock()
}

// state builds the shared state for a Wi-Box door. It never rings: the daemon
// cannot tell a ring, so call stays idle and the app knows from capabilities.
func (w *wiboxClient) state(ctx context.Context) stateResponse {
	out := stateResponse{Call: "idle", Camera: "idle", Relay: "off", UpdatedAt: time.Now().UTC()}
	st, err := w.daemonStatus(ctx)
	if err != nil {
		out.Errors = []string{wiboxErrorText(err)}
		out.Wibox = w.snapshotState(wiboxDaemonStatus{})
		return out
	}
	out.Online = true
	if !st.CloudOK && st.CloudError != "" {
		out.Errors = []string{"nube de Fermax: " + st.CloudError}
	}
	if st.VideoSession && st.VideoFrames > 0 {
		w.refreshImageSoon()
	}
	out.Wibox = w.snapshotState(st)
	return out
}

func (w *wiboxClient) snapshotState(st wiboxDaemonStatus) *wiboxState {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := &wiboxState{
		Awake:   st.DeviceOnline || st.VideoSession,
		CloudOK: st.CloudOK,
		Live:    st.VideoSession,
		Opening: w.opening,
	}
	if !st.DevicesChecked.IsZero() {
		at := st.DevicesChecked
		s.CheckedAt = &at
	}
	// The newer of the daemon's record (Home Assistant may open too) and ours.
	if lo := st.LastOpen; lo != nil && !lo.At.IsZero() {
		s.LastOpen = &wiboxOpen{At: lo.At, OK: lo.RC == 0 && lo.Error == "", Error: lo.Error}
	}
	if w.ownOpen != nil && (s.LastOpen == nil || w.ownOpen.At.After(s.LastOpen.At)) {
		own := *w.ownOpen
		s.LastOpen = &own
	}
	if !w.imageAt.IsZero() {
		at := w.imageAt
		s.ImageAt = &at
	}
	return s
}

// openNow opens only if the doorbell is awake: wibox-daemon answers at once
// when its last cloud check saw it asleep.
func (w *wiboxClient) openNow(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	// The long client: the daemon may try the video session and then the
	// remote path, 28 s measured on the real doorbell (#97). ctx bounds it.
	err := w.open(ctx, w.long, url.Values{"wait": {"0"}})
	w.forgetStatus()
	return err
}

// openWhenAwake starts the long open in the background: the daemon waits for
// the doorbell to wake, which can take minutes, longer than a phone keeps a
// request open. The state reports it while it waits and its outcome after.
func (w *wiboxClient) openWhenAwake() (started bool) {
	w.mu.Lock()
	if w.opening {
		w.mu.Unlock()
		return false
	}
	w.opening = true
	w.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), wiboxOpenBudget)
		defer cancel()
		err := w.open(ctx, w.long, url.Values{})
		result := &wiboxOpen{At: time.Now().UTC(), OK: err == nil}
		if err != nil {
			result.Error = wiboxErrorText(err)
			w.log.Error("wibox open when awake", "err", err)
		} else {
			w.log.Info("wibox opened when awake")
		}
		w.mu.Lock()
		w.opening, w.ownOpen = false, result
		w.statusAt = time.Time{}
		w.mu.Unlock()
	}()
	return true
}

func (w *wiboxClient) open(ctx context.Context, client *http.Client, query url.Values) error {
	res, err := w.request(ctx, client, "/open", query)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var body struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&body)
	switch res.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusServiceUnavailable:
		return errWiboxAsleep
	case http.StatusTooManyRequests:
		return errWiboxCooldown
	case http.StatusBadGateway:
		return fmt.Errorf("%w: %s", errWiboxCloud, body.Error)
	default:
		return fmt.Errorf("wibox open: %s %s", res.Status, body.Error)
	}
}

// liveImage asks the daemon for a frame. Without a video session the daemon
// answers a placeholder, so it is only asked while one is up.
func (w *wiboxClient) liveImage(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The header is enough: the daemon also takes ?token= for Home Assistant,
	// but a token in a URL ends up in logs.
	res, err := w.request(ctx, w.client, "/snapshot.jpg", url.Values{})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wibox snapshot: %s", res.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(raw, []byte{0xff, 0xd8}) {
		return nil, errors.New("wibox snapshot: not a jpeg")
	}
	return raw, nil
}

func (w *wiboxClient) keepImage(raw []byte) {
	now := time.Now()
	w.mu.Lock()
	w.image, w.imageAt = raw, now
	w.mu.Unlock()
	if w.snapFile == "" {
		return
	}
	tmp := w.snapFile + ".tmp"
	if err := os.MkdirAll(filepath.Dir(w.snapFile), 0o750); err == nil {
		if err := os.WriteFile(tmp, raw, 0o640); err == nil {
			_ = os.Rename(tmp, w.snapFile)
		}
	}
}

// refreshImageSoon keeps the stored image fresh while somebody watches live,
// so the home screen shows what the camera saw last, with its time.
func (w *wiboxClient) refreshImageSoon() {
	w.mu.Lock()
	if w.grabbing || time.Since(w.imageAt) < wiboxImageEvery {
		w.mu.Unlock()
		return
	}
	w.grabbing = true
	w.mu.Unlock()
	go func() {
		defer func() {
			w.mu.Lock()
			w.grabbing = false
			w.mu.Unlock()
		}()
		if raw, err := w.liveImage(context.Background()); err == nil {
			w.keepImage(raw)
		}
	}()
}

// serveImage answers the freshest real picture: live when a session is up,
// otherwise the last one kept, with its time in X-Image-At.
func (w *wiboxClient) serveImage(rw http.ResponseWriter, r *http.Request) {
	if st, err := w.daemonStatus(r.Context()); err == nil && st.VideoSession && st.VideoFrames > 0 {
		if raw, err := w.liveImage(r.Context()); err == nil {
			w.keepImage(raw)
		}
	}
	w.mu.Lock()
	raw, at := w.image, w.imageAt
	w.mu.Unlock()
	if len(raw) == 0 {
		http.Error(rw, "no image yet", http.StatusNotFound)
		return
	}
	rw.Header().Set("Content-Type", "image/jpeg")
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Last-Modified", at.UTC().Format(http.TimeFormat))
	rw.Header().Set("X-Image-At", at.UTC().Format(time.RFC3339))
	_, _ = rw.Write(raw)
}

func wiboxErrorText(err error) string {
	switch {
	case errors.Is(err, errWiboxUnauthorized):
		return "wibox-daemon rechaza el token"
	case errors.Is(err, errWiboxAsleep):
		return "el portero está dormido"
	case errors.Is(err, errWiboxCooldown):
		return "se acaba de abrir"
	case errors.Is(err, errWiboxCloud):
		return "la nube de Fermax no responde"
	case isTimeout(err), errors.Is(err, context.DeadlineExceeded):
		return "el portero no ha despertado a tiempo"
	default:
		return "no se ha podido contactar con wibox-daemon"
	}
}

func (a *app) handleWiboxAction(w http.ResponseWriter, r *http.Request, action string) {
	switch action {
	case "open":
		if err := a.wibox.openNow(r.Context()); err != nil {
			a.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"result": "ok"})
	case "open_when_awake":
		if a.wibox.openWhenAwake() {
			a.log.Info("wibox open when awake requested")
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"result": "pending"})
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action not available on this door"})
	}
}
