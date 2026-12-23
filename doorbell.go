package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/icholy/digest"
)

// doorbellClient reads the call status straight from the doorbell over ISAPI.
// The Home Assistant add-on does not publish the ringing event for this unit,
// but the device reports the call in callStatus within the same second.
// errChannelBusy marks the one case the device reports as a conflict rather
// than a fault: the single two-way audio channel is already taken. It is not a
// failure of ours or of the device, and the caller needs to be told apart from
// a real breakage so it can say who is holding it.
var errChannelBusy = errors.New("the audio channel is already in use")

type doorbellClient struct {
	baseURL  string
	username string
	password string

	// talking is held for the length of a talk. The device has one channel and
	// answers a second open with Device Busy, so a second attempt from this
	// service is refused here instead of being taken to the device to be
	// refused there.
	talking atomic.Bool
}

func newDoorbellClient(baseURL, username, password string) *doorbellClient {
	return &doorbellClient{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: username,
		password: password,
	}
}

// newClient builds a one-shot digest client. The device rejects a nonce reused
// across requests, so every poll negotiates its own challenge.
func (d *doorbellClient) newClient() *http.Client {
	return d.clientWithTimeout(5 * time.Second)
}

// clientWithTimeout is newClient for the few calls that legitimately wait on
// the device, such as a card capture that lasts until a card is presented.
func (d *doorbellClient) clientWithTimeout(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &digest.Transport{
			Username:  d.username,
			Password:  d.password,
			Transport: &http.Transport{DisableKeepAlives: true},
		},
	}
}

type callStatusResponse struct {
	CallStatus struct {
		Status string `json:"status"`
	} `json:"CallStatus"`
}

// callStatus returns the raw device status ("idle", "ringing", "onCall"...).
func (d *doorbellClient) callStatus(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		d.baseURL+"/ISAPI/VideoIntercom/callStatus?format=json", nil)
	if err != nil {
		return "", err
	}
	res, err := d.newClient().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("callStatus: %s", res.Status)
	}
	var payload callStatusResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&payload); err != nil {
		return "", err
	}
	status := strings.ToLower(strings.TrimSpace(payload.CallStatus.Status))
	if status == "" {
		return "", fmt.Errorf("callStatus: empty status")
	}
	return status, nil
}

// normaliseCall maps the device status onto the values the UI understands.
func normaliseCall(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "idle", "unknown", "unavailable":
		return "idle"
	case "ringing", "ring":
		return "ringing"
	case "oncall", "on_call", "answered", "talking":
		return "onCall"
	default:
		return strings.ToLower(raw)
	}
}

// isapiStatusOK is the statusCode the device returns when it accepts a command.
const isapiStatusOK = 1

// isapiStatusBusy is what it returns when the resource is already taken,
// measured on the second open of the two-way audio channel:
//
//	<statusCode>2</statusCode><statusString>Device Busy</statusString>
//	<subStatusCode>deviceBusy</subStatusCode>
const isapiStatusBusy = 2

// talkSampleRate is G.711 µ-law, 8 kHz mono: one byte per sample.
const talkSampleRate = 8000

// talkWriteTimeout bounds a single frame write. 320 bytes is 40 ms of audio and
// leaves the kernel buffer immediately on a healthy socket, so anything near
// this means the device is not reading.
const talkWriteTimeout = 5 * time.Second

// challenge performs an unauthenticated request to obtain a fresh digest
// challenge. Hikvision invalidates a nonce after use, and a streamed body can
// not be replayed across the 401 retry, so the audio upload signs itself with a
// nonce fetched immediately before.
func (d *doorbellClient) challenge(ctx context.Context) (*digest.Challenge, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+"/ISAPI/System/TwoWayAudio/channels", nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusUnauthorized {
		return nil, fmt.Errorf("challenge: unexpected status %s", res.Status)
	}
	chal, err := digest.FindChallenge(res.Header)
	if err != nil {
		return nil, fmt.Errorf("challenge: %w", err)
	}
	return chal, nil
}

func (d *doorbellClient) openChannel(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		d.baseURL+"/ISAPI/System/TwoWayAudio/channels/1/open", nil)
	if err != nil {
		return "", err
	}
	res, err := d.newClient().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		// The device explains itself in the body, in XML here rather than the
		// JSON the command endpoints use: statusCode 2 with subStatusCode
		// deviceBusy is the channel being held, which is a conflict and not a
		// fault. The status line alone says 500 and means nothing of the sort.
		if isChannelBusy(body) {
			return "", errChannelBusy
		}
		return "", fmt.Errorf("open: %s: %s", res.Status, strings.TrimSpace(string(body)))
	}
	var payload struct {
		SessionID string `xml:"sessionId"`
	}
	if err := xml.Unmarshal(body, &payload); err == nil && payload.SessionID != "" {
		return payload.SessionID, nil
	}
	return "", nil
}

