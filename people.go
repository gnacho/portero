package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// People and cards live on the door station itself (ISAPI AccessControl
// UserInfo and CardInfo). portero only relays them: there is no local copy to
// drift from what the reader actually accepts.

const (
	// isapiPage is the largest page the station returns for a search.
	isapiPage = 30
	// maxPeoplePages bounds a listing even if the device keeps saying MORE.
	maxPeoplePages = 400
	// captureWait is how long a capture waits for a card at the reader.
	captureWait = 40 * time.Second
	// isapiTime is the local time format UserInfo.Valid uses.
	isapiTime = "2006-01-02T15:04:05"
)

var (
	// The station takes 1-32 characters for both. Restricting them to a plain
	// alphabet keeps them safe inside a URL path and a JSON body alike.
	employeeNoRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	cardNoRe     = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)

	// Validity the station gets when the caller sets none: the same open
	// window the web UI fills in.
	defaultValidFrom = "2000-01-01T00:00:00"
	defaultValidTo   = "2037-12-31T23:59:59"
)

// rejectedError is the station answering a write with an error document. Its
// subStatusCode (cardNoAlreadyExist, employeeNoAlreadyExist...) is a stable
// device word, safe and useful to hand to the client.
type rejectedError struct{ sub string }

func (e *rejectedError) Error() string { return "doorbell rejected the change: " + e.sub }

var errNoCard = errors.New("no card presented")

type person struct {
	EmployeeNo string   `json:"employeeNo"`
	Name       string   `json:"name"`
	ValidFrom  string   `json:"validFrom,omitempty"`
	ValidTo    string   `json:"validTo,omitempty"`
	Limited    bool     `json:"limited"`
	Cards      []string `json:"cards"`
}

type isapiUser struct {
	EmployeeNo string `json:"employeeNo"`
	Name       string `json:"name"`
	Valid      struct {
		Enable    bool   `json:"enable"`
		BeginTime string `json:"beginTime"`
		EndTime   string `json:"endTime"`
	} `json:"Valid"`
}

type isapiCard struct {
	EmployeeNo string `json:"employeeNo"`
	CardNo     string `json:"cardNo"`
}

// sendJSON writes one document to the station and checks the answer: the
// device replies 200 with an error document when it refuses a change.
func (d *doorbellClient) sendJSON(ctx context.Context, method, path string, body, dst any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, d.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.newClient().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if dst != nil && res.StatusCode == http.StatusOK {
		return json.Unmarshal(payload, dst)
	}
	if err := isapiAccepted(payload); err != nil {
		var doc struct {
			SubStatus string `json:"subStatusCode"`
		}
		if json.Unmarshal(payload, &doc) == nil && doc.SubStatus != "" {
			return &rejectedError{sub: doc.SubStatus}
		}
		return fmt.Errorf("%s: %s: %w", path, res.Status, err)
	}
	return nil
}

// searchAll pages through a UserInfo or CardInfo search.
func searchAll[T any](ctx context.Context, d *doorbellClient, kind string) ([]T, error) {
	var out []T
	for page := 0; page < maxPeoplePages; page++ {
		var raw map[string]map[string]json.RawMessage
		cond := map[string]any{kind + "SearchCond": map[string]any{
			"searchID":             "portero",
			"searchResultPosition": len(out),
			"maxResults":           isapiPage,
		}}
		if err := d.sendJSON(ctx, http.MethodPost, "/ISAPI/AccessControl/"+kind+"/Search?format=json", cond, &raw); err != nil {
			return nil, err
		}
		doc := raw[kind+"Search"]
		var status string
		_ = json.Unmarshal(doc["responseStatusStrg"], &status)
		var items []T
		if list, ok := doc[kind]; ok {
			if err := json.Unmarshal(list, &items); err != nil {
				return nil, err
			}
		}
		out = append(out, items...)
		if status != "MORE" || len(items) == 0 {
			return out, nil
		}
	}
	return out, nil
}

func (d *doorbellClient) listPeople(ctx context.Context) ([]person, error) {
	users, err := searchAll[isapiUser](ctx, d, "UserInfo")
	if err != nil {
		return nil, err
	}
	cards, err := searchAll[isapiCard](ctx, d, "CardInfo")
	if err != nil {
		return nil, err
	}
	byUser := map[string][]string{}
	for _, c := range cards {
		byUser[c.EmployeeNo] = append(byUser[c.EmployeeNo], c.CardNo)
	}
	people := make([]person, 0, len(users))
	for _, u := range users {
		p := person{EmployeeNo: u.EmployeeNo, Name: u.Name, Limited: u.Valid.Enable, Cards: byUser[u.EmployeeNo]}
		if p.Cards == nil {
			p.Cards = []string{}
		}
		if u.Valid.Enable {
			p.ValidFrom, p.ValidTo = u.Valid.BeginTime, u.Valid.EndTime
		}
		people = append(people, p)
	}
	return people, nil
}

