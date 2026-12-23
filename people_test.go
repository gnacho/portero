package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// peopleDoorbell keeps people and cards in memory and answers the ISAPI calls
// the station web UI makes, paging searches by two to exercise MORE.
type peopleDoorbell struct {
	mu       sync.Mutex
	users    []map[string]any
	cards    []map[string]string
	lastBody map[string]any
	capture  string
}

func (p *peopleDoorbell) serve(t *testing.T) *httptest.Server {
	dev := fakeDoorbell(t, func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		ok := `{"statusCode":1,"statusString":"OK","subStatusCode":"ok"}`
		if r.URL.Path == "/ISAPI/AccessControl/CaptureCardInfo" {
			if p.capture == "" {
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, `{"statusCode":4,"statusString":"Invalid Operation","subStatusCode":"timeout"}`)
				return
			}
			fmt.Fprintf(w, `{"CardInfo":{"cardNo":%q}}`, p.capture)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		p.lastBody = body
		page := func(kind string, items []any) {
			cond := body[kind+"SearchCond"].(map[string]any)
			pos := int(cond["searchResultPosition"].(float64))
			end := min(pos+2, len(items))
			status := "OK"
			if end < len(items) {
				status = "MORE"
			}
			out, _ := json.Marshal(map[string]any{kind + "Search": map[string]any{
				"responseStatusStrg": status, "totalMatches": len(items), kind: items[pos:end],
			}})
			w.Write(out)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /ISAPI/AccessControl/UserInfo/Search":
			items := make([]any, len(p.users))
			for i, u := range p.users {
				items[i] = u
			}
			page("UserInfo", items)
		case "POST /ISAPI/AccessControl/CardInfo/Search":
			items := make([]any, len(p.cards))
			for i, c := range p.cards {
				items[i] = c
			}
			page("CardInfo", items)
		case "POST /ISAPI/AccessControl/UserInfo/Record":
			u := body["UserInfo"].(map[string]any)
			for _, have := range p.users {
				if have["employeeNo"] == u["employeeNo"] {
					fmt.Fprint(w, `{"statusCode":6,"statusString":"Invalid Content","subStatusCode":"employeeNoAlreadyExist"}`)
					return
				}
			}
			p.users = append(p.users, u)
			fmt.Fprint(w, ok)
		case "PUT /ISAPI/AccessControl/UserInfo/Modify", "PUT /ISAPI/AccessControl/UserInfo/Delete",
			"PUT /ISAPI/AccessControl/CardInfo/Delete", "POST /ISAPI/AccessControl/CardInfo/Record":
			fmt.Fprint(w, ok)
		default:
			http.NotFound(w, r)
		}
	})
	t.Cleanup(dev.Close)
	return dev
}

func peopleApp(t *testing.T, dev *peopleDoorbell) *app {
	t.Helper()
	a := testApp(t, newFakeHA(t), "")
	a.cfg.adminTokens = []string{"tok-admin"}
	a.bell = newDoorbellClient(dev.serve(t).URL, "admin", "devpass")
	return a
}

func call(a *app, method, path, auth, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth == "basic" {
		r.SetBasicAuth("nacho", "secret")
	} else if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	rec := httptest.NewRecorder()
	a.handler().ServeHTTP(rec, r)
	return rec
}

func TestPeopleNeedAnAdmin(t *testing.T) {
	a := peopleApp(t, &peopleDoorbell{})
	if rec := call(a, http.MethodGet, "/api/users", "tok-a", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("device token: status = %d, want 403", rec.Code)
	}
	if rec := call(a, http.MethodPost, "/api/cards/capture", "tok-a", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("device token capture: status = %d, want 403", rec.Code)
	}
	if rec := call(a, http.MethodGet, "/api/users", "tok-wrong", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token: status = %d, want 401", rec.Code)
	}
	for _, auth := range []string{"tok-admin", "basic"} {
		if rec := call(a, http.MethodGet, "/api/users", auth, ""); rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d body = %q", auth, rec.Code, rec.Body.String())
		}
	}
	// An admin token is a device token too: it can read the state.
	if !a.authorized(func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
		r.Header.Set("Authorization", "Bearer tok-admin")
		return r
	}()) {
		t.Fatal("admin token not accepted as a device token")
	}
}

func TestPeopleListJoinsCardsAcrossPages(t *testing.T) {
	dev := &peopleDoorbell{
		users: []map[string]any{
			{"employeeNo": "1", "name": "Bea", "Valid": map[string]any{"enable": false, "beginTime": "x", "endTime": "y"}},
			{"employeeNo": "2", "name": "Ana", "Valid": map[string]any{"enable": true, "beginTime": "2026-01-01T00:00:00", "endTime": "2026-02-01T00:00:00"}},
			{"employeeNo": "3", "name": "Carla", "Valid": map[string]any{"enable": false}},
		},
		cards: []map[string]string{
			{"employeeNo": "1", "cardNo": "111"}, {"employeeNo": "1", "cardNo": "112"}, {"employeeNo": "2", "cardNo": "221"},
		},
	}
	rec := call(peopleApp(t, dev), http.MethodGet, "/api/users", "tok-admin", "")
	var got struct{ Users []person }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Users) != 3 || got.Users[0].Name != "Ana" || got.Users[2].Name != "Carla" {
		t.Fatalf("users = %+v", got.Users)
	}
	ana, bea, carla := got.Users[0], got.Users[1], got.Users[2]
	if !ana.Limited || ana.ValidTo != "2026-02-01T00:00:00" || len(ana.Cards) != 1 {
		t.Errorf("ana = %+v", ana)
	}
	if bea.Limited || bea.ValidFrom != "" || len(bea.Cards) != 2 {
		t.Errorf("bea = %+v", bea)
	}
	if carla.Cards == nil || len(carla.Cards) != 0 {
		t.Errorf("carla = %+v", carla)
	}
}