func (d *doorbellClient) closeChannel(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		d.baseURL+"/ISAPI/System/TwoWayAudio/channels/1/close", nil)
	if err != nil {
		return err
	}
	res, err := d.newClient().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("close: %s", res.Status)
	}
	return nil
}

// openDoor unlocks the door through the device itself. The doorbell owns the
// unlock window, so unlike the Home Assistant relay there is no pulse to
// schedule and nothing left open if this process dies mid-way.
func (d *doorbellClient) openDoor(ctx context.Context) error {
	return d.doorCommand(ctx, "open")
}

// doorCommand sends a remote door command to the station. The device accepts
// open, close, alwaysOpen (keep it unlocked) and resume (back to normal mode).
func (d *doorbellClient) doorCommand(ctx context.Context, cmd string) error {
	switch cmd {
	case "open", "close", "alwaysOpen", "resume":
	default:
		return fmt.Errorf("doorCommand: unknown command %q", cmd)
	}
	body := `<RemoteControlDoor><cmd>` + cmd + `</cmd></RemoteControlDoor>`
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		d.baseURL+"/ISAPI/AccessControl/RemoteControl/door/1", strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml")
	res, err := d.newClient().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("doorCommand: %s", res.Status)
	}
	// The device answers 200 with an error document when it refuses, so the
	// status code alone is not enough.
	if !bytes.Contains(payload, []byte("<statusString>OK</statusString>")) {
		return fmt.Errorf("doorCommand: rejected: %s", strings.TrimSpace(string(payload)))
	}
	return nil
}

// callerInfo is the address the door station is configured with. The device
// returns the same shape all day; it only changes when the intercom setup is
// edited on the unit or in the web UI.
type callerInfo struct {
	Building int    `json:"buildingNo"`
	Floor    int    `json:"floorNo"`
	Zone     int    `json:"zoneNo"`
	Unit     int    `json:"unitNo"`
	Device   int    `json:"devNo"`
	DevType  int    `json:"devType"`
	LockNum  int    `json:"lockNum"`
	Status   string `json:"status"`
}

// doorStatus is the access controller working status: doorLockStatus is the
// relay (0 locked, 1 open, 2-4 alarms), doorStatus is the door mode (1 sleep,
// 2 always open, 3 always locked, 4 controlled) and magneticStatus the door
// contact (0 closed, 1 open, 2-4 alarms).
type doorStatus struct {
	Lock   int    `json:"lock"`
	Status int    `json:"status"`
	Magnet int    `json:"magnet"`
	Net    string `json:"net,omitempty"`
}

// getJSON reads one ISAPI document with the same digest client the rest of the
// doorbell calls use.
func (d *doorbellClient) getJSON(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+path, nil)
	if err != nil {
		return err
	}
	res, err := d.newClient().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", path, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(dst)
}

func (d *doorbellClient) callerInfo(ctx context.Context) (callerInfo, error) {
	var raw struct {
		CallerInfo callerInfo `json:"CallerInfo"`
	}
	err := d.getJSON(ctx, "/ISAPI/VideoIntercom/callerInfo", &raw)
	return raw.CallerInfo, err
}

func (d *doorbellClient) doorStatus(ctx context.Context) (doorStatus, error) {
	var raw struct {
		AcsWorkStatus struct {
			DoorLockStatus []int  `json:"doorLockStatus"`
			DoorStatus     []int  `json:"doorStatus"`
			MagneticStatus []int  `json:"magneticStatus"`
			NetStatus      string `json:"netStatus"`
		} `json:"AcsWorkStatus"`
	}
	if err := d.getJSON(ctx, "/ISAPI/AccessControl/AcsWorkStatus?format=json", &raw); err != nil {
		return doorStatus{}, err
	}
	w := raw.AcsWorkStatus
	if len(w.DoorLockStatus) == 0 && len(w.DoorStatus) == 0 && len(w.MagneticStatus) == 0 {
		return doorStatus{}, errors.New("doorbell: empty work status")
	}
	out := doorStatus{Net: w.NetStatus}
	if len(w.DoorLockStatus) > 0 {
		out.Lock = w.DoorLockStatus[0]
	}
	if len(w.DoorStatus) > 0 {
		out.Status = w.DoorStatus[0]
	}
	if len(w.MagneticStatus) > 0 {
		out.Magnet = w.MagneticStatus[0]
	}
	return out, nil
}