// nextEmployeeNo picks the number after the highest numeric one in use.
func nextEmployeeNo(people []person) string {
	highest := 0
	for _, p := range people {
		if n, err := strconv.Atoi(p.EmployeeNo); err == nil && n > highest {
			highest = n
		}
	}
	return strconv.Itoa(highest + 1)
}

func userDocument(p personInput, employeeNo string) map[string]any {
	valid := map[string]any{"enable": false, "beginTime": defaultValidFrom, "endTime": defaultValidTo, "timeType": "local"}
	if p.ValidFrom != "" || p.ValidTo != "" {
		from, to := p.ValidFrom, p.ValidTo
		if from == "" {
			from = defaultValidFrom
		}
		if to == "" {
			to = defaultValidTo
		}
		valid = map[string]any{"enable": true, "beginTime": from, "endTime": to, "timeType": "local"}
	}
	return map[string]any{"UserInfo": map[string]any{
		"employeeNo": employeeNo,
		"name":       p.Name,
		"userType":   "normal",
		"Valid":      valid,
		"doorRight":  "1",
		"RightPlan":  []map[string]any{{"doorNo": 1, "planTemplateNo": "1"}},
	}}
}

func (d *doorbellClient) addPerson(ctx context.Context, p personInput, employeeNo string) error {
	return d.sendJSON(ctx, http.MethodPost, "/ISAPI/AccessControl/UserInfo/Record?format=json", userDocument(p, employeeNo), nil)
}

func (d *doorbellClient) modifyPerson(ctx context.Context, p personInput, employeeNo string) error {
	return d.sendJSON(ctx, http.MethodPut, "/ISAPI/AccessControl/UserInfo/Modify?format=json", userDocument(p, employeeNo), nil)
}

// deletePerson removes a person and, on the station, every card bound to
// them. The device asks for the admin password to delete people.
func (d *doorbellClient) deletePerson(ctx context.Context, employeeNo string) error {
	cond := map[string]any{"EmployeeNoList": []map[string]string{{"employeeNo": employeeNo}}}
	if d.password != "" {
		cond["loginPassword"] = d.password
	}
	return d.sendJSON(ctx, http.MethodPut, "/ISAPI/AccessControl/UserInfo/Delete?format=json",
		map[string]any{"UserInfoDelCond": cond}, nil)
}

func (d *doorbellClient) addCard(ctx context.Context, employeeNo, cardNo string) error {
	return d.sendJSON(ctx, http.MethodPost, "/ISAPI/AccessControl/CardInfo/Record?format=json",
		map[string]any{"CardInfo": map[string]string{"employeeNo": employeeNo, "cardNo": cardNo, "cardType": "normalCard"}}, nil)
}

func (d *doorbellClient) deleteCard(ctx context.Context, cardNo string) error {
	return d.sendJSON(ctx, http.MethodPut, "/ISAPI/AccessControl/CardInfo/Delete?format=json",
		map[string]any{"CardInfoDelCond": map[string]any{"CardNoList": []map[string]string{{"cardNo": cardNo}}}}, nil)
}

// captureCard puts the station reader in capture mode and returns the number
// of the card held against it. The request blocks until a card is read or the
// device gives up.
func (d *doorbellClient) captureCard(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		d.baseURL+"/ISAPI/AccessControl/CaptureCardInfo?format=json", nil)
	if err != nil {
		return "", err
	}
	res, err := d.clientWithTimeout(captureWait).Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	var doc struct {
		CardInfo struct {
			CardNo string `json:"cardNo"`
		} `json:"CardInfo"`
	}
	if res.StatusCode == http.StatusOK && json.Unmarshal(payload, &doc) == nil && doc.CardInfo.CardNo != "" {
		return doc.CardInfo.CardNo, nil
	}
	return "", errNoCard
}

type personInput struct {
	EmployeeNo string `json:"employeeNo"`
	Name       string `json:"name"`
	ValidFrom  string `json:"validFrom"`
	ValidTo    string `json:"validTo"`
}

func (p personInput) validate() error {
	if p.EmployeeNo != "" && !employeeNoRe.MatchString(p.EmployeeNo) {
		return errors.New("employeeNo must be 1-32 letters, digits, _ or -")
	}
	name := strings.TrimSpace(p.Name)
	if name == "" || len(name) > 32 {
		return errors.New("name must be 1-32 bytes")
	}
	for _, t := range []string{p.ValidFrom, p.ValidTo} {
		if t == "" {
			continue
		}
		if _, err := time.Parse(isapiTime, t); err != nil {
			return errors.New("validFrom/validTo must be YYYY-MM-DDTHH:MM:SS")
		}
	}
	if p.ValidFrom != "" && p.ValidTo != "" && p.ValidFrom >= p.ValidTo {
		return errors.New("validFrom must be before validTo")
	}
	return nil
}

