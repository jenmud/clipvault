// Small progressive enhancements that don't need a server round-trip.

// Keep "3m ago" labels fresh.
function ago(iso) {
  const s = (Date.now() - new Date(iso).getTime()) / 1000;
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}
setInterval(() => {
  document.querySelectorAll("time[data-rel]").forEach((el) => {
    el.textContent = ago(el.getAttribute("datetime"));
  });
}, 30_000);

// Player keyboard shortcuts: Esc closes, ←/→ step through the camera's clips.
const open = () => document.getElementById("player")?.style.display !== "none";
window.addEventListener("keydown", (e) => {
  if (!open() || e.metaKey || e.ctrlKey || e.altKey) return;
  const click = (id) => {
    const b = document.getElementById(id);
    if (b && !b.disabled) { e.preventDefault(); b.click(); }
  };
  if (e.key === "Escape") click("btn-close");
  else if (e.key === "ArrowLeft" && e.shiftKey) click("btn-older");
  else if (e.key === "ArrowRight" && e.shiftKey) click("btn-newer");
  else if (e.key === "[") click("btn-older");
  else if (e.key === "]") click("btn-newer");
  else if (e.key === "b") click("btn-boxes");
  else if (e.key === "k") click("btn-keep");
});

// ---- boxes around people and things, drawn over the playing clip ----

const colours = { person: "#34d399", vehicle: "#60a5fa", animal: "#fbbf24", motion: "#e879f9" };
let tracks = [], tracksFor = "", showBoxes = true;
try { showBoxes = localStorage.getItem("boxes") !== "off"; } catch {}

function markButton() {
  document.getElementById("btn-boxes")?.setAttribute("aria-pressed", String(showBoxes));
}
document.addEventListener("click", (e) => {
  if (!e.target.closest?.("#btn-boxes")) return;
  showBoxes = !showBoxes;
  try { localStorage.setItem("boxes", showBoxes ? "on" : "off"); } catch {}
  markButton();
});

// The server says when: each time a clip is opened, and when the search of the open one is done.
document.addEventListener("boxes", async (e) => {
  const clip = document.getElementById("player-video")?.dataset.clip;
  if (!clip) return;
  if (clip !== tracksFor) tracks = [];
  tracksFor = clip;
  markButton();
  try {
    const r = await fetch(`/clips/${clip}/tracks`);
    if (r.ok && tracksFor === clip) tracks = await r.json();
  } catch {}
  if (e.detail === "opened" && tracksFor === clip) skipAhead(clip);
});

// Start a clip just before the first thing worth seeing. A car may only be parking.
function skipAhead(clip) {
  const v = document.getElementById("player-video");
  // Phones may refuse to start with sound. Start without it; the volume button brings it back.
  v?.play().catch((e) => { if (e.name === "NotAllowedError") { v.muted = true; v.play().catch(() => {}); } });
  const some = tracks.filter((t) => t.kind !== "vehicle"), list = some.length ? some : tracks;
  if (!v || v.dataset.clip !== clip || !list.length || v.currentTime > 2) return;
  const picked = parseFloat(v.dataset.from); // from the picture it was picked by
  const first = (picked >= 0 ? picked : Math.min(...list.map((t) => t.points[0][0]))) - 1.5;
  if (first > 2) v.currentTime = first;
}

// Where a track is at time t, moving smoothly between sightings.
function where(points, t) {
  let lo = 0, hi = points.length - 1;
  if (t < points[0][0] - 0.15 || t > points[hi][0] + 0.3) return null;
  while (lo < hi) {
    const mid = (lo + hi + 1) >> 1;
    if (points[mid][0] <= t) lo = mid; else hi = mid - 1;
  }
  const a = points[lo], b = points[lo + 1];
  if (!b || t <= a[0]) return a.slice(1);
  if (b[0] - a[0] > 1) return t - a[0] < 0.3 ? a.slice(1) : null; // out of sight in between
  const k = (t - a[0]) / (b[0] - a[0]);
  return [1, 2, 3, 4].map((i) => a[i] + (b[i] - a[i]) * k);
}

function draw() {
  requestAnimationFrame(draw);
  const v = document.getElementById("player-video"), c = document.getElementById("player-boxes");
  if (!v || !c || !open()) return;
  const W = v.clientWidth, H = v.clientHeight, dpr = window.devicePixelRatio || 1;
  if (c.width !== Math.round(W * dpr) || c.height !== Math.round(H * dpr)) {
    c.width = Math.round(W * dpr); c.height = Math.round(H * dpr);
  }
  const g = c.getContext("2d");
  g.setTransform(dpr, 0, 0, dpr, 0, 0);
  g.clearRect(0, 0, W, H);
  if (!showBoxes || !v.videoWidth || v.dataset.clip !== tracksFor) return;
  const s = Math.min(W / v.videoWidth, H / v.videoHeight);
  const w = v.videoWidth * s, h = v.videoHeight * s, ox = (W - w) / 2, oy = (H - h) / 2;
  g.font = "600 11px Inter, system-ui, sans-serif";
  const seen = tracks.map((t) => [t, where(t.points, v.currentTime)]).filter(([, b]) => b);
  // Darken the rest of the picture, so the eye goes straight to what moves.
  const lit = seen.filter(([t]) => t.kind !== "vehicle");
  if (lit.length) {
    g.fillStyle = "rgba(0, 0, 0, 0.5)";
    g.fillRect(ox, oy, w, h);
    for (const [, b] of lit) g.clearRect(ox + b[0] * w, oy + b[1] * h, b[2] * w, b[3] * h);
  }
  for (const [t, b] of seen) {
    const x = ox + b[0] * w, y = oy + b[1] * h;
    g.beginPath(); g.roundRect(x, y, b[2] * w, b[3] * h, 6);
    g.lineWidth = 7; g.strokeStyle = "rgba(0, 0, 0, 0.6)"; g.stroke(); // stands out on any background
    g.lineWidth = 4; g.strokeStyle = g.fillStyle = colours[t.kind] || "#fff"; g.stroke();
    const tw = g.measureText(t.label).width + 10, ty = Math.max(y - 18, 0);
    g.beginPath(); g.roundRect(x, ty, tw, 16, 4); g.fill();
    g.fillStyle = "#08090b"; g.fillText(t.label, x + 5, ty + 12);
  }
}
requestAnimationFrame(draw);

