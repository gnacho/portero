package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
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
}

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
			d.mu.Lock()
			d.channels = append(d.channels, strings.TrimPrefix(req.URL.Path,
				"/ISAPI/System/TwoWayAudio/channels/1/"))
			d.mu.Unlock()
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
