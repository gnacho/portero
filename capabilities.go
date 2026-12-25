package main

import "net/http"

// Capability names the app understands. A door lists only what this server can
// do with its configuration, so the app hides what would fail.
const (
	capRing      = "ring"       // the phone hears the call
	capOpen      = "open"       // unlock on demand
	capDoorState = "door_state" // lock relay and door mode
	capKeepOpen  = "keep_open"  // always open / resume
	capVideo     = "video"      // live picture
	capListen    = "listen"     // hear the street
	capTalk      = "talk"       // speak through the station
	capAnswer    = "answer"     // answer, hang up and reject the call itself
	capHistory   = "history"    // the station's access log
	capMotion    = "motion"     // motion detection switch and sensitivity
	capCards     = "cards"      // people and cards (admin tokens only)
	capAudio     = "audio"      // station speaker, talk and microphone volumes
	capWake      = "wake"       // the door sleeps and must wake up first
)

type capabilities struct {
	// Type is the kind of door: "hikvision" talks to the station directly,
	// "home_assistant" goes through Home Assistant entities and
	// "fermax_wibox" through wibox-daemon.
	Type         string   `json:"type"`
	Capabilities []string `json:"capabilities"`
	// Admin tells the app this token may manage people, cards and motion.
	Admin bool `json:"admin"`
}

func (a *app) capabilities(admin bool) capabilities {
	out := capabilities{Type: "home_assistant", Capabilities: []string{capRing}, Admin: admin}
	add := func(ok bool, names ...string) {
		if ok {
			out.Capabilities = append(out.Capabilities, names...)
		}
	}
	if a.wibox != nil {
		// No ring, talk, cards or log: wibox-daemon cannot tell any of them.
		out.Type = "fermax_wibox"
		out.Capabilities = []string{capOpen, capWake}
		add(len(a.streams) > 0, capVideo, capListen)
		return out
	}
	bell := a.bell != nil
	if bell {
		out.Type = "hikvision"
	}
	add(bell || a.cfg.relay != "", capOpen)
	add(bell, capDoorState, capKeepOpen)
	// Audio rides on the same go2rtc stream as the picture.
	add(len(a.streams) > 0, capVideo, capListen)
	add(bell, capTalk)
	add(bell || a.cfg.btnAnswer != "", capAnswer)
	add(bell, capHistory, capMotion, capAudio)
	add(bell && admin, capCards)
	return out
}

func (a *app) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.capabilities(a.isAdmin(r)))
}
