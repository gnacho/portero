const $ = (id) => document.getElementById(id);

const video = $("video");
const statusEl = $("status");
const statusText = $("statusText");
const ringing = $("ringing");
const note = $("note");
const soundBtn = $("sound");
const fullBtn = $("fullscreen");
const openBtn = $("openBtn");
const openLabel = $("openLabel");
const meta = $("meta");
const player = $("player");
const resumeBtn = $("resume");
const alertBox = $("alert");

let pc = null;
let paused = false;
let prevCall = null;
let ringCooldown = 0;
let audioCtx = null;
let ringTimer = null;
let retry = 0;
let retryTimer = null;
let lastState = null;
let armed = false;
let armedTimer = null;
let fallbackTimer = null;
let transport = "webrtc";
// How long to wait for WebRTC before falling back. On the LAN it reaches
// "connected" in 0.32 s, measured, so this is an eightfold margin. It cannot be
// replaced by iceConnectionState === "failed": the browser takes longer than
// this to declare failure, and the doorbell is ringing meanwhile.
const FALLBACK_MS = 2500;

// webrtcBroken is set once the TCP fallback has been needed: go2rtc only offers
// LAN candidates on UDP 8555, so outside the LAN WebRTC never connects and
// retrying it first would cost the wait again on every reconnect. Remembered
// for the tab, so a reload on the same network goes straight to TCP; coming
// back onto the LAN later starts clean, and both reconnect buttons clear it on
// purpose for the case of walking in the door.
let webrtcBroken = readFlag("webrtcBroken");

function readFlag(key) {
  try {
    return sessionStorage.getItem(key) === "1";
  } catch {
    return false;
  }
}

function writeFlag(key, value) {
  try {
    if (value) sessionStorage.setItem(key, "1");
    else sessionStorage.removeItem(key);
  } catch {
    // Private mode, or storage disabled. The flag is an optimisation.
  }
}
// What to say once the progressive stream actually plays.
let tcpNote = "";

// The call states that mean something is happening at the door. Listed rather
// than inferred from "not idle": anything the page does not know, a source that
// failed or a word a new firmware invents, must not ring the house.
const RINGING = "ringing";
const ON_CALL = "oncall";

// Which call states each button means something in. The device accepts answer
// and cancel over an idle doorbell and happily returns statusCode 1, so without
// this the page confirms calls that never happened. Abrir is missing on purpose:
// opening for someone who already rang off is a real thing to want.
const ACTION_STATES = {
  answer: new Set(["ringing"]),
  reject: new Set(["ringing"]),
  hangup: new Set(["ringing", "onCall"]),
};

const callButtons = Array.from(document.querySelectorAll("[data-action]"))
  .filter((button) => button.dataset.action in ACTION_STATES);

// applyCallState enables only the buttons that can do something right now. Call
// state comes from /api/state, which is polled every second, so this is never
// more than a second behind the gate.
function applyCallState(call) {
  const state = (call || "").toLowerCase();
  for (const button of callButtons) {
    const allowed = ACTION_STATES[button.dataset.action];
    const usable = Array.from(allowed).some((s) => s.toLowerCase() === state);
    button.disabled = !usable;
    button.setAttribute("aria-disabled", String(!usable));
  }
}
applyCallState("idle");

// showErrors surfaces what /api/state reports as broken, so an unreachable
// doorbell is visible instead of silently showing "unknown". A rejected Home
// Assistant token gets its own sentence: the status code alone tells nobody
// what to do, and the door and the call status no longer depend on it.
function showErrors(state) {
  const errors = Array.isArray(state.errors) ? state.errors : [];
  const unauthorized = state.ha_auth === "unauthorized";
  if (errors.length === 0 && !unauthorized) {
    alertBox.hidden = true;
    alertBox.textContent = "";
    return;
  }
  alertBox.hidden = false;
  alertBox.textContent = "";
  const items = document.createElement("ul");
  if (unauthorized) {
    const item = document.createElement("li");
    item.textContent =
      "Home Assistant rechaza el token: hay que renovarlo. Solo afecta a las " +
      "miniaturas de las otras cámaras; el portero y la puerta funcionan.";
    items.appendChild(item);
  }
  for (const error of errors) {
    const item = document.createElement("li");
    item.textContent = error;
    items.appendChild(item);
  }
  const count = items.childElementCount;
  const title = document.createElement("strong");
  title.textContent = count === 1 ? "Hay un problema" : `Hay ${count} problemas`;
  alertBox.append(title, items);
}

