package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Device is one doorbell or camera the app can show. The doorbell keeps the
// single-device endpoints (events, action, talk) for compatibility.
type Device struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Camera string `json:"camera,omitempty"`
	Stream string `json:"stream,omitempty"`
}

// parseDevices accepts a JSON array. Empty input falls back to the single
// doorbell described by the legacy environment variables.
func parseDevices(raw, camera, stream string) ([]Device, error) {
	if strings.TrimSpace(raw) == "" {
		return []Device{{
			ID:     "portero",
			Name:   "Videoportero",
			Kind:   "doorbell",
			Camera: camera,
			Stream: stream,
		}}, nil
	}
	var devices []Device
	if err := json.Unmarshal([]byte(raw), &devices); err != nil {
		return nil, fmt.Errorf("DEVICES: %w", err)
	}
	if len(devices) == 0 {
		return nil, fmt.Errorf("DEVICES: empty list")
	}
	seen := make(map[string]bool, len(devices))
	for i := range devices {
		d := &devices[i]
		if d.ID == "" {
			return nil, fmt.Errorf("DEVICES[%d]: missing id", i)
		}
		if seen[d.ID] {
			return nil, fmt.Errorf("DEVICES: duplicate id %q", d.ID)
		}
		seen[d.ID] = true
		if d.Name == "" {
			d.Name = d.ID
		}
		if d.Kind == "" {
			d.Kind = "camera"
		}
		if d.Camera == "" && d.Stream == "" {
			return nil, fmt.Errorf("DEVICES[%d]: need camera or stream", i)
		}
	}
	return devices, nil
}

func (a *app) findDevice(id string) (Device, bool) {
	for _, d := range a.devices {
		if d.ID == id {
			return d, true
		}
	}
	return Device{}, false
}
