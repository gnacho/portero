package main

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

const motionDoc = `<?xml version="1.0" encoding="UTF-8"?>
<MotionDetection version="2.0" xmlns="http://www.isapi.org/ver20/XMLSchema">
<enabled>false</enabled>
<regionType>grid</regionType>
<MotionDetectionLayout version="2.0" xmlns="http://www.isapi.org/ver20/XMLSchema">
<sensitivityLevel>2</sensitivityLevel>
<layout><gridMap>fffffc</gridMap></layout>
</MotionDetectionLayout>
</MotionDetection>`

func motionApp(t *testing.T) (*app, func() string) {
	t.Helper()
	var mu sync.Mutex
	doc := motionDoc
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != motionPath {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPut {
			raw, _ := io.ReadAll(r.Body)
			doc = string(raw)
			io.WriteString(w, `<ResponseStatus><statusCode>1</statusCode><statusString>OK</statusString></ResponseStatus>`)
			return
		}
		io.WriteString(w, doc)
	})
	t.Cleanup(dev.Close)
	a := testApp(t, newFakeHA(t), "")
	a.cfg.adminTokens = []string{"tok-admin"}
	a.bell = newDoorbellClient(dev.URL, "admin", "devpass")
	return a, func() string { mu.Lock(); defer mu.Unlock(); return doc }
}

func TestMotionReadAndChange(t *testing.T) {
	a, doc := motionApp(t)
	rec := call(a, http.MethodGet, "/api/motion", "tok-a", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"enabled":false,"sensitivity":2}` {
		t.Fatalf("get: %d %q", rec.Code, rec.Body.String())
	}
	if rec := call(a, http.MethodPut, "/api/motion", "tok-a", `{"enabled":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("device token put: %d", rec.Code)
	}
	rec = call(a, http.MethodPut, "/api/motion", "tok-admin", `{"enabled":true}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enabled":true,"sensitivity":2`) {
		t.Fatalf("put: %d %q", rec.Code, rec.Body.String())
	}
	got := doc()
	if !strings.Contains(got, "<enabled>true</enabled>") || !strings.Contains(got, "<gridMap>fffffc</gridMap>") ||
		!strings.Contains(got, "<regionType>grid</regionType>") {
		t.Fatalf("written doc lost fields: %s", got)
	}
	rec = call(a, http.MethodPut, "/api/motion", "basic", `{"sensitivity":5}`)
	if rec.Code != http.StatusOK || !strings.Contains(doc(), "<sensitivityLevel>5</sensitivityLevel>") ||
		!strings.Contains(doc(), "<enabled>true</enabled>") {
		t.Fatalf("sensitivity: %d %s", rec.Code, doc())
	}
}

func TestMotionRejectsBadInput(t *testing.T) {
	a, _ := motionApp(t)
	for _, body := range []string{`{}`, `{"sensitivity":0}`, `{"sensitivity":7}`, `nope`} {
		if rec := call(a, http.MethodPut, "/api/motion", "tok-admin", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, rec.Code)
		}
	}
}
