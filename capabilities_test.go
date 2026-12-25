package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
)

func readCapabilities(t *testing.T, a *app, token string) capabilities {
	t.Helper()
	rec := call(a, http.MethodGet, "/api/capabilities", token, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got capabilities
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCapabilitiesHomeAssistant(t *testing.T) {
	got := readCapabilities(t, testApp(t, newFakeHA(t), ""), "tok-a")
	want := []string{capRing, capOpen, capVideo, capListen, capAnswer}
	if got.Type != "home_assistant" || !slices.Equal(got.Capabilities, want) || got.Admin {
		t.Fatalf("got %+v, want home_assistant %v", got, want)
	}
}

func TestCapabilitiesDoorbell(t *testing.T) {
	a, _ := motionApp(t)
	got := readCapabilities(t, a, "tok-a")
	if got.Type != "hikvision" || got.Admin {
		t.Fatalf("device token: %+v", got)
	}
	for _, c := range []string{capRing, capOpen, capDoorState, capKeepOpen, capVideo, capListen, capTalk, capAnswer, capHistory, capMotion} {
		if !slices.Contains(got.Capabilities, c) {
			t.Errorf("missing %s in %v", c, got.Capabilities)
		}
	}
	if slices.Contains(got.Capabilities, capCards) {
		t.Errorf("a device token must not get cards: %v", got.Capabilities)
	}
	admin := readCapabilities(t, a, "tok-admin")
	if !admin.Admin || !slices.Contains(admin.Capabilities, capCards) {
		t.Fatalf("admin token: %+v", admin)
	}
}

func TestCapabilitiesNeedAuth(t *testing.T) {
	a := testApp(t, newFakeHA(t), "")
	if rec := call(a, http.MethodGet, "/api/capabilities", "wrong", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", rec.Code)
	}
}