function ensureAudio() {
  if (!audioCtx) {
    const Ctx = window.AudioContext || window.webkitAudioContext;
    if (!Ctx) return null;
    audioCtx = new Ctx();
  }
  if (audioCtx.state === "suspended") audioCtx.resume().catch(() => {});
  return audioCtx;
}

function beep() {
  const ctx = ensureAudio();
  if (!ctx) return;
  const osc = ctx.createOscillator();
  const gain = ctx.createGain();
  osc.type = "sine";
  osc.frequency.value = 880;
  osc.connect(gain).connect(ctx.destination);
  const now = ctx.currentTime;
  gain.gain.setValueAtTime(0.0001, now);
  gain.gain.exponentialRampToValueAtTime(0.35, now + 0.02);
  gain.gain.exponentialRampToValueAtTime(0.0001, now + 0.55);
  osc.start(now);
  osc.stop(now + 0.6);
}

function startRing() {
  player.dataset.ring = "on";
  if (ringTimer) return;
  beep();
  ringTimer = setInterval(beep, 900);
}

function stopRing() {
  player.dataset.ring = "off";
  if (ringTimer) {
    clearInterval(ringTimer);
    ringTimer = null;
  }
}

function setStatus(text, tone) {
  statusText.textContent = text;
  statusEl.dataset.tone = tone;
}

// One element carries two unrelated things: what the video is doing, and what
// the last action did. They used to collide, and the collision always went the
// wrong way: press Abrir, read "Puerta abierta", and the next event from the
// stream replaced it with a remark about the transport. Standing at the door
// that is not cosmetic, because you cannot tell whether the pulse went through,
// and the next thing you do is press it again.
//
// So an answer to something the user just did outranks a remark about the
// stream, for as long as it takes to read it.
const ANSWER_HOLD_MS = 4000;
let answerUntil = 0;

function showNote(text) {
  if (Date.now() < answerUntil) return;
  writeNote(text);
}

// showAnswer is for the result of an action: it wins, and it holds.
function showAnswer(text) {
  answerUntil = text ? Date.now() + ANSWER_HOLD_MS : 0;
  writeNote(text);
}

function writeNote(text) {
  if (!text) {
    note.hidden = true;
    note.textContent = "";
    return;
  }
  note.hidden = false;
  note.textContent = text;
}

function waitIce(conn, timeout = 2500) {
  return new Promise((resolve) => {
    if (conn.iceGatheringState === "complete") return resolve();
    const done = () => {
      conn.removeEventListener("icegatheringstatechange", check);
      resolve();
    };
    const check = () => {
      if (conn.iceGatheringState === "complete") done();
    };
    conn.addEventListener("icegatheringstatechange", check);
    setTimeout(done, timeout);
  });
}

function clearVideo() {
  clearTimeout(fallbackTimer);
  if (pc) {
    pc.close();
    pc = null;
  }
  video.srcObject = null;
  if (video.getAttribute("src")) {
    video.removeAttribute("src");
    video.load();
  }
}

