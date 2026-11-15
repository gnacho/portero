package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
