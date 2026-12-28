package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func tokenApp(t *testing.T) (*app, string) {
	t.Helper()
	a := testApp(t, newFakeHA(t), "")
	a.cfg.adminTokens = []string{"tok-admin"}
	path := filepath.Join(t.TempDir(), "state", "tokens.json")
	store, err := newTokenStore(path, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a.tokens = store
	return a, path
}

func createToken(t *testing.T, a *app, body string) tokenView {
	t.Helper()
	rec := call(a, http.MethodPost, "/api/tokens", "tok-admin", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var v tokenView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Token == "" || v.ID == "" {
		t.Fatalf("create returned no token: %+v", v)
	}
	return v
}

func listTokens(t *testing.T, a *app) tokensResponse {
	t.Helper()
	rec := call(a, http.MethodGet, "/api/tokens", "tok-admin", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var out tokensResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTokenStoreRoundTrip(t *testing.T) {
	a, path := tokenApp(t)
	exp := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	v := createToken(t, a, `{"name":"Vecina","scope":"open","expires_at":"`+exp.Format(time.RFC3339)+`"}`)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), v.Token) {
		t.Fatal("the secret reached the file")
	}
	if !strings.Contains(string(raw), hashToken(v.Token)) {
		t.Fatal("the file lacks the sha256 of the token")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}

	again, err := newTokenStore(path, a.log)
	if err != nil {
		t.Fatal(err)
	}
	got := again.list()
	if len(got) != 1 || got[0].ID != v.ID || got[0].Name != "Vecina" || got[0].Scope != scopeOpen ||
		got[0].ExpiresAt == nil || !got[0].ExpiresAt.Equal(exp) {
		t.Fatalf("reloaded %+v", got)
	}
	if _, ok := again.lookup(v.Token, "192.0.2.1"); !ok {
		t.Fatal("reloaded store does not know the token")
	}
}

func TestTokenStoreMissingAndCorruptFile(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := newTokenStore(filepath.Join(dir, "none.json"), log)
	if err != nil || len(s.list()) != 0 || !s.enabled() {
		t.Fatalf("missing file: %v %v", s, err)
	}
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte("{nope"), 0o600)
	if _, err := newTokenStore(bad, log); err == nil {
		t.Fatal("a corrupt file must fail loudly")
	}
	off, err := newTokenStore("", log)
	if err != nil || off.enabled() {
		t.Fatal("no path means no store")
	}
	if _, _, err := off.create("x", scopeFull, nil); err != errNoTokenStore {
		t.Fatalf("create without store: %v", err)
	}
}

func TestTokenSecretShape(t *testing.T) {
	a, _ := tokenApp(t)
	v := createToken(t, a, `{"name":"Móvil"}`)
	if len(v.Token) != 43 || strings.ContainsAny(v.Token, "+/=") {
		t.Fatalf("token %q is not 32 bytes of base64url", v.Token)
	}
	if v.Scope != scopeFull {
		t.Fatalf("default scope %q", v.Scope)
	}
	for _, tv := range listTokens(t, a).Tokens {
		if tv.Token != "" {
			t.Fatal("GET shows a secret")
		}
	}
}

func TestManagedTokenAuthAndRevoke(t *testing.T) {
	a, _ := tokenApp(t)
	v := createToken(t, a, `{"name":"Móvil"}`)
	if rec := call(a, http.MethodGet, "/api/state", v.Token, ""); rec.Code != http.StatusOK {
		t.Fatalf("managed token: %d", rec.Code)
	}
	if rec := call(a, http.MethodDelete, "/api/tokens/"+v.ID, "tok-admin", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(a, http.MethodGet, "/api/state", v.Token, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token: %d", rec.Code)
	}
	if rec := call(a, http.MethodDelete, "/api/tokens/"+v.ID, "tok-admin", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("revoke twice: %d", rec.Code)
	}
}

func TestRevokedTokenCountsAsFailure(t *testing.T) {
	a, _ := tokenApp(t)
	a.guard = newAuthGuard(a.log, nil, 2, time.Minute, time.Minute)
	v := createToken(t, a, `{"name":"Móvil"}`)
	if rec := call(a, http.MethodDelete, "/api/tokens/"+v.ID, "tok-admin", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d", rec.Code)
	}
	call(a, http.MethodGet, "/api/state", v.Token, "")
	call(a, http.MethodGet, "/api/state", v.Token, "")
	if rec := call(a, http.MethodGet, "/api/state", v.Token, ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after two refused tries: %d, want 429", rec.Code)
	}
}

func TestManagedTokenExpiry(t *testing.T) {
	a, _ := tokenApp(t)
	now := time.Now()
	a.tokens.now = func() time.Time { return now }
	v := createToken(t, a, `{"name":"Fin de semana","expires_at":"`+now.Add(time.Hour).Format(time.RFC3339)+`"}`)
	if rec := call(a, http.MethodGet, "/api/state", v.Token, ""); rec.Code != http.StatusOK {
		t.Fatalf("before expiry: %d", rec.Code)
	}
	now = now.Add(2 * time.Hour)
	if rec := call(a, http.MethodGet, "/api/state", v.Token, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after expiry: %d", rec.Code)
	}
	list := listTokens(t, a)
	if got := list.Tokens[len(list.Tokens)-1]; !got.Expired {
		t.Fatalf("listed as not expired: %+v", got)
	}
	if rec := call(a, http.MethodPost, "/api/tokens", "tok-admin", `{"name":"x","expires_at":"2001-01-01T00:00:00Z"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("past expiry accepted: %d", rec.Code)
	}
	// Clearing the expiry brings it back.
	if rec := call(a, http.MethodPatch, "/api/tokens/"+v.ID, "tok-admin", `{"expires_at":null}`); rec.Code != http.StatusOK {
		t.Fatalf("clear expiry: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(a, http.MethodGet, "/api/state", v.Token, ""); rec.Code != http.StatusOK {
		t.Fatalf("after clearing expiry: %d", rec.Code)
	}
}

func TestTokenPatch(t *testing.T) {
	a, _ := tokenApp(t)
	v := createToken(t, a, `{"name":"Móvil","scope":"open"}`)
	rec := call(a, http.MethodPatch, "/api/tokens/"+v.ID, "tok-admin", `{"name":"Móvil de Ana","scope":"full"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body.String())
	}
	var got tokenView
	json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Name != "Móvil de Ana" || got.Scope != scopeFull || got.Token != "" {
		t.Fatalf("patched %+v", got)
	}
	if rec := call(a, http.MethodGet, "/api/history", v.Token, ""); rec.Code == http.StatusForbidden {
		t.Fatal("the new scope did not apply")
	}
	for body, want := range map[string]int{
		`{"scope":"admin"}`: http.StatusBadRequest,
		`{"name":""}`:       http.StatusBadRequest,
		`nope`:              http.StatusBadRequest,
	} {
		if rec := call(a, http.MethodPatch, "/api/tokens/"+v.ID, "tok-admin", body); rec.Code != want {
			t.Errorf("%s: %d, want %d", body, rec.Code, want)
		}
	}
	if rec := call(a, http.MethodPatch, "/api/tokens/missing", "tok-admin", `{"name":"x"}`); rec.Code != http.StatusNotFound {
		t.Errorf("missing id: %d", rec.Code)
	}
	if rec := call(a, http.MethodPatch, "/api/tokens/env-device-1", "tok-admin", `{"name":"x"}`); rec.Code != http.StatusConflict {
		t.Errorf("env token patch: %d", rec.Code)
	}
	if rec := call(a, http.MethodDelete, "/api/tokens/env-admin-1", "tok-admin", ""); rec.Code != http.StatusConflict {
		t.Errorf("env token revoke: %d", rec.Code)
	}
}

func TestTokensAPINeedsAdmin(t *testing.T) {
	a, _ := tokenApp(t)
	v := createToken(t, a, `{"name":"Móvil"}`)
	for _, auth := range []string{"tok-a", v.Token} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			if rec := call(a, m, "/api/tokens", auth, `{"name":"x"}`); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s: %d, want 403", auth, m, rec.Code)
			}
		}
	}
	if rec := call(a, http.MethodGet, "/api/tokens", "basic", ""); rec.Code != http.StatusOK {
		t.Errorf("basic: %d", rec.Code)
	}
	if caps := readCapabilities(t, a, v.Token); caps.Admin {
		t.Error("a managed token must never be admin")
	}
}

