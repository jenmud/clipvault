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

const colours = { person: "#34d399", vehicle: "#60a5fa", animal: "#fbbf24" };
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

// Media events don't bubble, but they can be caught on the way down.
document.addEventListener("loadstart", async (e) => {
  if (e.target.id !== "player-video") return;
  const clip = (tracksFor = e.target.dataset.clip);
  tracks = [];
  markButton();
  try {
    const r = await fetch(`/clips/${clip}/tracks`);
    if (r.ok && tracksFor === clip) tracks = await r.json();
  } catch {}
}, true);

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
  g.lineWidth = 2;
  for (const t of tracks) {
    const b = where(t.points, v.currentTime);
    if (!b) continue;
    const x = ox + b[0] * w, y = oy + b[1] * h;
    g.strokeStyle = g.fillStyle = colours[t.kind] || "#fff";
    g.beginPath(); g.roundRect(x, y, b[2] * w, b[3] * h, 6); g.stroke();
    const tw = g.measureText(t.label).width + 10, ty = Math.max(y - 18, 0);
    g.beginPath(); g.roundRect(x, ty, tw, 16, 4); g.fill();
    g.fillStyle = "#08090b"; g.fillText(t.label, x + 5, ty + 12);
  }
}
requestAnimationFrame(draw);
