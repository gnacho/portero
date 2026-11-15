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
	baseURL string
	client  *http.Client
}

func newDoorbellClient(baseURL, username, password string) *doorbellClient {
	transport := &digest.Transport{
		Username: username,
		Password: password,
		// The device hands out a digest nonce per connection and rejects a
		// reused connection with a stale one, so keep-alive is disabled here.
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}
	return &doorbellClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  &http.Client{Timeout: 5 * time.Second, Transport: transport},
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
	res, err := d.client.Do(req)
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
