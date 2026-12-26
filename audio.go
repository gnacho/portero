package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

const (
	audioOutPath   = "/ISAPI/System/Audio/AudioOut/channels/1"
	audioInPath    = "/ISAPI/System/Audio/AudioIn/channels/1"
	deviceInfoPath = "/ISAPI/System/deviceInfo"
	// maxVolume is the top of the station's 0-10 scale (min/max in capabilities).
	maxVolume = 10
)

var (
	volumeRe     = regexp.MustCompile(`<volume>(\d+)</volume>`)
	talkVolumeRe = regexp.MustCompile(`<talkVolume>(\d+)</talkVolume>`)
	modelRe      = regexp.MustCompile(`<model>([^<]*)</model>`)
	firmwareRe   = regexp.MustCompile(`<firmwareVersion>([^<]*)</firmwareVersion>`)
)

// audioConfig is the station's sound, each on its 0-10 scale: the speaker for
// the chime and prompts, the speaker while talking, and the microphone.
type audioConfig struct {
	Speaker    int `json:"speaker"`
	Talk       int `json:"talk"`
	Microphone int `json:"microphone"`
}

func (d *doorbellClient) getDocument(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	res, err := d.newClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", path, res.Status)
	}
	return io.ReadAll(io.LimitReader(res.Body, 1<<16))
}

func (d *doorbellClient) putDocument(ctx context.Context, path string, doc []byte, sub string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, d.baseURL+path, bytes.NewReader(doc))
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
		return &rejectedError{sub: sub}
	}
	return nil
}

func firstInt(re *regexp.Regexp, doc []byte) (int, bool) {
	m := re.FindSubmatch(doc)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(string(m[1]))
	return n, err == nil
}

func (d *doorbellClient) audioDocuments(ctx context.Context) (out, in []byte, cfg audioConfig, err error) {
	if out, err = d.getDocument(ctx, audioOutPath); err != nil {
		return
	}
	if in, err = d.getDocument(ctx, audioInPath); err != nil {
		return
	}
	var ok1, ok2, ok3 bool
	cfg.Speaker, ok1 = firstInt(volumeRe, out)
	cfg.Talk, ok2 = firstInt(talkVolumeRe, out)
	cfg.Microphone, ok3 = firstInt(volumeRe, in)
	if !ok1 || !ok2 || !ok3 {
		err = fmt.Errorf("audio: unexpected document")
	}
	return
}

func (d *doorbellClient) audio(ctx context.Context) (audioConfig, error) {
	_, _, cfg, err := d.audioDocuments(ctx)
	return cfg, err
}

// setAudio writes back the station's own documents with only the volumes
// changed, and only the documents whose volumes did change.
func (d *doorbellClient) setAudio(ctx context.Context, want audioConfig) error {
	out, in, have, err := d.audioDocuments(ctx)
	if err != nil {
		return err
	}
	if want.Speaker != have.Speaker || want.Talk != have.Talk {
		out = volumeRe.ReplaceAll(out, []byte("<volume>"+strconv.Itoa(want.Speaker)+"</volume>"))
		out = talkVolumeRe.ReplaceAll(out, []byte("<talkVolume>"+strconv.Itoa(want.Talk)+"</talkVolume>"))
		if err := d.putDocument(ctx, audioOutPath, out, "audioRejected"); err != nil {
			return err
		}
	}
	if want.Microphone != have.Microphone {
		in = volumeRe.ReplaceAll(in, []byte("<volume>"+strconv.Itoa(want.Microphone)+"</volume>"))
		if err := d.putDocument(ctx, audioInPath, in, "audioRejected"); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) handleAudio(w http.ResponseWriter, r *http.Request) {
	if a.bell == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Sin timbre configurado", "code": "no_doorbell"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	cfg, err := a.bell.audio(ctx)
	if err != nil {
		a.peopleFail(w, "audio", err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (a *app) handleSetAudio(w http.ResponseWriter, r *http.Request) {
	if a.bell == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Sin timbre configurado", "code": "no_doorbell"})
		return
	}
	var in struct {
		Speaker    *int `json:"speaker"`
		Talk       *int `json:"talk"`
		Microphone *int `json:"microphone"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in); err != nil ||
		(in.Speaker == nil && in.Talk == nil && in.Microphone == nil) {
		http.Error(w, "send speaker, talk and/or microphone", http.StatusBadRequest)
		return
	}
	for _, v := range []*int{in.Speaker, in.Talk, in.Microphone} {
		if v != nil && (*v < 0 || *v > maxVolume) {
			http.Error(w, "volumes go from 0 to 10", http.StatusBadRequest)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	cfg, err := a.bell.audio(ctx)
	if err != nil {
		a.peopleFail(w, "audio", err)
		return
	}
	if in.Speaker != nil {
		cfg.Speaker = *in.Speaker
	}
	if in.Talk != nil {
		cfg.Talk = *in.Talk
	}
	if in.Microphone != nil {
		cfg.Microphone = *in.Microphone
	}
	if err := a.bell.setAudio(ctx, cfg); err != nil {
		a.peopleFail(w, "setAudio", err)
		return
	}
	a.log.Info("audio", "speaker", cfg.Speaker, "talk", cfg.Talk, "microphone", cfg.Microphone)
	writeJSON(w, http.StatusOK, cfg)
}

// serverInfo is what the app shows under "Versiones" for a door.
type serverInfo struct {
	Version  string `json:"version"`
	Type     string `json:"type"`
	Model    string `json:"model,omitempty"`
	Firmware string `json:"firmware,omitempty"`
}

// handleInfo answers even when the station does not: the model and firmware
// are then left out, the backend version is still useful.
func (a *app) handleInfo(w http.ResponseWriter, r *http.Request) {
	info := serverInfo{Version: version, Type: a.doorCapabilities(false).Type}
	if a.bell != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if doc, err := a.bell.getDocument(ctx, deviceInfoPath); err == nil {
			if m := modelRe.FindSubmatch(doc); m != nil {
				info.Model = string(m[1])
			}
			if m := firmwareRe.FindSubmatch(doc); m != nil {
				info.Firmware = string(m[1])
			}
		} else {
			a.log.Warn("device info", "error", err)
		}
	}
	writeJSON(w, http.StatusOK, info)
}