// playOverTcp uses the progressive fMP4 endpoint of go2rtc, which carries video
// and audio over the same HTTP connection as the page, so it works through the
// tunnel where WebRTC cannot negotiate a route.
function playOverTcp(reason) {
  if (paused) return;
  clearVideo();
  transport = "mp4";
  webrtcBroken = true;
  writeFlag("webrtcBroken", true);
  tcpNote = reason || (video.muted ? "Vídeo por TCP. Pulsa el altavoz para oír." : "");
  video.src = "/go2rtc/api/stream.mp4?ts=" + Date.now();
  video.play().catch(() => showNote("Pulsa el vídeo para iniciar la reproducción"));
  // Live is claimed when there is an image, not when the request leaves. The
  // status is what tells a person whether they are looking at the door right
  // now, and saying live without a frame behind it is worse than saying
  // nothing: they end up talking to a stream that is not there.
  setStatus("Conectando", "idle");
  showNote(tcpNote);
}

async function connect() {
  clearTimeout(retryTimer);
  paused = false;
  resumeBtn.hidden = true;
  video.poster = "";
  clearVideo();
  setStatus("Conectando", "idle");
  showNote("Conectando al videoportero");

  if (webrtcBroken) {
    playOverTcp();
    return;
  }
  transport = "webrtc";

  try {
    pc = new RTCPeerConnection({ iceServers: [] });
    pc.addTransceiver("video", { direction: "recvonly" });
    pc.addTransceiver("audio", { direction: "recvonly" });

    pc.ontrack = (event) => {
      video.srcObject = event.streams[0];
      video.play().catch(() => showNote("Pulsa el vídeo para iniciar la reproducción"));
    };

    pc.onconnectionstatechange = () => {
      if (!pc) return;
      if (pc.connectionState === "connected") {
        retry = 0;
        clearTimeout(fallbackTimer);
        setStatus("En vivo", "live");
        showNote(video.muted ? "Vídeo en vivo. Pulsa el altavoz para oír." : "");
      } else if (["failed", "disconnected", "closed"].includes(pc.connectionState)) {
        if (transport === "webrtc") {
          playOverTcp("WebRTC no conecta, vídeo por TCP");
          return;
        }
        scheduleRetry();
      }
    };

    const offer = await pc.createOffer();
    await pc.setLocalDescription(offer);
    await waitIce(pc);

    const res = await fetch("/api/webrtc", {
      method: "POST",
      headers: { "Content-Type": "application/sdp" },
      body: pc.localDescription.sdp,
    });
    if (!res.ok) throw new Error("stream " + res.status);
    const answer = await res.text();
    await pc.setRemoteDescription({ type: "answer", sdp: answer });

    clearTimeout(fallbackTimer);
    fallbackTimer = setTimeout(() => {
      if (!paused && transport === "webrtc" && (!pc || pc.connectionState !== "connected")) {
        playOverTcp("WebRTC no conecta, vídeo por TCP");
      }
    }, FALLBACK_MS);
  } catch (err) {
    console.error(err);
    if (transport === "webrtc" && !paused) {
      playOverTcp("WebRTC no conecta, vídeo por TCP");
      return;
    }
    scheduleRetry(err);
  }
}

function stopStream(reason) {
  paused = true;
  clearTimeout(retryTimer);
  retry = 0;
  clearVideo();
  video.poster = "/api/snapshot.jpg?ts=" + Date.now();
  resumeBtn.hidden = false;
  setStatus("En pausa", "idle");
  showNote(reason || "Vídeo cerrado");
}

function scheduleRetry(err) {
  if (paused) return;
  clearVideo();
  setStatus("Sin vídeo", "down");
  showNote(err ? "No se pudo abrir el vídeo. Reintentando…" : "Conexión perdida. Reintentando…");
  const delay = [1000, 2000, 5000, 10000][Math.min(retry, 3)];
  retry += 1;
  clearTimeout(retryTimer);
  retryTimer = setTimeout(connect, delay);
}