func TestTokensListIncludesEnvReadOnly(t *testing.T) {
	a, _ := tokenApp(t)
	v := createToken(t, a, `{"name":"Móvil","scope":"open"}`)
	out := listTokens(t, a)
	if !out.Store {
		t.Fatal("store not reported")
	}
	var ids []string
	for _, tv := range out.Tokens {
		ids = append(ids, tv.ID)
		if tv.Source == "env" && (!tv.ReadOnly || tv.Scope != scopeFull) {
			t.Errorf("env token %+v", tv)
		}
	}
	if !slices.Equal(ids, []string{"env-admin-1", "env-device-1", v.ID}) {
		t.Fatalf("ids %v", ids)
	}
	raw := call(a, http.MethodGet, "/api/tokens", "tok-admin", "").Body.String()
	if strings.Contains(raw, "tok-a") || strings.Contains(raw, "tok-admin") || strings.Contains(raw, "sha256") {
		t.Fatalf("GET leaks secrets: %s", raw)
	}
}

func TestTokensWithoutStore(t *testing.T) {
	a := testApp(t, newFakeHA(t), "")
	a.cfg.adminTokens = []string{"tok-admin"}
	out := listTokens(t, a)
	if out.Store || len(out.Tokens) != 2 {
		t.Fatalf("no store: %+v", out)
	}
	if rec := call(a, http.MethodPost, "/api/tokens", "tok-admin", `{"name":"x"}`); rec.Code != http.StatusConflict {
		t.Fatalf("create without store: %d", rec.Code)
	}
}