// openAlertStream starts the device's live event stream. The client has no
// overall timeout: the response is a long-lived stream and is only closed when
// ctx is cancelled.
func (d *doorbellClient) openAlertStream(ctx context.Context) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		d.baseURL+"/ISAPI/Event/notification/alertStream", nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport: &digest.Transport{Username: d.username, Password: d.password},
	}
	return client.Do(req)
}

// accessEvent is one row of the device access log. Which fields are present
// depends on the event: a card read carries cardNo/cardNo name, a door action
// carries doorNo, a login carries remoteHostAddr.
type accessEvent struct {
	Major      int    `json:"major"`
	Minor      int    `json:"minor"`
	Time       string `json:"time"`
	DoorNo     int    `json:"doorNo,omitempty"`
	CardNo     string `json:"cardNo,omitempty"`
	Name       string `json:"name,omitempty"`
	EmployeeNo string `json:"employeeNoString,omitempty"`
	NetUser    string `json:"netUser,omitempty"`
	RemoteHost string `json:"remoteHostAddr,omitempty"`
	SerialNo   int64  `json:"serialNo,omitempty"`
	Picture    string `json:"pictureURL,omitempty"`
}

type accessHistory struct {
	Total  int           `json:"total"`
	Events []accessEvent `json:"events"`
}

