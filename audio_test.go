package main

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// Documents as a DS-KV6113-WPE1(C) on V3.7.0 sends them, typo included.
const audioOutDoc = `<?xml version="1.0" encoding="UTF-8"?>
<AudioOut version="2.0" xmlns="http://www.isapi.org/ver20/XMLSchema">
<id>1</id>
<AudioOutVolumelist>
<AudioOutVlome>
<type>audioOutput</type>
<talkVolume>7</talkVolume>
<volume>4</volume>
</AudioOutVlome>
</AudioOutVolumelist>
</AudioOut>`

const audioInDoc = `<?xml version="1.0" encoding="UTF-8"?>
<AudioIn version="2.0" xmlns="http://www.isapi.org/ver20/XMLSchema">
<id>1</id>
<AudioInVolumelist>
<AudioInVlome>
<type>audioInput</type>
<volume>7</volume>
</AudioInVlome>
</AudioInVolumelist>
<audioSamplingRate>8</audioSamplingRate>
</AudioIn>`

const deviceInfoDoc = `<DeviceInfo><model>DS-KV6113-WPE1(C)</model><firmwareVersion>V3.7.0</firmwareVersion></DeviceInfo>`

func audioApp(t *testing.T) (*app, map[string]string, *int) {
	t.Helper()
	var mu sync.Mutex
	docs := map[string]string{audioOutPath: audioOutDoc, audioInPath: audioInDoc, deviceInfoPath: deviceInfoDoc}
	puts := 0
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		doc, ok := docs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPut {
			raw, _ := io.ReadAll(r.Body)
			docs[r.URL.Path] = string(raw)
			puts++
			io.WriteString(w, `<ResponseStatus><statusCode>1</statusCode><statusString>OK</statusString></ResponseStatus>`)
			return
		}
		io.WriteString(w, doc)
	})
	t.Cleanup(dev.Close)
	a := testApp(t, newFakeHA(t), "")
	a.cfg.adminTokens = []string{"tok-admin"}
	a.bell = newDoorbellClient(dev.URL, "admin", "devpass")
	return a, docs, &puts
}

func TestAudioReadAndChange(t *testing.T) {
	a, docs, puts := audioApp(t)
	rec := call(a, http.MethodGet, "/api/audio", "tok-a", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"speaker":4,"talk":7,"microphone":7}` {
		t.Fatalf("get: %d %q", rec.Code, rec.Body.String())
	}
	if rec := call(a, http.MethodPut, "/api/audio", "tok-a", `{"talk":3}`); rec.Code != http.StatusForbidden {
		t.Fatalf("device token put: %d", rec.Code)
	}
	rec = call(a, http.MethodPut, "/api/audio", "tok-admin", `{"talk":3}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"speaker":4,"talk":3,"microphone":7}` {
		t.Fatalf("put talk: %d %q", rec.Code, rec.Body.String())
	}
	out := docs[audioOutPath]
	if !strings.Contains(out, "<talkVolume>3</talkVolume>") || !strings.Contains(out, "<volume>4</volume>") ||
		!strings.Contains(out, "<AudioOutVlome>") {
		t.Fatalf("written AudioOut lost fields: %s", out)
	}
	if *puts != 1 {
		t.Fatalf("talk only should write one document, wrote %d", *puts)
	}
	rec = call(a, http.MethodPut, "/api/audio", "tok-admin", `{"microphone":9,"speaker":10}`)
	if rec.Code != http.StatusOK || !strings.Contains(docs[audioInPath], "<volume>9</volume>") ||
		!strings.Contains(docs[audioInPath], "<audioSamplingRate>8</audioSamplingRate>") ||
		!strings.Contains(docs[audioOutPath], "<volume>10</volume>") {
		t.Fatalf("mic+speaker: %d %v", rec.Code, docs)
	}
}

func TestAudioRejectsBadInput(t *testing.T) {
	a, _, _ := audioApp(t)
	for _, body := range []string{`{}`, `{"talk":-1}`, `{"speaker":11}`, `nope`} {
		if rec := call(a, http.MethodPut, "/api/audio", "tok-admin", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, rec.Code)
		}
	}
}

func TestInfoReportsVersionAndStation(t *testing.T) {
	a, _, _ := audioApp(t)
	rec := call(a, http.MethodGet, "/api/info", "tok-a", "")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `"type":"hikvision"`) ||
		!strings.Contains(body, `"model":"DS-KV6113-WPE1(C)"`) || !strings.Contains(body, `"firmware":"V3.7.0"`) {
		t.Fatalf("info: %d %s", rec.Code, body)
	}
}
