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

const calm = matchMedia("(prefers-reduced-motion: reduce)");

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
  if (e.detail === "opened" && tracksFor === clip) { skipAhead(clip); showMoment(clip); }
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
  follow();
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
  g.font = `600 11px ${getComputedStyle(document.body).fontFamily}`;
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

// ---- timeline: the camera's clips by time, newest on top ----

// The line stays where it is and the clips slide under it. While a clip plays they follow it;
// when someone scrolls, the clip that ends up under the line plays.
const timeline = document.getElementById("timeline"), roll = document.getElementById("timeline-scroll");
const moments = document.getElementById("moments"), timeNow = document.getElementById("timeline-clock");
const LINE = 0.4; // how far down the line is, as in input.css
let byHand = false, touching = false, rolled = 0, settle = 0, loading = false, coming = "";
const rows = () => [...moments.children];
const rowOf = (clip) => document.getElementById(`moment-${clip}`);
const lineAt = () => roll.scrollTop + roll.clientHeight * LINE;
const lengthOf = (row) => Math.max(Number(row.dataset.length), 1000);
// A row's picture, top (its end) to bottom (its beginning), measured in the list.
function span(row) {
  const b = row.firstElementChild;
  const top = moments.offsetTop + row.offsetTop + b.offsetTop;
  return [top, top + b.offsetHeight];
}

// Leave room between clips for the time between them, and say when it was long or another day.
function space() {
  let above = null;
  for (const row of rows()) {
    const quiet = above ? Math.max(0, above.dataset.at - row.dataset.at - lengthOf(row)) / 60_000 : 0;
    const newday = above && above.dataset.day !== row.dataset.day, hours = Math.floor(quiet / 60);
    const note = newday ? row.dataset.day : hours ? (hours === 1 ? "1 hour quiet" : `${hours} hours quiet`) : "";
    const gap = above ? Math.max(note ? 44 : 8, Math.min(96, 8 + 5 * Math.sqrt(quiet))) : 0;
    row.style.paddingTop = `${gap}px`;
    row.style.setProperty("--gap", `${gap}px`);
    if (note) row.dataset.note = note; else delete row.dataset.note;
    row.toggleAttribute("data-newday", Boolean(newday));
    above = row;
  }
}

async function getMoments(clip, side) {
  const q = new URLSearchParams({ datastar: JSON.stringify({ seen: timeline.dataset.seen || "" }) });
  if (side) q.set("side", side);
  const r = await fetch(`/clips/${clip}/timeline?${q}`);
  if (!r.ok) throw new Error(r.statusText);
  const box = document.createElement("template");
  box.innerHTML = await r.text();
  return box.content.querySelector("ol");
}

// The clip that was just opened: mark it, and fetch the clips around it if they aren't here.
async function showMoment(clip) {
  coming = "";
  if (!rowOf(clip)) {
    try {
      const list = await getMoments(clip);
      if (document.getElementById("player-video")?.dataset.clip !== clip) return;
      moments.replaceChildren(...list.children);
      for (const side of ["newer", "older"]) timeline.toggleAttribute(`data-${side}`, side in list.dataset);
    } catch { return; } // the player works without it
    timeline.hidden = false;
    space();
    const row = rowOf(clip);
    if (row) roll.scrollTop = rolled = span(row)[1] - roll.clientHeight * LINE;
  }
  for (const row of rows()) {
    if (row.dataset.clip === clip) row.setAttribute("aria-current", "true"); else row.removeAttribute("aria-current");
  }
}

// Fetch more before either end is reached.
async function extendMoments() {
  const all = rows(), v = lineAt();
  if (loading || !all.length) return;
  const side = v < span(all[0])[0] + 800 && "newer" in timeline.dataset ? "newer"
    : v > span(all.at(-1))[1] - 800 && "older" in timeline.dataset ? "older" : "";
  if (!side) return;
  loading = true;
  const end = side === "newer" ? all[0] : all.at(-1);
  try {
    const list = await getMoments(end.dataset.clip, side);
    if (!end.isConnected) return; // another camera's clips by now
    const before = span(end)[0];
    if (side === "newer") moments.prepend(...list.children); else moments.append(...list.children);
    timeline.toggleAttribute(`data-${side}`, side in list.dataset);
    space();
    const moved = span(end)[0] - before; // what was in view stays in view
    if (moved) { roll.scrollTop += moved; rolled += moved; }
  } catch {
    timeline.removeAttribute(`data-${side}`); // don't keep asking
  } finally {
    loading = false;
  }
}

function pickMoment(clip) {
  if (clip === coming) return;
  coming = clip;
  timeline.dispatchEvent(new CustomEvent("pick", { detail: clip }));
}

// The clip under the line, or the closest one, and how far into it the line is (0 to 1).
function underLine() {
  const y = lineAt();
  let best = null, off = Infinity;
  for (const row of rows()) {
    const [top, bottom] = span(row), d = Math.max(top - y, y - bottom, 0);
    if (d < off) { off = d; best = [row, Math.min(1, Math.max(0, (bottom - y) / (bottom - top)))]; }
  }
  return best;
}