// accessHistory searches the device access log, newest first. The device has
// no separate count endpoint on this model: totalMatches comes with the search.
func (d *doorbellClient) accessHistory(ctx context.Context, major, limit int) (accessHistory, error) {
	if major < 0 || limit < 1 {
		return accessHistory{}, errors.New("doorbell: bad history query")
	}
	body, err := json.Marshal(map[string]any{
		"AcsEventCond": map[string]any{
			"searchID":             "portero",
			"searchResultPosition": 0,
			"maxResults":           limit,
			"major":                major,
			"minor":                0,
			"timeReverseOrder":     true,
		},
	})
	if err != nil {
		return accessHistory{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		d.baseURL+"/ISAPI/AccessControl/AcsEvent?format=json", bytes.NewReader(body))
	if err != nil {
		return accessHistory{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.newClient().Do(req)
	if err != nil {
		return accessHistory{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return accessHistory{}, fmt.Errorf("access history: %s", res.Status)
	}
	var raw struct {
		AcsEvent struct {
			TotalMatches int           `json:"totalMatches"`
			InfoList     []accessEvent `json:"InfoList"`
		} `json:"AcsEvent"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&raw); err != nil {
		return accessHistory{}, err
	}
	events := raw.AcsEvent.InfoList
	if events == nil {
		events = []accessEvent{}
	}
	return accessHistory{Total: raw.AcsEvent.TotalMatches, Events: events}, nil
}

// picture asks the doorbell for a still of its main stream. The device serves
// JPEG straight from ISAPI, so a snapshot does not depend on go2rtc or on Home
// Assistant being up; the caller falls back to go2rtc when this fails.
func (d *doorbellClient) picture(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		d.baseURL+"/ISAPI/Streaming/channels/101/picture?snapShotImageType=JPEG", nil)
	if err != nil {
		return nil, err
	}
	res, err := d.newClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("picture: %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if kind := http.DetectContentType(body); !strings.HasPrefix(kind, "image/") {
		return nil, fmt.Errorf("picture: not an image (%s)", kind)
	}
	return body, nil
}

// callSignal sends an answer or cancel command. The Home Assistant add-on fails
// on this unit, but the device accepts the ISAPI call directly.
func (d *doorbellClient) callSignal(ctx context.Context, cmd string) error {
	body := fmt.Sprintf(`{"CallSignal":{"cmdType":%q}}`, cmd)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		d.baseURL+"/ISAPI/VideoIntercom/callSignal?format=json", strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.newClient().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("callSignal %s: %s: %s", cmd, res.Status, strings.TrimSpace(string(payload)))
	}
	if err := isapiAccepted(payload); err != nil {
		return fmt.Errorf("callSignal %s: %w", cmd, err)
	}
	return nil
}

// isChannelBusy reports whether an ISAPI error document is the two-way audio
// channel already being held. Either marker is enough: the numeric code is the
// documented one, and subStatusCode is the one that survives a translated
// statusString.
func isChannelBusy(payload []byte) bool {
	var res struct {
		StatusCode int    `xml:"statusCode"`
		SubStatus  string `xml:"subStatusCode"`
	}
	if err := xml.Unmarshal(payload, &res); err != nil {
		return false
	}
	return res.StatusCode == isapiStatusBusy ||
		strings.EqualFold(res.SubStatus, "deviceBusy")
}

// isapiAccepted reports whether a JSON ISAPI response is an acceptance. The
// device answers statusCode 1 with statusString OK when it takes a command, and
// this unit rejects with an HTTP error on the callSignal endpoint, but it does
// answer 200 with an error document on the door endpoint, so the status code
// alone is not something to rely on.
func isapiAccepted(payload []byte) error {
	var res struct {
		StatusCode   *int   `json:"statusCode"`
		StatusString string `json:"statusString"`
		SubStatus    string `json:"subStatusCode"`
		ErrorMsg     string `json:"errorMsg"`
	}
	if err := json.Unmarshal(payload, &res); err != nil {
		return fmt.Errorf("unreadable response: %s", strings.TrimSpace(string(payload)))
	}
	if res.StatusCode == nil {
		return fmt.Errorf("response carries no status: %s", strings.TrimSpace(string(payload)))
	}
	if *res.StatusCode != isapiStatusOK || !strings.EqualFold(res.StatusString, "OK") {
		return fmt.Errorf("rejected: %s", strings.TrimSpace(string(payload)))
	}
	return nil
}

// talk opens the two-way audio channel, streams the µ-law body to the device and
// closes the channel when the reader ends or the context is cancelled.
//
// The device does not accept a chunked body: the audio request must carry
// Content-Length: 0 and the raw µ-law frames are written on the same socket
// after the response headers, paced at the codec rate.
func (d *doorbellClient) talk(ctx context.Context, audio io.Reader) error {
	if !d.talking.CompareAndSwap(false, true) {
		return errChannelBusy
	}
	defer d.talking.Store(false)

	if _, err := d.openChannel(ctx); err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.closeChannel(closeCtx)
	}()

	chal, err := d.challenge(ctx)
	if err != nil {
		return err
	}
	const audioPath = "/ISAPI/System/TwoWayAudio/channels/1/audioData"
	creds, err := digest.Digest(chal, digest.Options{
		Method:   http.MethodPut,
		URI:      audioPath,
		Username: d.username,
		Password: d.password,
	})
	if err != nil {
		return err
	}

	parsed, err := url.Parse(d.baseURL)
	if err != nil {
		return err
	}
	addr := parsed.Host
	if parsed.Port() == "" {
		addr = parsed.Host + ":80"
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Closing the socket is the only thing that unblocks a parked read or
	// write: cancelling the context does not reach them. Without this, a
	// doorbell that stops draining its window parks the write forever, the
	// goroutine leaks and the deferred close never runs, which leaves the one
	// audio channel the device has open until a restart.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()

	header := fmt.Sprintf(
		"PUT %s HTTP/1.1\r\nHost: %s\r\nAuthorization: %s\r\n"+
			"Content-Type: application/octet-stream\r\nContent-Length: 0\r\n"+
			"Connection: close\r\n\r\n",
		audioPath, parsed.Host, creds.String())
	if _, err := io.WriteString(conn, header); err != nil {
		return err
	}

	reader := bufio.NewReader(conn)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	res, err := http.ReadResponse(reader, nil)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("audioData: %s", res.Status)
	}
	_ = conn.SetReadDeadline(time.Time{})

	// Pace the frames at 8 kHz µ-law so the device is not flooded. Measured
	// against a fixed start time, not by sleeping the length of each chunk:
	// that way the time spent reading and writing is part of the budget
	// instead of being added on top of it, which fed the device slowly and
	// drifted further behind the longer someone talked.
	write := func(b []byte) error {
		if err := conn.SetWriteDeadline(time.Now().Add(talkWriteTimeout)); err != nil {
			return err
		}
		_, err := conn.Write(b)
		return err
	}
	started := time.Now()
	var sent int
	buf := make([]byte, 320)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := audio.Read(buf)
		if n > 0 {
			if err := write(buf[:n]); err != nil {
				return err
			}
			sent += n
			if wait := time.Duration(sent)*time.Second/talkSampleRate - time.Since(started); wait > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(wait):
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}

	// Trailing silence so the last syllable is not cut.
	_ = write(bytes.Repeat([]byte{0xff}, 800))
	select {
	case <-ctx.Done():
	case <-time.After(100 * time.Millisecond):
	}
	return nil
}
