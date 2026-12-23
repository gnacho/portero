package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

const motionPath = "/ISAPI/System/Video/inputs/channels/1/motionDetection"

var (
	motionEnabledRe     = regexp.MustCompile(`<enabled>(true|false)</enabled>`)
	motionSensitivityRe = regexp.MustCompile(`<sensitivityLevel>(\d+)</sensitivityLevel>`)
)

// motionConfig is the part of the station motion detection a phone needs:
// whether it is on and how sensitive it is (1-6 on this station).
type motionConfig struct {
	Enabled     bool `json:"enabled"`
	Sensitivity int  `json:"sensitivity"`
}

func (d *doorbellClient) motionDocument(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+motionPath, nil)
	if err != nil {
		return nil, err
	}
	res, err := d.newClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("motion detection: %s", res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 1<<16))
}

func parseMotion(doc []byte) (motionConfig, error) {
	en := motionEnabledRe.FindSubmatch(doc)
	sens := motionSensitivityRe.FindSubmatch(doc)
	if en == nil || sens == nil {
		return motionConfig{}, errors.New("motion detection: unexpected document")
	}
	n, _ := strconv.Atoi(string(sens[1]))
	return motionConfig{Enabled: string(en[1]) == "true", Sensitivity: n}, nil
}

func (d *doorbellClient) motion(ctx context.Context) (motionConfig, error) {
	doc, err := d.motionDocument(ctx)
	if err != nil {
		return motionConfig{}, err
	}
	return parseMotion(doc)
}

// setMotion changes only enabled and the sensitivity, writing back the rest of
// the document (grid, layout) exactly as the station sent it.
func (d *doorbellClient) setMotion(ctx context.Context, want motionConfig) error {
	doc, err := d.motionDocument(ctx)
	if err != nil {
		return err
	}
	if _, err := parseMotion(doc); err != nil {
		return err
	}
	doc = motionEnabledRe.ReplaceAll(doc, []byte("<enabled>"+strconv.FormatBool(want.Enabled)+"</enabled>"))
	doc = motionSensitivityRe.ReplaceAll(doc, []byte("<sensitivityLevel>"+strconv.Itoa(want.Sensitivity)+"</sensitivityLevel>"))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, d.baseURL+motionPath, bytes.NewReader(doc))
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
	if res.StatusCode != http.StatusOK || !bytes.Contains(payload, []byte("<statusString>OK</statusString>")) {
		return &rejectedError{sub: "motionRejected"}
	}
	return nil
}

func (a *app) handleMotion(w http.ResponseWriter, r *http.Request) {
	if a.bell == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Sin timbre configurado", "code": "no_doorbell"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	cfg, err := a.bell.motion(ctx)
	if err != nil {
		a.peopleFail(w, "motion", err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (a *app) handleSetMotion(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled     *bool `json:"enabled"`
		Sensitivity *int  `json:"sensitivity"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil ||
		(in.Enabled == nil && in.Sensitivity == nil) {
		http.Error(w, "send enabled and/or sensitivity", http.StatusBadRequest)
		return
	}
	if in.Sensitivity != nil && (*in.Sensitivity < 1 || *in.Sensitivity > 6) {
		http.Error(w, "sensitivity must be 1-6", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	cfg, err := a.bell.motion(ctx)
	if err != nil {
		a.peopleFail(w, "motion", err)
		return
	}
	if in.Enabled != nil {
		cfg.Enabled = *in.Enabled
	}
	if in.Sensitivity != nil {
		cfg.Sensitivity = *in.Sensitivity
	}
	if err := a.bell.setMotion(ctx, cfg); err != nil {
		a.peopleFail(w, "setMotion", err)
		return
	}
	a.log.Info("motion", "enabled", cfg.Enabled, "sensitivity", cfg.Sensitivity)
	writeJSON(w, http.StatusOK, cfg)
}