func TestOpenScopeRouteGate(t *testing.T) {
	a, _ := tokenApp(t)
	v := createToken(t, a, `{"name":"Vecina","scope":"open"}`)
	cases := []struct {
		method, path, body string
		allowed            bool
	}{
		{http.MethodGet, "/api/state", "", true},
		{http.MethodGet, "/api/capabilities", "", true},
		{http.MethodGet, "/api/events", "", true},
		{http.MethodGet, "/api/stream", "", true},
		{http.MethodGet, "/api/devices", "", true},
		{http.MethodGet, "/api/devices/doorbell/snapshot.jpg", "", true},
		{http.MethodGet, "/api/snapshot.jpg", "", true},
		{http.MethodGet, "/api/info", "", true},
		{http.MethodPost, "/api/action", `{"action":"open"}`, true},
		{http.MethodPost, "/api/action", `{"action":"answer"}`, false},
		{http.MethodPost, "/api/action", `{"action":"hangup"}`, false},
		{http.MethodPost, "/api/action", `{"action":"alwaysOpen"}`, false},
		{http.MethodGet, "/api/history", "", false},
		{http.MethodGet, "/api/alerts", "", false},
		{http.MethodGet, "/api/motion", "", false},
		{http.MethodGet, "/api/audio", "", false},
		{http.MethodPost, "/api/talk", "", false},
		{http.MethodPost, "/api/webrtc", "v=0", false},
		{http.MethodGet, "/go2rtc/api/stream.mp4", "", false},
		{http.MethodGet, "/api/users", "", false},
		{http.MethodGet, "/api/tokens", "", false},
	}
	for _, tc := range cases {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+v.Token)
		rec := httptest.NewRecorder()
		a.handler().ServeHTTP(rec, r)
		cancel()
		denied := rec.Code == http.StatusForbidden
		if rec.Code == http.StatusUnauthorized {
			t.Errorf("%s %s: 401", tc.method, tc.path)
		}
		if denied == tc.allowed {
			t.Errorf("%s %s %s: status %d, allowed should be %v", tc.method, tc.path, tc.body, rec.Code, tc.allowed)
		}
	}
	// A full managed token passes the gate where open does not.
	full := createToken(t, a, `{"name":"Ana"}`)
	if rec := call(a, http.MethodGet, "/api/history", full.Token, ""); rec.Code == http.StatusForbidden {
		t.Fatalf("full token refused history: %s", rec.Body.String())
	}
}