async function refreshState() {
  try {
    const res = await fetch("/api/state", { cache: "no-store" });
    if (!res.ok) throw new Error("state " + res.status);
    const data = await res.json();
    lastState = data;
    showErrors(data);
    const call = (data.call || "").toLowerCase();
    applyCallState(call);
    const isRing = call === RINGING;
    const inCall = call === ON_CALL;
    const wasActive = prevCall === RINGING || prevCall === ON_CALL;
    ringing.hidden = !isRing;
    if (isRing) {
      setStatus("Llamada", "ring");
      if (!document.hidden) startRing();
      if (paused && Date.now() > ringCooldown) connect();
      if (video.muted) showNote("Llamada entrante. Pulsa el altavoz para oír.");
    } else if (inCall) {
      // Answered, here or on an indoor station: the ring stops, the video stays.
      stopRing();
      setStatus("En llamada", "live");
      if (paused && Date.now() > ringCooldown) connect();
    } else if (wasActive && paused === false) {
      stopRing();
      stopStream("Llamada terminada");
    } else if (data.online) {
      stopRing();
      const playing = Boolean(video.srcObject) || Boolean(video.getAttribute("src"));
      setStatus(playing ? "En vivo" : "Conectando", playing ? "live" : "idle");
    } else {
      setStatus("Sin respuesta", "down");
    }
    prevCall = call;
    const stamp = new Date(data.updated_at || Date.now());
    meta.textContent = `Portero · ${data.online ? "ok" : "sin respuesta"} · ${stamp.toLocaleTimeString("es-ES")}`;
  } catch (err) {
    // The fetch that failed is the one to this service, not to Home Assistant:
    // the container may be restarting, the tunnel may be down, the phone may
    // have lost its link. Naming Home Assistant sent people to look at a
    // machine that was working.
    setStatus("Sin respuesta", "down");
    meta.textContent = "Portero · sin conexión con el servidor";
    applyCallState("idle");
    showErrors({ errors: ["No se pudo consultar el estado: " + (err.message || err)] });
  }
}

async function act(action, button) {
  button.disabled = true;
  try {
    const res = await fetch("/api/action", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action }),
    });
    if (!res.ok) {
      const body = await res.json().catch(() => ({}));
      // The server answers with a sentence meant for whoever is reading it, so
      // it is shown as it is. Prefixing produced "No se pudo ejecutar: No se ha
      // podido contactar con el portero".
      const failure = new Error(body.error || `El servidor ha respondido ${res.status}`);
      failure.fromServer = true;
      throw failure;
    }
    showAnswer(messageFor(action));
    if (action === "hangup") {
      ringCooldown = Date.now() + 8000;
      stopRing();
      stopStream("Has colgado. Vídeo cerrado.");
    }
  } catch (err) {
    console.error(err);
    // A failed fetch is this page not reaching the service at all, which is a
    // different thing from the service reporting a failure, and "Failed to
    // fetch" is not a sentence anybody can act on.
    showAnswer(err.fromServer ? err.message : "Sin conexión con el servidor. Inténtalo otra vez.");
  } finally {
    setTimeout(() => {
      if (button.dataset.action in ACTION_STATES) {
        applyCallState(lastState ? lastState.call : "idle");
      } else {
        button.disabled = false;
      }
    }, 400);
  }
}

function messageFor(action) {
  switch (action) {
    case "answer": return "Llamada contestada";
    case "hangup": return "Llamada colgada";
    case "reject": return "Llamada rechazada";
    case "open": return "Puerta abierta";
    default: return "Hecho";
  }
}

function armOpen() {
  if (armed) {
    clearTimeout(armedTimer);
    armed = false;
    openBtn.dataset.armed = "false";
    openLabel.textContent = "Abrir";
    act("open", openBtn);
    return;
  }
  armed = true;
  openBtn.dataset.armed = "true";
  openLabel.textContent = "Confirmar";
  showAnswer("Pulsa otra vez para abrir la puerta");
  armedTimer = setTimeout(() => {
    armed = false;
    openBtn.dataset.armed = "false";
    openLabel.textContent = "Abrir";
    showAnswer("");
  }, 3000);
}