// isAdmin says whether a request may manage people and cards: the web login,
// or a bearer token listed in ADMIN_TOKENS. A plain device token opens the
// door but cannot mint a key.
func (a *app) isAdmin(r *http.Request) bool {
	if a.cfg.authPass == "" {
		return true
	}
	if header := r.Header.Get("Authorization"); strings.HasPrefix(header, "Bearer ") {
		token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		for _, want := range a.cfg.adminTokens {
			if subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1 {
				return true
			}
		}
		return false
	}
	user, pass, ok := r.BasicAuth()
	return ok &&
		subtle.ConstantTimeCompare([]byte(user), []byte(a.cfg.authUser)) == 1 &&
		subtle.ConstantTimeCompare([]byte(pass), []byte(a.cfg.authPass)) == 1
}

func (a *app) adminOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.isAdmin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Hace falta un token de administrador", "code": "forbidden"})
			return
		}
		if a.bell == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "Sin timbre configurado", "code": "no_doorbell"})
			return
		}
		next(w, r)
	}
}

func (a *app) peopleFail(w http.ResponseWriter, op string, err error) {
	var rej *rejectedError
	switch {
	case errors.As(err, &rej):
		a.log.Warn("people", "op", op, "rejected", rej.sub)
		writeJSON(w, http.StatusConflict, map[string]string{"error": "El portero ha rechazado el cambio", "code": rej.sub})
	case errors.Is(err, errNoCard):
		writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "No se ha leído ninguna tarjeta", "code": "no_card"})
	default:
		a.log.Warn("people", "op", op, "error", err)
		status, code, msg := describeFailure(err)
		writeJSON(w, status, map[string]string{"error": msg, "code": code})
	}
}

func readPersonInput(w http.ResponseWriter, r *http.Request) (personInput, bool) {
	var in personInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&in); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return in, false
	}
	in.Name = strings.TrimSpace(in.Name)
	if err := in.validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return in, false
	}
	return in, true
}

func (a *app) handleListPeople(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	people, err := a.bell.listPeople(ctx)
	if err != nil {
		a.peopleFail(w, "list", err)
		return
	}
	sort.SliceStable(people, func(i, j int) bool { return people[i].Name < people[j].Name })
	writeJSON(w, http.StatusOK, map[string]any{"users": people})
}

func (a *app) handleAddPerson(w http.ResponseWriter, r *http.Request) {
	in, ok := readPersonInput(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	id := in.EmployeeNo
	if id == "" {
		people, err := a.bell.listPeople(ctx)
		if err != nil {
			a.peopleFail(w, "add", err)
			return
		}
		id = nextEmployeeNo(people)
	}
	if err := a.bell.addPerson(ctx, in, id); err != nil {
		a.peopleFail(w, "add", err)
		return
	}
	a.log.Info("people", "op", "add", "employeeNo", id)
	writeJSON(w, http.StatusCreated, map[string]string{"employeeNo": id})
}

func (a *app) handleModifyPerson(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !employeeNoRe.MatchString(id) {
		http.Error(w, "bad employeeNo", http.StatusBadRequest)
		return
	}
	in, ok := readPersonInput(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := a.bell.modifyPerson(ctx, in, id); err != nil {
		a.peopleFail(w, "modify", err)
		return
	}
	a.log.Info("people", "op", "modify", "employeeNo", id)
	writeJSON(w, http.StatusOK, map[string]string{"employeeNo": id})
}

func (a *app) handleDeletePerson(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !employeeNoRe.MatchString(id) {
		http.Error(w, "bad employeeNo", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := a.bell.deletePerson(ctx, id); err != nil {
		a.peopleFail(w, "delete", err)
		return
	}
	a.log.Info("people", "op", "delete", "employeeNo", id)
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) handleAddCard(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !employeeNoRe.MatchString(id) {
		http.Error(w, "bad employeeNo", http.StatusBadRequest)
		return
	}
	var in struct {
		CardNo string `json:"cardNo"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil || !cardNoRe.MatchString(in.CardNo) {
		http.Error(w, "cardNo must be 1-32 letters or digits", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := a.bell.addCard(ctx, id, in.CardNo); err != nil {
		a.peopleFail(w, "addCard", err)
		return
	}
	// The card number is the key itself: it is never logged.
	a.log.Info("people", "op", "addCard", "employeeNo", id)
	w.WriteHeader(http.StatusCreated)
}

func (a *app) handleDeleteCard(w http.ResponseWriter, r *http.Request) {
	card := r.PathValue("card")
	if !cardNoRe.MatchString(card) {
		http.Error(w, "bad cardNo", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := a.bell.deleteCard(ctx, card); err != nil {
		a.peopleFail(w, "deleteCard", err)
		return
	}
	a.log.Info("people", "op", "deleteCard")
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) handleCaptureCard(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), captureWait)
	defer cancel()
	card, err := a.bell.captureCard(ctx)
	if err != nil {
		a.peopleFail(w, "capture", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"cardNo": card})
}