func TestCapabilitiesFollowScope(t *testing.T) {
	a, _ := motionApp(t)
	path := filepath.Join(t.TempDir(), "tokens.json")
	a.tokens, _ = newTokenStore(path, a.log)
	a.cfg.adminTokens = []string{"tok-admin"}
	_, open, err := a.tokens.create("Vecina", scopeOpen, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := readCapabilities(t, a, open)
	want := []string{capRing, capOpen, capDoorState}
	if got.Scope != scopeOpen || got.Admin || !slices.Equal(got.Capabilities, want) {
		t.Fatalf("open scope: %+v, want %v", got, want)
	}
	if full := readCapabilities(t, a, "tok-a"); full.Scope != scopeFull || !slices.Contains(full.Capabilities, capVideo) {
		t.Fatalf("full scope: %+v", full)
	}
	if basic := readCapabilities(t, a, "basic"); basic.Scope != scopeFull || !basic.Admin {
		t.Fatalf("basic: %+v", basic)
	}
}

func TestCapabilitiesOpenScopeWibox(t *testing.T) {
	a, _ := tokenApp(t)
	a.wibox = &wiboxClient{}
	got := a.capabilities(false, scopeOpen)
	if !slices.Equal(got.Capabilities, []string{capOpen, capWake}) {
		t.Fatalf("wibox open scope: %v", got.Capabilities)
	}
}

func TestLastUsedFlush(t *testing.T) {
	a, path := tokenApp(t)
	v := createToken(t, a, `{"name":"Móvil"}`)
	before, _ := os.ReadFile(path)
	r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r.RemoteAddr = "198.51.100.7:4000"
	r.Header.Set("Authorization", "Bearer "+v.Token)
	a.handler().ServeHTTP(httptest.NewRecorder(), r)

	if raw, _ := os.ReadFile(path); string(raw) != string(before) {
		t.Fatal("a request wrote the file; last use must wait for the flush")
	}
	if got := a.tokens.list()[0]; got.LastUsedAt == nil || got.LastIP != "198.51.100.7" {
		t.Fatalf("in memory: %+v", got)
	}
	if err := a.tokens.flush(); err != nil {
		t.Fatal(err)
	}
	again, err := newTokenStore(path, a.log)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.list()[0]; got.LastUsedAt == nil || got.LastIP != "198.51.100.7" {
		t.Fatalf("after flush: %+v", got)
	}
	// Nothing new: no write.
	stat1, _ := os.Stat(path)
	os.Chtimes(path, stat1.ModTime().Add(-time.Hour), stat1.ModTime().Add(-time.Hour))
	stat1, _ = os.Stat(path)
	a.tokens.flush()
	if stat2, _ := os.Stat(path); !stat2.ModTime().Equal(stat1.ModTime()) {
		t.Fatal("flush rewrote an unchanged store")
	}
}

func TestLastUsedFlushLoop(t *testing.T) {
	a, path := tokenApp(t)
	v := createToken(t, a, `{"name":"Móvil"}`)
	a.tokens.lookup(v.Token, "192.0.2.9")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.tokens.flushLoop(ctx, 10*time.Millisecond); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		raw, _ := os.ReadFile(path)
		if strings.Contains(string(raw), "192.0.2.9") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the loop never flushed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestEnvTokensAndBasicUnchanged(t *testing.T) {
	a, _ := tokenApp(t)
	for _, auth := range []string{"tok-a", "tok-admin", "basic"} {
		if rec := call(a, http.MethodGet, "/api/history", auth, ""); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
			t.Errorf("%s: %d", auth, rec.Code)
		}
	}
}
