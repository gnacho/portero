package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The door must not open for a form on another site. This is the request a
// hostile page produces: a text/plain form whose body happens to parse as JSON,
// carrying the Basic credentials the browser has cached for this origin.
func TestCrossSiteFormCannotOpenTheDoor(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
	}{
		{"modern browser", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}},
		{"same-site subdomain", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://other.example.org"}},
		{"browser without fetch metadata", map[string]string{"Origin": "https://evil.example"}},
		{"sandboxed frame", map[string]string{"Origin": "null"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ha := newFakeHA(t)
			a := testApp(t, ha, "")
			srv := httptest.NewServer(a.handler())
			defer srv.Close()

			body := `{"action":"open","x":"="}`
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/action", strings.NewReader(body))
			req.Header.Set("Content-Type", "text/plain")
			req.SetBasicAuth("nacho", "secret")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", res.StatusCode)
			}
			time.Sleep(50 * time.Millisecond)
			if calls := ha.calls(); len(calls) != 0 {
				t.Fatalf("cross-site request reached home assistant: %v", calls)
			}
		})
	}
}

// The page itself and the Android app must keep working: the page sends
// same-origin fetch metadata, the app sends no browser headers at all.
func TestSameOriginAndNativeClientsCanAct(t *testing.T) {
	cases := []struct {
		name    string
		headers func(base string) map[string]string
	}{
		{"page over https", func(string) map[string]string { return map[string]string{"Sec-Fetch-Site": "same-origin"} }},
		{"page over plain http on the lan", func(base string) map[string]string { return map[string]string{"Origin": base} }},
		{"android app", func(string) map[string]string { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ha := newFakeHA(t)
			a := testApp(t, ha, "")
			srv := httptest.NewServer(a.handler())
			defer srv.Close()

			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/action", strings.NewReader(`{"action":"answer"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer tok-a")
			for k, v := range tc.headers(srv.URL) {
				req.Header.Set(k, v)
			}
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", res.StatusCode)
			}
		})
	}
}

// Every response carries the anti-framing and sniffing headers, the 401
// challenge included: that is the response an attacker's frame would get first.
func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	ha := newFakeHA(t)
	a := testApp(t, ha, "")
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	for _, auth := range []bool{false, true} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
		if auth {
			req.SetBasicAuth("nacho", "secret")
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		h := res.Header
		if !strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("auth=%v: CSP = %q, want frame-ancestors 'none'", auth, h.Get("Content-Security-Policy"))
		}
		if h.Get("X-Frame-Options") != "DENY" {
			t.Errorf("auth=%v: X-Frame-Options = %q", auth, h.Get("X-Frame-Options"))
		}
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("auth=%v: X-Content-Type-Options = %q", auth, h.Get("X-Content-Type-Options"))
		}
		if h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("auth=%v: Referrer-Policy = %q", auth, h.Get("Referrer-Policy"))
		}
	}
}
