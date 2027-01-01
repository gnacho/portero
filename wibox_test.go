package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const wiboxTestToken = "wibox-secret-token"

var fakeJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 'f', 'r', 'a', 'm', 'e'}

// fakeWibox stands in for wibox-daemon: it checks the token and answers
// /status, /open and /snapshot.jpg from fields the test sets.
type fakeWibox struct {
	srv *httptest.Server

	mu         sync.Mutex
	online     bool
	live       bool
	cloudOK    bool
	openStatus int
	openGate   chan struct{}
	openDelay  time.Duration
	requests   []string
	tokensSeen []string
}

func newFakeWibox(t *testing.T) *fakeWibox {
	t.Helper()
	f := &fakeWibox{cloudOK: true, openStatus: http.StatusOK}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.URL.Path+"?"+r.URL.RawQuery)
		f.tokensSeen = append(f.tokensSeen, r.Header.Get("Authorization"))
		online, live, cloudOK, openStatus, gate, delay := f.online, f.live, f.cloudOK, f.openStatus, f.openGate, f.openDelay
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+wiboxTestToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		switch r.URL.Path {
		case "/status":
			frames := 0
			if live {
				frames = 40
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"device_online":   online,
				"devices_checked": time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
				"cloud_ok":        cloudOK,
				"cloud_error":     map[bool]string{true: "", false: "timeout"}[cloudOK],
				"video_session":   live,
				"video_frames":    frames,
				"last_open":       nil,
			})
		case "/open":
			if gate != nil && r.URL.Query().Get("wait") != "0" {
				<-gate
			}
			time.Sleep(delay)
			w.WriteHeader(openStatus)
			_, _ = w.Write([]byte(`{"ok":false,"error":"x"}`))
		case "/snapshot.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPEG)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeWibox) set(fn func(f *fakeWibox)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeWibox) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func wiboxApp(t *testing.T, f *fakeWibox, token, snapFile string) *app {
	t.Helper()
	a, err := newApp(config{
		listen:        "127.0.0.1:0",
		go2rtcURL:     "http://127.0.0.1:1",
		stream:        "wibox",
		authUser:      "nacho",
		authPass:      "secret",
		tokens:        []string{"tok-a"},
		adminTokens:   []string{"tok-admin"},
		devicesRaw:    `[{"id":"wibox","name":"Wi-Box","kind":"doorbell","stream":"wibox"}]`,
		wiboxURL:      f.srv.URL,
		wiboxToken:    token,
		wiboxDevice:   "dev-1",
		wiboxSnapFile: snapFile,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func readState(t *testing.T, a *app) stateResponse {
	t.Helper()
	rec := call(a, http.MethodGet, "/api/state", "tok-a", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("state: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), wiboxTestToken) {
		t.Fatal("the wibox-daemon token leaked into /api/state")
	}
	var st stateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestWiboxCapabilities(t *testing.T) {
	a := wiboxApp(t, newFakeWibox(t), wiboxTestToken, "")
	for _, token := range []string{"tok-a", "tok-admin"} {
		got := readCapabilities(t, a, token)
		want := []string{capOpen, capWake, capVideo, capListen}
		if got.Type != "fermax_wibox" || !slices.Equal(got.Capabilities, want) {
			t.Fatalf("%s: got %+v, want fermax_wibox %v", token, got, want)
		}
	}
}

func TestWiboxStateAsleepAndCached(t *testing.T) {
	f := newFakeWibox(t)
	a := wiboxApp(t, f, wiboxTestToken, "")
	st := readState(t, a)
	if !st.Online || st.Call != "idle" || st.Wibox == nil || st.Wibox.Awake || st.Wibox.Opening {
		t.Fatalf("asleep state: %+v %+v", st, st.Wibox)
	}
	if st.Wibox.CheckedAt == nil {
		t.Fatal("checked_at missing")
	}
	// The hub asks every second; the daemon must not see every one of them.
	a.stateAt = time.Time{}
	readState(t, a)
	if n := len(f.seen()); n != 1 {
		t.Fatalf("daemon asked %d times within the TTL, want 1: %v", n, f.seen())
	}
	f.set(func(f *fakeWibox) { f.online = true })
	a.wibox.forgetStatus()
	a.stateAt = time.Time{}
	if st := readState(t, a); !st.Wibox.Awake {
		t.Fatalf("awake state: %+v", st.Wibox)
	}
}

func TestWiboxCloudErrorIsReported(t *testing.T) {
	f := newFakeWibox(t)
	f.set(func(f *fakeWibox) { f.cloudOK = false })
	st := readState(t, wiboxApp(t, f, wiboxTestToken, ""))
	if !st.Online || st.Wibox.CloudOK || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "Fermax") {
		t.Fatalf("cloud error: %+v %+v", st, st.Wibox)
	}
}

func TestWiboxRejectedToken(t *testing.T) {
	st := readState(t, wiboxApp(t, newFakeWibox(t), "wrong", ""))
	if st.Online || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "token") {
		t.Fatalf("rejected token: %+v", st)
	}
}

func TestWiboxOpenNow(t *testing.T) {
	cases := []struct {
		daemon int
		want   int
		code   string
	}{
		{http.StatusOK, http.StatusOK, ""},
		{http.StatusServiceUnavailable, http.StatusConflict, "asleep"},
		{http.StatusTooManyRequests, http.StatusTooManyRequests, "cooldown"},
		{http.StatusBadGateway, http.StatusBadGateway, "cloud"},
	}
	for _, c := range cases {
		f := newFakeWibox(t)
		f.set(func(f *fakeWibox) { f.openStatus = c.daemon })
		a := wiboxApp(t, f, wiboxTestToken, "")
		rec := call(a, http.MethodPost, "/api/action", "tok-a", `{"action":"open"}`)
		if rec.Code != c.want || (c.code != "" && !strings.Contains(rec.Body.String(), `"code":"`+c.code+`"`)) {
			t.Fatalf("daemon %d: got %d %s", c.daemon, rec.Code, rec.Body.String())
		}
		reqs := f.seen()
		if len(reqs) == 0 || !strings.HasPrefix(reqs[0], "/open?") || !strings.Contains(reqs[0], "wait=0") || !strings.Contains(reqs[0], "device=dev-1") {
			t.Fatalf("daemon saw %v", reqs)
		}
	}
}

// The daemon may try the video session first and then the remote path: 28 s
// on the real doorbell (#97). The short status client must not cut it.
func TestWiboxOpenNowOutlivesTheShortClient(t *testing.T) {
	f := newFakeWibox(t)
	f.set(func(f *fakeWibox) { f.openDelay = 300 * time.Millisecond })
	a := wiboxApp(t, f, wiboxTestToken, "")
	a.wibox.client.Timeout = 50 * time.Millisecond
	rec := call(a, http.MethodPost, "/api/action", "tok-a", `{"action":"open"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %s, se esperaba 200", rec.Code, rec.Body.String())
	}
}

func TestWiboxOpenWhenAwake(t *testing.T) {
	f := newFakeWibox(t)
	gate := make(chan struct{})
	f.set(func(f *fakeWibox) { f.openGate = gate })
	a := wiboxApp(t, f, wiboxTestToken, "")
	for i := 0; i < 2; i++ {
		if rec := call(a, http.MethodPost, "/api/action", "tok-a", `{"action":"open_when_awake"}`); rec.Code != http.StatusAccepted {
			t.Fatalf("open_when_awake: %d %s", rec.Code, rec.Body.String())
		}
	}
	if st := readState(t, a); !st.Wibox.Opening {
		t.Fatalf("opening not reported: %+v", st.Wibox)
	}
	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for {
		a.stateAt = time.Time{}
		st := readState(t, a)
		if !st.Wibox.Opening && st.Wibox.LastOpen != nil {
			if !st.Wibox.LastOpen.OK {
				t.Fatalf("last open: %+v", st.Wibox.LastOpen)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still opening: %+v", st.Wibox)
		}
		time.Sleep(20 * time.Millisecond)
	}
	opens := 0
	for _, r := range f.seen() {
		if strings.HasPrefix(r, "/open?") {
			opens++
		}
	}
	if opens != 1 {
		t.Fatalf("a second tap while waiting must not send a second open: %d", opens)
	}
}

func TestWiboxOtherActionsRefused(t *testing.T) {
	a := wiboxApp(t, newFakeWibox(t), wiboxTestToken, "")
	for _, action := range []string{"answer", "hangup", "alwaysOpen"} {
		if rec := call(a, http.MethodPost, "/api/action", "tok-a", `{"action":"`+action+`"}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", action, rec.Code)
		}
	}
	if rec := call(a, http.MethodPost, "/api/talk", "tok-a", "pcm"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("talk: %d", rec.Code)
	}
	if rec := call(a, http.MethodGet, "/api/history", "tok-a", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("history: %d", rec.Code)
	}
}

func TestWiboxImageKeptWithItsTime(t *testing.T) {
	f := newFakeWibox(t)
	file := filepath.Join(t.TempDir(), "wibox", "last.jpg")
	a := wiboxApp(t, f, wiboxTestToken, file)
	path := "/api/devices/wibox/snapshot.jpg"

	// Asleep and nothing kept: the daemon's placeholder is never passed on.
	if rec := call(a, http.MethodGet, path, "tok-a", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("no image yet: %d", rec.Code)
	}
	for _, r := range f.seen() {
		if strings.HasPrefix(r, "/snapshot.jpg") {
			t.Fatal("asked the daemon for a frame without a video session")
		}
	}

	f.set(func(f *fakeWibox) { f.live = true })
	a.wibox.forgetStatus()
	rec := call(a, http.MethodGet, path, "tok-a", "")
	if rec.Code != http.StatusOK || string(rec.Body.Bytes()) != string(fakeJPEG) || rec.Header().Get("X-Image-At") == "" {
		t.Fatalf("live image: %d %q", rec.Code, rec.Header())
	}
	for _, r := range f.seen() {
		if strings.Contains(r, wiboxTestToken) {
			t.Fatalf("token sent in a URL: %s", r)
		}
	}

	f.set(func(f *fakeWibox) { f.live = false })
	a.wibox.forgetStatus()
	if rec := call(a, http.MethodGet, path, "tok-a", ""); rec.Code != http.StatusOK || rec.Header().Get("X-Image-At") == "" {
		t.Fatalf("kept image: %d", rec.Code)
	}
	if raw, err := os.ReadFile(file); err != nil || string(raw) != string(fakeJPEG) {
		t.Fatalf("image not saved: %v", err)
	}
	// A restart starts from the saved picture.
	again := wiboxApp(t, f, wiboxTestToken, file)
	if rec := call(again, http.MethodGet, path, "tok-a", ""); rec.Code != http.StatusOK {
		t.Fatalf("after restart: %d", rec.Code)
	}
}

func TestWiboxConfig(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "wibox.token")
	if err := os.WriteFile(tokenFile, []byte(wiboxTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"HA_TOKEN", "HA_TOKEN_FILE", "DOORBELL_URL", "WIBOX_TOKEN", "WIBOX_TOKEN_FILE"} {
		t.Setenv(k, "")
	}
	t.Setenv("WIBOX_URL", "http://wibox:8087/")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "WIBOX_TOKEN") {
		t.Fatalf("missing token: %v", err)
	}
	t.Setenv("WIBOX_TOKEN_FILE", tokenFile)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("a Wi-Box door needs no Home Assistant token: %v", err)
	}
	if cfg.wiboxToken != wiboxTestToken || cfg.wiboxURL != "http://wibox:8087" {
		t.Fatalf("config: url %q, token read %v", cfg.wiboxURL, cfg.wiboxToken == wiboxTestToken)
	}
}

// The daemon drops the connection after taking the open: the request must fail,
// not be sent again.
func TestWiboxOpenIsSentOnce(t *testing.T) {
	var opens atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					req, err := http.ReadRequest(reader)
					if err != nil {
						return
					}
					if req.URL.Path == "/open" && opens.Add(1) == 2 {
						return
					}
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
				}
			}()
		}
	}()
	w := newWiboxClient("http://"+ln.Addr().String(), wiboxTestToken, "", "", &http.Transport{},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := w.openNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := w.openNow(context.Background()); err == nil {
		t.Error("the lost answer was reported as an open")
	}
	if n := opens.Load(); n != 2 {
		t.Errorf("the daemon got %d opens, want 2", n)
	}
}
