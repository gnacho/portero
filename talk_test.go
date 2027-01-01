package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTalkDevice speaks HTTP by hand because talk does too: the audio request
// declares Content-Length: 0 and then keeps writing frames on the same socket,
// which no HTTP server implementation will hand over.
//
// drain decides what happens to those frames. With it false the device answers
// the headers and then never reads again, which is the doorbell that lost power
// or signal mid-call.
type fakeTalkDevice struct {
	addr   string
	closed func() bool

	mu       sync.Mutex
	audio    int
	channels []string
	open     bool
}

// busyDocument is what the device answers to a second open, measured on the
// real unit: HTTP 500 carrying a conflict, not a fault.
const busyDocument = `<?xml version="1.0" encoding="UTF-8"?>` +
	`<ResponseStatus version="2.0" xmlns="http://www.isapi.org/ver20/XMLSchema">` +
	`<requestURL>/ISAPI/System/TwoWayAudio/channels/1/open</requestURL>` +
	`<statusCode>2</statusCode><statusString>Device Busy</statusString>` +
	`<subStatusCode>deviceBusy</subStatusCode><errorCode>536870916</errorCode>` +
	`<errorMsg>Device busy or no response</errorMsg></ResponseStatus>`

func (d *fakeTalkDevice) audioBytes() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.audio
}

func (d *fakeTalkDevice) channelCalls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.channels...)
}

func startFakeTalkDevice(t *testing.T, drain bool) *fakeTalkDevice {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	dev := &fakeTalkDevice{addr: ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go dev.serve(conn, drain)
		}
	}()
	return dev
}

func (d *fakeTalkDevice) serve(conn net.Conn, drain bool) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	for {
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)

		if req.Header.Get("Authorization") == "" {
			_, _ = io.WriteString(conn, "HTTP/1.1 401 Unauthorized\r\n"+
				"WWW-Authenticate: Digest realm=\"test\", nonce=\"abc\", qop=\"auth\", algorithm=MD5\r\n"+
				"Content-Length: 0\r\n\r\n")
			continue
		}

		switch {
		case strings.HasSuffix(req.URL.Path, "/open"), strings.HasSuffix(req.URL.Path, "/close"):
			name := strings.TrimPrefix(req.URL.Path, "/ISAPI/System/TwoWayAudio/channels/1/")
			d.mu.Lock()
			d.channels = append(d.channels, name)
			busy := name == "open" && d.open
			if !busy {
				d.open = name == "open"
			}
			d.mu.Unlock()
			if busy {
				// Verbatim from the real DS-KV6113-WPE1(C) on a second open.
				_, _ = fmt.Fprintf(conn, "HTTP/1.1 500 Internal Server Error\r\n"+
					"Content-Type: application/xml\r\nContent-Length: %d\r\n\r\n%s",
					len(busyDocument), busyDocument)
				continue
			}
			body := "<TwoWayAudioChannel><sessionId>1</sessionId></TwoWayAudioChannel>"
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/xml\r\n"+
				"Content-Length: %d\r\n\r\n%s", len(body), body)
		case strings.HasSuffix(req.URL.Path, "/audioData"):
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
			if !drain {
				// The frames are never read: the kernel buffer fills and the
				// writer is on its own.
				select {}
			}
			buf := make([]byte, 4096)
			for {
				n, err := reader.Read(buf)
				d.mu.Lock()
				d.audio += n
				d.mu.Unlock()
				if err != nil {
					return
				}
			}
		default:
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
		}
	}
}

func TestTalkStreamsAudioAndClosesTheChannel(t *testing.T) {
	dev := startFakeTalkDevice(t, true)
	bell := newDoorbellClient("http://"+dev.addr, "admin", "secret")

	// 1600 bytes is 200 ms of µ-law, enough to exercise the pacing without
	// making the test slow.
	audio := strings.NewReader(strings.Repeat("\x7f", 1600))
	if err := bell.talk(context.Background(), audio); err != nil {
		t.Fatalf("talk() = %v, want nil", err)
	}

	// 1600 of audio plus the 800 bytes of trailing silence.
	if got := dev.audioBytes(); got < 2400 {
		t.Fatalf("device received %d bytes, want at least 2400", got)
	}
	if got := dev.channelCalls(); len(got) != 2 || got[0] != "open" || got[1] != "close" {
		t.Fatalf("channel calls = %v, want [open close]", got)
	}
}

// With the device refusing to read, cancelling the context has to get the writer
// out and the audio channel has to be closed on the way.
//
// This does not reproduce a hang: measured on this kernel, a stalled socket
// swallows about 1.3 MB before Write blocks, which at the paced 8 kB/s is some
// 170 s, and talkMax ends the session at 120. The unpatched code passes this
// test too. What it pins down is the cancellation path itself, so the exit no
// longer depends on that margin holding.
func TestTalkGivesUpWhenTheDeviceStopsReading(t *testing.T) {
	dev := startFakeTalkDevice(t, false)
	bell := newDoorbellClient("http://"+dev.addr, "admin", "secret")

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	// More audio than any socket buffer will take, fed instantly, so the write
	// is what blocks rather than the reader.
	audio := strings.NewReader(strings.Repeat("\x7f", 8<<20))

	done := make(chan error, 1)
	go func() { done <- bell.talk(ctx, audio) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("talk() = nil, want an error after the context expired")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("talk() never returned: the write is parked with no deadline")
	}

	// closeChannel runs on its own context, so it must still reach the device.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		calls := dev.channelCalls()
		if len(calls) >= 2 && calls[len(calls)-1] == "close" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("channel calls = %v, want the channel closed", dev.channelCalls())
}

