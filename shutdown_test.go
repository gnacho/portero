package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

// A phone listening to /api/events must not hold up a restart (#93).
func TestShutdownEndsOpenEventStreams(t *testing.T) {
	ha := newFakeHA(t)
	a := testApp(t, ha, "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: a.handler()}
	srv.RegisterOnShutdown(a.beginShutdown)
	go srv.Serve(ln)

	req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer tok-a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events: %d", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	began := time.Now()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v after %v, the event stream kept it waiting", err, time.Since(began))
	}
}