const clockText = (ms) => new Date(ms).toLocaleTimeString("en-US", { timeZone: "UTC", hour: "numeric", minute: "2-digit", second: "2-digit" });

function settled() {
  if (touching) return;
  byHand = false;
  rolled = roll.scrollTop;
  const u = underLine(), v = document.getElementById("player-video");
  if (u && v && u[0].dataset.clip !== v.dataset.clip) pickMoment(u[0].dataset.clip);
}
function hand() {
  byHand = true;
  clearTimeout(settle);
  settle = setTimeout(settled, 250);
}
for (const kind of ["wheel", "touchmove"]) roll.addEventListener(kind, hand, { passive: true });
roll.addEventListener("touchstart", () => { touching = true; hand(); }, { passive: true });
for (const kind of ["touchend", "touchcancel"]) roll.addEventListener(kind, () => { touching = false; hand(); });
roll.addEventListener("keydown", (e) => {
  if (["ArrowUp", "ArrowDown", "PageUp", "PageDown", "Home", "End"].includes(e.key)) hand();
});
roll.addEventListener("scroll", () => {
  if (!byHand) return;
  hand();
  extendMoments();
  const u = underLine(), v = document.getElementById("player-video");
  if (!u) return;
  timeNow.textContent = clockText(Number(u[0].dataset.at) + u[1] * u[0].dataset.length);
  if (v && u[0].dataset.clip === v.dataset.clip && v.duration > 0 && !v.seeking) v.currentTime = u[1] * v.duration;
});
moments.addEventListener("click", (e) => {
  const row = e.target.closest("li");
  if (!row) return;
  clearTimeout(settle);
  byHand = touching = false;
  rolled = roll.scrollTop;
  if (row.dataset.clip === document.getElementById("player-video")?.dataset.clip) document.getElementById("player-video").play().catch(() => {});
  else pickMoment(row.dataset.clip);
});

// Called for every picture: keep the playing moment under the line.
function follow() {
  const v = document.getElementById("player-video");
  if (!v || byHand || coming || timeline.hidden) return;
  const row = rowOf(v.dataset.clip);
  if (!row) return;
  const part = v.duration > 0 ? v.currentTime / v.duration : 0, [top, bottom] = span(row);
  const to = Math.max(0, bottom - (bottom - top) * part - roll.clientHeight * LINE);
  rolled += calm.matches || Math.abs(to - rolled) < 0.5 ? to - rolled : (to - rolled) * 0.14;
  if (Math.abs(roll.scrollTop - rolled) >= 0.5) roll.scrollTop = rolled;
  const text = clockText(Number(row.dataset.at) + v.currentTime * 1000);
  if (timeNow.textContent !== text) timeNow.textContent = text;
}

// A clip that plays is no longer new. Clips that get deleted leave the list by themselves.
document.addEventListener("playing", (e) => {
  if (e.target.id === "player-video") rowOf(e.target.dataset.clip)?.querySelector(".moment-new")?.remove();
}, true);
new MutationObserver(space).observe(moments, { childList: true });
// Start afresh each time the player opens, with the clips of that moment.
new MutationObserver(() => {
  if (open()) return;
  moments.replaceChildren();
  timeline.hidden = true;
  coming = "";
}).observe(document.getElementById("player"), { attributes: true, attributeFilter: ["style"] });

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

// ---- the clips: layouts, movement and selecting ----

const clips = document.getElementById("clips");
const cards = () => [...clips.querySelectorAll(".clip-card")];
const inView = (el) => { const r = el.getBoundingClientRect(); return r.width > 0 && r.bottom > 0 && r.top < innerHeight; };

// Remember where the cards are, so that they glide when others come or go.
let places = new WeakMap();
function note() {
  places = new WeakMap();
  for (const c of cards()) if (c.offsetParent) places.set(c, [c.offsetLeft, c.offsetTop - c.parentElement.offsetTop]);
}
function glide() {
  const from = places;
  note();
  if (calm.matches) return;
  for (const c of cards()) {
    const a = from.get(c), b = places.get(c);
    if (!a || !b || (a[0] === b[0] && a[1] === b[1]) || !inView(c)) continue;
    c.animate([{ transform: `translate(${a[0] - b[0]}px, ${a[1] - b[1]}px)` }, { transform: "none" }],
      { duration: 500, easing: "cubic-bezier(.22, .8, .2, 1)" });
  }
}
let resized = 0;
new ResizeObserver(() => { cancelAnimationFrame(resized); resized = requestAnimationFrame(note); }).observe(clips);

// Each card in view moves from its old place and size to the new one.
function setLayout(name) {
  if (clips.dataset.layout === name) return;
  document.cookie = `layout=${name}; path=/; max-age=31536000; SameSite=Lax`;
  const change = () => {
    clips.dataset.layout = name;
    for (const b of document.querySelectorAll("[data-set-layout]")) b.setAttribute("aria-pressed", String(b.dataset.setLayout === name));
    note();
  };
  if (!document.startViewTransition || calm.matches) return change();
  const named = new Set();
  const mark = () => {
    for (const c of cards()) if (named.size < 60 && inView(c)) { c.style.viewTransitionName = c.id; named.add(c); }
  };
  mark();
  const t = document.startViewTransition(() => { change(); mark(); });
  t.ready.catch(() => {}); // another change came first
  t.finished.finally(() => { for (const c of named) c.style.viewTransitionName = ""; });
}