document.querySelectorAll("[data-action]").forEach((button) => {
  button.addEventListener("click", () => {
    const action = button.dataset.action;
    if (action === "open") {
      armOpen();
      return;
    }
    // Answering means wanting to hear whoever is at the door, so it turns the
    // sound on too. The two are fired together and neither waits for the
    // other: video.play() does not settle while the element has no data, and
    // nothing about answering the door should queue behind a video element.
    if (action === "answer") {
      enableSound().then((ok) => {
        if (!ok) showAnswer("El navegador ha bloqueado el audio. Toca el vídeo para oír.");
      });
    }
    act(action, button);
  });
});

// enableSound is the unmuting half of the speaker button, on its own because
// answering needs it too. It must be called from a click handler: that is where
// the browser allows audio to start. If it is refused, the element goes back to
// muted, so the speaker button still offers the thing that did not happen.
async function enableSound() {
  video.muted = false;
  soundBtn.setAttribute("aria-pressed", "true");
  try {
    await video.play();
    return true;
  } catch {
    video.muted = true;
    soundBtn.setAttribute("aria-pressed", "false");
    return false;
  }
}

soundBtn.addEventListener("click", async () => {
  if (!video.muted) {
    video.muted = true;
    soundBtn.setAttribute("aria-pressed", "false");
    return;
  }
  if (await enableSound()) showNote("");
  else showNote("El navegador bloqueó el audio. Toca el vídeo y vuelve a intentarlo.");
});

fullBtn.addEventListener("click", async () => {
  try {
    if (document.fullscreenElement) await document.exitFullscreen();
    else await player.requestFullscreen();
  } catch (err) {
    console.error(err);
  }
});

video.addEventListener("click", () => {
  if (video.paused) video.play().catch(() => {});
});

// The progressive stream has no connection state of its own, so the element
// reporting an image is the equivalent of WebRTC reaching "connected".
video.addEventListener("playing", () => {
  if (transport !== "mp4" || paused) return;
  retry = 0;
  setStatus("En vivo", "live");
  showNote(tcpNote);
});

// If go2rtc closes it or the request fails, the element reports it here.
for (const event of ["error", "ended"]) {
  video.addEventListener(event, () => {
    if (transport === "mp4" && !paused) scheduleRetry();
  });
}

resumeBtn.addEventListener("click", () => {
  // Back on the LAN WebRTC may work again, so a manual resume tries it first.
  webrtcBroken = false;
  writeFlag("webrtcBroken", false);
  connect();
});

$("reconnect").addEventListener("click", () => {
  retry = 0;
  webrtcBroken = false;
  writeFlag("webrtcBroken", false);
  connect();
});

document.addEventListener("pointerdown", () => ensureAudio(), { once: true });

document.addEventListener("keydown", (event) => {
  if (event.ctrlKey || event.altKey || event.metaKey) return;
  const target = event.target;
  if (target instanceof HTMLElement && (target.isContentEditable || ["INPUT", "TEXTAREA", "SELECT"].includes(target.tagName))) return;
  const map = { a: "answer", h: "hangup", r: "reject", o: "open" };
  const action = map[event.key.toLowerCase()];
  if (!action) return;
  if (action === "open") {
    armOpen();
    return;
  }
  const button = document.querySelector(`[data-action="${action}"]`);
  // The shortcut has to respect the same rule as the tap: a key must not do
  // what the button it mirrors refuses to do.
  if (button && !button.disabled) act(action, button);
});

document.addEventListener("visibilitychange", () => {
  if (!document.hidden && !paused && (!pc || pc.connectionState !== "connected")) connect();
});

if ("serviceWorker" in navigator) {
  navigator.serviceWorker.register("/sw.js").catch(() => {});
}

connect();
refreshState();
setInterval(refreshState, 2000);