// The channel being held is the one ISAPI error that is a conflict rather than
// a fault, and it has to be recognisable: reported as a generic failure it
// reaches the user as an internal error that never happened.
func TestIsChannelBusy(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    bool
	}{
		{"the real device, verbatim", busyDocument, true},
		{"a translated status string still carries subStatusCode",
			`<ResponseStatus><statusCode>2</statusCode>` +
				`<statusString>Dispositivo ocupado</statusString>` +
				`<subStatusCode>deviceBusy</subStatusCode></ResponseStatus>`, true},
		{"another fault is not busy",
			`<ResponseStatus><statusCode>4</statusCode>` +
				`<statusString>Invalid Operation</statusString>` +
				`<subStatusCode>invalidOperation</subStatusCode></ResponseStatus>`, false},
		{"an acceptance is not busy",
			`<ResponseStatus><statusCode>1</statusCode><statusString>OK</statusString></ResponseStatus>`, false},
		{"nonsense is not busy", `not xml at all`, false},
		{"nothing is not busy", ``, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isChannelBusy([]byte(tc.payload)); got != tc.want {
				t.Errorf("isChannelBusy() = %v, want %v", got, tc.want)
			}
		})
	}
}

// Two phones talking at once is the way this happens in practice, along with
// the official app holding the channel. The second one has to be told what is
// going on, not handed the device's 500.
func TestTalkReportsTheChannelAsBusyRatherThanBroken(t *testing.T) {
	dev := startFakeTalkDevice(t, true)
	// Separate clients, because a single one refuses the second attempt before
	// the device is involved. This exercises the answer coming back.
	holder := newDoorbellClient("http://"+dev.addr, "admin", "secret")
	other := newDoorbellClient("http://"+dev.addr, "admin", "secret")

	if _, err := holder.openChannel(context.Background()); err != nil {
		t.Fatalf("openChannel() = %v, want nil", err)
	}
	defer func() { _ = holder.closeChannel(context.Background()) }()

	err := other.talk(context.Background(), strings.NewReader(strings.Repeat("\x7f", 800)))
	if !errors.Is(err, errChannelBusy) {
		t.Fatalf("talk() = %v, want errChannelBusy", err)
	}
	// The failed attempt must not close the channel the other one is using.
	calls := dev.channelCalls()
	if slices.Contains(calls[1:], "close") {
		t.Errorf("channel calls = %v, want no close after the refused open", calls)
	}
}

// A second talk from this service is refused here, without asking the device a
// question whose answer is already known.
func TestTalkRefusesASecondCallWithoutTouchingTheDevice(t *testing.T) {
	dev := startFakeTalkDevice(t, true)
	bell := newDoorbellClient("http://"+dev.addr, "admin", "secret")

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- bell.talk(context.Background(), readerFunc(func(p []byte) (int, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			return 0, io.EOF
		}))
	}()
	<-started

	err := bell.talk(context.Background(), strings.NewReader(strings.Repeat("\x7f", 800)))
	if !errors.Is(err, errChannelBusy) {
		t.Fatalf("second talk() = %v, want errChannelBusy", err)
	}
	if got := dev.channelCalls(); len(got) != 1 || got[0] != "open" {
		t.Errorf("channel calls = %v, want a single open: the device was asked twice", got)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first talk() = %v, want nil", err)
	}
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// What the second caller actually receives. 502 says this service could not
// reach the doorbell, which is a fault nobody can act on; the doorbell answered
// correctly and promptly that it is busy, and 409 is what that means.
func TestHandleTalkAnswersConflictWhenTheChannelIsBusy(t *testing.T) {
	dev := startFakeTalkDevice(t, true)
	a, err := newApp(config{
		listen:     "127.0.0.1:0",
		go2rtcURL:  "http://127.0.0.1:1984",
		stream:     "s1",
		doorURL:    "http://" + dev.addr,
		doorUser:   "admin",
		doorPass:   "secret",
		talkMax:    5 * time.Second,
		pollTimout: 2 * time.Second,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	post := func() (int, string) {
		t.Helper()
		res, err := http.Post(srv.URL+"/api/talk", "application/octet-stream",
			strings.NewReader(strings.Repeat("\x7f", 800)))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, strings.TrimSpace(string(body))
	}

	// Someone else is already holding it, which is what a second phone or the
	// official app looks like from here.
	if !a.bell.talking.CompareAndSwap(false, true) {
		t.Fatal("the channel was already taken")
	}
	code, body := post()
	if code != http.StatusConflict {
		t.Errorf("status = %d, want 409: %s", code, body)
	}
	if strings.Contains(body, "500") || strings.Contains(body, "Internal Server Error") {
		t.Errorf("body = %s, want no mention of an internal failure that did not happen", body)
	}
	a.bell.talking.Store(false)

	// And once it is free the same request works, so nothing is latched.
	if code, body := post(); code != http.StatusOK {
		t.Errorf("status = %d, want 200 once the channel is free: %s", code, body)
	}
}

// A client that goes quiet with the request open gives the channel back when
// the talk time ends.
func TestTalkReleasesTheChannelWhenTheClientGoesQuiet(t *testing.T) {
	dev := startFakeTalkDevice(t, true)
	a, err := newApp(config{
		listen: "127.0.0.1:0", go2rtcURL: "http://127.0.0.1:1984", stream: "s1",
		doorURL: "http://" + dev.addr, doorUser: "admin", doorPass: "secret",
		talkMax: 300 * time.Millisecond, pollTimout: 2 * time.Second,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "POST /api/talk HTTP/1.1\r\nHost: door\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n")

	deadline := time.Now().Add(3 * time.Second)
	for !slices.Contains(dev.channelCalls(), "close") {
		if time.Now().After(deadline) {
			t.Fatalf("channel still held, calls = %v", dev.channelCalls())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