function toast(text) {
  const el = document.createElement("div");
  el.className = "toast";
  el.setAttribute("role", "status");
  el.textContent = text;
  document.getElementById("toasts").append(el);
  setTimeout(() => el.remove(), 5000);
}

// Selecting. The numbers of the selected clips are kept here, as the server may redraw a card any time.
const bar = document.getElementById("select-bar"), selected = new Set();
const el = (id) => document.getElementById(id), num = (card) => Number(card.id.slice(5));
const selecting = () => document.body.classList.contains("selecting");
let lastPicked = null;
const many = (n) => (n === 1 ? "1 clip" : `${n} clips`);
const choosable = () => cards().filter((c) => c.offsetParent && !("kept" in c.dataset)); // of the camera that shows

function sync() {
  if (!bar) return;
  const here = new Map(cards().map((c) => [num(c), c]));
  for (const n of selected) if (!here.has(n) || "kept" in here.get(n).dataset || !here.get(n).offsetParent) selected.delete(n);
  for (const [n, c] of here) {
    const on = selected.has(n), b = c.querySelector(".clip-open");
    if (c.classList.contains("picked") !== on) c.classList.toggle("picked", on);
    if (selecting()) b.setAttribute("aria-pressed", String(on)); else b.removeAttribute("aria-pressed");
  }
  const free = choosable().length, n = selected.size;
  el("select-count").textContent = n ? many(n) : "Select clips";
  el("select-delete").disabled = !n;
  el("select-all").disabled = !free;
  el("select-all").textContent = n && n === free ? "Select none" : "Select all";
  if (!n) sure(false);
}
function sure(on) {
  el("select-ask").hidden = on;
  el("select-sure").hidden = !on;
}
function select(on) {
  document.body.classList.toggle("selecting", on);
  bar.inert = !on;
  const b = el("btn-select");
  b.setAttribute("aria-pressed", String(on));
  b.textContent = on ? "Done" : "Select";
  selected.clear();
  lastPicked = null;
  sure(false);
  sync();
}
async function deletePicked() {
  const ids = [...selected], yes = el("select-yes");
  yes.disabled = true;
  try {
    const r = await fetch("/clips/delete", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ ids }) });
    if (r.status === 401) { location.href = "/login"; return; }
    const out = await r.json().catch(() => ({}));
    if (!r.ok) throw new Error(out.error || "ClipVault refused.");
    if (out.failed) toast(`${many(out.deleted)} deleted, ${out.failed} not: ${out.error}`);
    else toast(`${many(out.deleted)} deleted`);
    select(false); // the live stream takes the cards away
  } catch (e) {
    toast(`Not deleted: ${e.message}`);
    sure(false);
  } finally {
    yes.disabled = false;
  }
}

if (bar) {
  el("btn-select").addEventListener("click", () => select(!selecting()));
  el("select-done").addEventListener("click", () => { select(false); el("btn-select").focus({ preventScroll: true }); });
  el("select-all").addEventListener("click", () => {
    const all = choosable(), none = selected.size === all.length;
    selected.clear();
    if (!none) for (const c of all) selected.add(num(c));
    sync();
  });
  el("select-delete").addEventListener("click", () => { sure(true); el("select-no").focus(); });
  el("select-no").addEventListener("click", () => sure(false));
  el("select-yes").addEventListener("click", deletePicked);
  // While selecting, a click on a card picks it instead of playing it. Shift picks all up to it.
  document.addEventListener("click", (e) => {
    const card = selecting() && e.target.closest?.(".clip-card");
    if (!card) return;
    e.preventDefault();
    e.stopImmediatePropagation();
    if ("kept" in card.dataset) return toast("This clip is kept. Unmark it first to delete it.");
    const list = choosable(), on = !selected.has(num(card)), a = list.findIndex((c) => num(c) === lastPicked), b = list.indexOf(card);
    const range = e.shiftKey && a >= 0 ? list.slice(Math.min(a, b), Math.max(a, b) + 1) : [card];
    for (const c of range) if (on) selected.add(num(c)); else selected.delete(num(c));
    lastPicked = num(card);
    sure(false);
    sync();
  }, true);
  window.addEventListener("keydown", (e) => { if (e.key === "Escape" && selecting() && !open()) select(false); });
}
document.addEventListener("click", (e) => {
  const b = e.target.closest?.("[data-set-layout]");
  if (b) setLayout(b.dataset.setLayout);
});

// Clips come, go and are redrawn by the live stream, and choosing a camera hides the others.
new MutationObserver((list) => {
  if (list.some((m) => m.type === "childList")) glide();
  sync();
}).observe(clips, { subtree: true, childList: true, attributes: true, attributeFilter: ["class", "style", "data-kept"] });
note();
sync();
requestAnimationFrame(() => document.body.classList.add("ready")); // from now on cameras fade in when chosen
