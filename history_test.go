package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func historyDoorbell(t *testing.T, sawReq *map[string]any) *httptest.Server {
	t.Helper()
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ISAPI/AccessControl/AcsEvent" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if sawReq != nil {
			var body struct {
				AcsEventCond map[string]any `json:"AcsEventCond"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			*sawReq = body.AcsEventCond
		}
		fmt.Fprint(w, `{"AcsEvent":{"totalMatches":44,"responseStatusStrg":"MORE","numOfMatches":2,"InfoList":[
			{"major":5,"minor":92,"time":"2026-12-23 19:10:51","doorNo":1},
			{"major":5,"minor":22,"time":"2026-12-23 19:10:44","doorNo":1,"cardNo":"123456","name":"Ana","employeeNoString":"7"}
		]}}`)
	})
	t.Cleanup(dev.Close)
	return dev
}

func historyApp(url string) *app {
	return &app{
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		bell: newDoorbellClient(url, "admin", "secret"),
	}
}

func TestHistoryProxiesTheAccessLog(t *testing.T) {
	var cond map[string]any
	a := historyApp(historyDoorbell(t, &cond).URL)

	rec := httptest.NewRecorder()
	a.handleHistory(rec, httptest.NewRequest(http.MethodGet, "/api/history?limit=5&major=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %q", rec.Code, rec.Body.String())
	}
	if cond["major"] != float64(5) || cond["maxResults"] != float64(5) || cond["timeReverseOrder"] != true {
		t.Fatalf("device query = %v", cond)
	}
	var got accessHistory
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Total != 44 || len(got.Events) != 2 {
		t.Fatalf("history = %+v", got)
	}
	first := got.Events[0]
	if first.Major != 5 || first.Minor != 92 || first.DoorNo != 1 || first.Time != "2026-12-23 19:10:51" {
		t.Errorf("first = %+v", first)
	}
	second := got.Events[1]
	if second.CardNo != "123456" || second.Name != "Ana" || second.EmployeeNo != "7" {
		t.Errorf("second = %+v", second)
	}
}

func TestHistoryRejectsBadParameters(t *testing.T) {
	a := historyApp(historyDoorbell(t, nil).URL)
	for _, q := range []string{"?limit=0", "?limit=101", "?limit=x", "?major=-1", "?major=11", "?major=x"} {
		rec := httptest.NewRecorder()
		a.handleHistory(rec, httptest.NewRequest(http.MethodGet, "/api/history"+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", q, rec.Code)
		}
	}
}

func TestHistoryNeedsADoorbell(t *testing.T) {
	a := &app{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rec := httptest.NewRecorder()
	a.handleHistory(rec, httptest.NewRequest(http.MethodGet, "/api/history", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
