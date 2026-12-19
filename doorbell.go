package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/icholy/digest"
)

// doorbellClient reads the call status straight from the doorbell over ISAPI.
// The Home Assistant add-on does not publish the ringing event for this unit,
// but the device reports the call in callStatus within the same second.
type doorbellClient struct {
	baseURL  string
	username string
	password string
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
	return &http.Client{
		Timeout: 5 * time.Second,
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
		return "", fmt.Errorf("open: %s", res.Status)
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
	const body = `<RemoteControlDoor><cmd>open</cmd></RemoteControlDoor>`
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
		return fmt.Errorf("openDoor: %s", res.Status)
	}
	// The device answers 200 with an error document when it refuses, so the
	// status code alone is not enough.
	if !bytes.Contains(payload, []byte("<statusString>OK</statusString>")) {
		return fmt.Errorf("openDoor: rejected: %s", strings.TrimSpace(string(payload)))
	}
	return nil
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
		return fmt.Errorf("callSignal %s: %s", cmd, res.Status)
	}
	if !bytes.Contains(payload, []byte(`"statusCode"`)) || bytes.Contains(payload, []byte("notSupport")) {
		return fmt.Errorf("callSignal %s: rejected: %s", cmd, strings.TrimSpace(string(payload)))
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

	// Pace the frames at 8 kHz µ-law so the device is not flooded.
	buf := make([]byte, 320)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := audio.Read(buf)
		if n > 0 {
			if _, err := conn.Write(buf[:n]); err != nil {
				return err
			}
			time.Sleep(time.Duration(n) * time.Second / 8000)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}

	// Trailing silence so the last syllable is not cut.
	silence := bytes.Repeat([]byte{0xff}, 800)
	_, _ = conn.Write(silence)
	time.Sleep(100 * time.Millisecond)
	return nil
}