// ---- phones ----

// The back button or gesture closes an open clip or live view instead of leaving the page.
if (matchMedia("(pointer: coarse)").matches) {
  const player = document.getElementById("player"), liveView = document.getElementById("live");
  const busy = () => open() || liveView.open;
  let marked = false;
  const follow = () => {
    if (busy() && !marked) { marked = true; history.pushState({ clipvault: "open" }, ""); }
    else if (!busy() && marked) { marked = false; history.back(); }
  };
  new MutationObserver(follow).observe(player, { attributes: true, attributeFilter: ["style"] });
  new MutationObserver(follow).observe(liveView, { attributes: true, attributeFilter: ["open"] });
  addEventListener("popstate", () => {
    if (!marked) return;
    marked = false;
    if (liveView.open) liveView.close();
    if (open()) document.getElementById("btn-close")?.click();
  });
  // A page loaded again with a clip open starts without it.
  if (history.state?.clipvault) history.back();
}

// ---- live view: the browser talks to the camera through Google; the server only sets up the call ----

const live = document.getElementById("live"), picture = document.getElementById("live-video");
const EXTEND = 4 * 60_000; // Google ends a session after five minutes
const NO_PICTURE = 25_000; // battery cameras take a while to wake up
let call = null;

async function ask(camera, step, body, keepalive = false) {
  const r = await fetch(`/live/${encodeURIComponent(camera)}/${step}`, {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), keepalive,
  });
  if (r.status === 401) { location.href = "/login"; throw new Error("Signed out."); }
  const out = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(out.error || "ClipVault didn't answer.");
  return out;
}

// Covers the picture with a message, or uncovers it when there is none.
function say(text, again = false) {
  document.getElementById("live-text").textContent = text;
  document.getElementById("live-again").hidden = !again;
  document.getElementById("live-cover").hidden = !text;
}

function hangUp() {
  const c = call;
  call = null;
  if (!c) return;
  clearInterval(c.extend);
  clearTimeout(c.wait);
  c.pc.close();
  picture.srcObject = null;
  if (c.session) ask(c.camera, "stop", { session: c.session }, true).catch(() => {});
}

function gathered(pc) {
  return new Promise((done) => {
    const check = () => { if (pc.iceGatheringState === "complete") done(); };
    pc.addEventListener("icegatheringstatechange", check);
    setTimeout(done, 3000); // offer the addresses found so far
    check();
  });
}

async function watch(camera) {
  hangUp();
  const pc = new RTCPeerConnection(), me = (call = { camera, pc });
  const end = (why) => { if (call === me) { hangUp(); say(why, true); } };
  say("Connecting to the camera…");
  me.wait = setTimeout(() => end("No picture arrived from the camera."), NO_PICTURE);
  try {
    // Google requires exactly this order: audio, video, data channel.
    pc.addTransceiver("audio", { direction: "recvonly" });
    pc.addTransceiver("video", { direction: "recvonly" });
    pc.createDataChannel("data");
    const media = new MediaStream();
    pc.ontrack = (e) => media.addTrack(e.track);
    pc.onconnectionstatechange = () => { if (pc.connectionState === "failed") end("The live view ended."); };
    picture.srcObject = media;
    await pc.setLocalDescription();
    await gathered(pc);
    if (call !== me) return;
    const r = await ask(camera, "start", { offer: pc.localDescription.sdp });
    me.session = r.session;
    if (call !== me) { // closed while Google was answering
      ask(camera, "stop", { session: r.session }, true).catch(() => {});
      return;
    }
    await pc.setRemoteDescription({ type: "answer", sdp: r.answer });
    me.extend = setInterval(async () => {
      if (document.hidden) return; // nobody is looking: let it run out
      try { me.session = (await ask(camera, "extend", { session: me.session })).session; } catch {} // it ends by itself
    }, EXTEND);
  } catch (e) {
    end(e.message);
  }
}

picture.addEventListener("playing", () => {
  if (!call) return;
  clearTimeout(call.wait);
  say("");
});
document.addEventListener("click", (e) => {
  const b = e.target.closest?.("[data-live]");
  if (!b) return;
  live.dataset.camera = b.dataset.live;
  document.getElementById("live-name").textContent = b.dataset.name;
  live.showModal();
  watch(b.dataset.live);
});
document.getElementById("live-again").addEventListener("click", () => watch(live.dataset.camera));
document.getElementById("live-close").addEventListener("click", () => live.close());
live.addEventListener("click", (e) => { if (e.target === live) live.close(); }); // beside the picture
live.addEventListener("close", hangUp);
window.addEventListener("pagehide", hangUp);

// Picking a picture loads the page again: bring the picked one back into view.
{
  const on = document.querySelector(".sighting-on"), row = on?.parentElement;
  if (row) {
    const a = on.getBoundingClientRect(), b = row.getBoundingClientRect();
    row.scrollBy(a.left + a.width / 2 - b.left - b.width / 2, a.top + a.height / 2 - b.top - b.height / 2);
  }
}