func TestPeopleAddPicksTheNextNumber(t *testing.T) {
	dev := &peopleDoorbell{users: []map[string]any{{"employeeNo": "7", "name": "A"}, {"employeeNo": "x9", "name": "B"}}}
	a := peopleApp(t, dev)
	rec := call(a, http.MethodPost, "/api/users", "tok-admin", `{"name":" Invitado ","validFrom":"2026-12-24T00:00:00","validTo":"2026-12-31T23:59:59"}`)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"8"`) {
		t.Fatalf("status = %d body = %q", rec.Code, rec.Body.String())
	}
	u := dev.lastBody["UserInfo"].(map[string]any)
	valid := u["Valid"].(map[string]any)
	if u["name"] != "Invitado" || u["userType"] != "normal" || valid["enable"] != true || valid["endTime"] != "2026-12-31T23:59:59" {
		t.Fatalf("device body = %v", u)
	}
	// Duplicate number: the device refusal reaches the client as 409 with its word.
	rec = call(a, http.MethodPost, "/api/users", "tok-admin", `{"employeeNo":"7","name":"Otra"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "employeeNoAlreadyExist") {
		t.Fatalf("duplicate: status = %d body = %q", rec.Code, rec.Body.String())
	}
}

func TestPeopleRejectBadInput(t *testing.T) {
	a := peopleApp(t, &peopleDoorbell{})
	cases := []struct{ method, path, body string }{
		{http.MethodPost, "/api/users", `{"name":""}`},
		{http.MethodPost, "/api/users", `{"name":"` + strings.Repeat("a", 33) + `"}`},
		{http.MethodPost, "/api/users", `{"name":"a","employeeNo":"a/b"}`},
		{http.MethodPost, "/api/users", `{"name":"a","validTo":"mañana"}`},
		{http.MethodPost, "/api/users", `{"name":"a","validFrom":"2027-01-01T00:00:00","validTo":"2026-01-01T00:00:00"}`},
		{http.MethodPut, "/api/users/a%20b", `{"name":"a"}`},
		{http.MethodPost, "/api/users/1/cards", `{"cardNo":""}`},
		{http.MethodPost, "/api/users/1/cards", `{"cardNo":"12-34"}`},
		{http.MethodDelete, "/api/cards/12%2F3", ``},
	}
	for _, c := range cases {
		if rec := call(a, c.method, c.path, "tok-admin", c.body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s %s: status = %d, want 400", c.method, c.path, c.body, rec.Code)
		}
	}
}

func TestPeopleWritesSendTheStationShapes(t *testing.T) {
	dev := &peopleDoorbell{}
	a := peopleApp(t, dev)

	if rec := call(a, http.MethodPost, "/api/users/5/cards", "tok-admin", `{"cardNo":"0012345678"}`); rec.Code != http.StatusCreated {
		t.Fatalf("add card: %d %q", rec.Code, rec.Body.String())
	}
	card := dev.lastBody["CardInfo"].(map[string]any)
	if card["employeeNo"] != "5" || card["cardNo"] != "0012345678" || card["cardType"] != "normalCard" {
		t.Fatalf("card body = %v", card)
	}

	if rec := call(a, http.MethodDelete, "/api/cards/0012345678", "tok-admin", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete card: %d", rec.Code)
	}
	list := dev.lastBody["CardInfoDelCond"].(map[string]any)["CardNoList"].([]any)
	if list[0].(map[string]any)["cardNo"] != "0012345678" {
		t.Fatalf("card delete body = %v", dev.lastBody)
	}

	if rec := call(a, http.MethodDelete, "/api/users/5", "tok-admin", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete user: %d", rec.Code)
	}
	cond := dev.lastBody["UserInfoDelCond"].(map[string]any)
	if cond["EmployeeNoList"].([]any)[0].(map[string]any)["employeeNo"] != "5" || cond["loginPassword"] != "devpass" {
		t.Fatalf("user delete body = %v", cond)
	}

	if rec := call(a, http.MethodPut, "/api/users/5", "tok-admin", `{"name":"Nuevo"}`); rec.Code != http.StatusOK {
		t.Fatalf("modify: %d", rec.Code)
	}
	if u := dev.lastBody["UserInfo"].(map[string]any); u["employeeNo"] != "5" || u["Valid"].(map[string]any)["enable"] != false {
		t.Fatalf("modify body = %v", u)
	}
}

func TestPeopleCapture(t *testing.T) {
	dev := &peopleDoorbell{}
	a := peopleApp(t, dev)
	if rec := call(a, http.MethodPost, "/api/cards/capture", "tok-admin", ""); rec.Code != http.StatusRequestTimeout {
		t.Fatalf("no card: status = %d", rec.Code)
	}
	dev.capture = "3145680"
	rec := call(a, http.MethodPost, "/api/cards/capture", "tok-admin", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"3145680"`) {
		t.Fatalf("capture: %d %q", rec.Code, rec.Body.String())
	}
}

func TestPeopleWithoutDoorbell(t *testing.T) {
	a := testApp(t, newFakeHA(t), "")
	a.cfg.adminTokens = []string{"tok-admin"}
	if rec := call(a, http.MethodGet, "/api/users", "tok-admin", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
