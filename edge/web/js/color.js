const $ = (s, r = document) => r.querySelector(s);

const ICON_COLOR = '<svg class="i" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M12 3a9 9 0 0 1 0 18Z" fill="currentColor" stroke="none"/></svg>';

const SLIDERS = [
  { key: "brightness", label: "Exposure", min: -1, max: 1, step: 0.01, def: 0 },
  { key: "contrast", label: "Contrast", min: 0, max: 3, step: 0.01, def: 1 },
  { key: "saturation", label: "Saturation", min: 0, max: 3, step: 0.01, def: 1 },
  { key: "gamma", label: "Gamma", min: 0.1, max: 10, step: 0.01, def: 1 },
  { key: "temperature", label: "Temp", min: -1, max: 1, step: 0.01, def: 0 },
  { key: "tint", label: "Tint", min: -1, max: 1, step: 0.01, def: 0 },
];
const RGB_ROWS = [["lift", "Lift"], ["gamma", "Gamma"], ["gain", "Gain"]];
const RGB_COLS = [["r", "R"], ["g", "G"], ["b", "B"]];

let cgId = null;
let cgColor = null;
let cgLuts = [];
let cgTimer = null;
let cgPreviewTimer = null;
let cgPreviewURL = null;
let cgPending = {};
let cgStatus = null;

function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}

async function japi(path, opts = {}) {
  const init = { method: opts.method || "GET", headers: { Accept: "application/json" } };
  if (opts.body !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(opts.body);
  }
  const res = await fetch(path, init);
  let data = null;
  try { data = await res.json(); } catch {}
  if (!res.ok) throw new Error((data && data.error) || ("HTTP " + res.status));
  return data;
}

function cgError(msg) {
  $("#cg-err").classList.toggle("hidden", !msg);
  $("#cg-err-text").textContent = msg || "";
}

function fmtVal(v) {
  const n = Number(v) || 0;
  return (n > 0 ? "+" : "") + n.toFixed(2);
}

function buildSliders() {
  $("#cg-sliders").innerHTML = SLIDERS.map(s =>
    '<div class="cg-slider">' +
      '<label class="cg-lbl" for="cg-' + s.key + '">' + s.label + '</label>' +
      '<input type="range" id="cg-' + s.key + '" data-cg-key="' + s.key + '" min="' + s.min + '" max="' + s.max + '" step="' + s.step + '">' +
      '<output class="mono num" id="cg-out-' + s.key + '"></output>' +
    '</div>').join("");
  $("#cg-rgb").innerHTML =
    '<thead><tr><th></th>' + RGB_COLS.map(c => '<th>' + c[1] + '</th>').join("") + '</tr></thead><tbody>' +
    RGB_ROWS.map(([rk, rl]) => '<tr><th>' + rl + '</th>' + RGB_COLS.map(([ck]) => {
      const key = rk + "_" + ck;
      return '<td><input type="range" data-cg-key="' + key + '" min="-1" max="1" step="0.01" aria-label="' + rl + ' ' + ck.toUpperCase() + '"><output class="mono num" id="cg-out-' + key + '"></output></td>';
    }).join("") + '</tr>').join("") + '</tbody>';
}

function fillForm(c) {
  cgColor = c;
  $("#cg-enabled").checked = !!c.enabled;
  $("#cg-bypass").checked = !!c.bypass;
  $("#cg-bitrate").value = c.bitrate_kbps || 12000;
  $("#cg-encoder").value = c.encoder || "auto";
  for (const s of SLIDERS) {
    const el = $("#cg-" + s.key);
    el.value = c[s.key] ?? s.def;
    $("#cg-out-" + s.key).textContent = fmtVal(el.value);
  }
  for (const [rk] of RGB_ROWS) for (const [ck] of RGB_COLS) {
    const key = rk + "_" + ck;
    const el = $('[data-cg-key="' + key + '"]');
    el.value = c[key] ?? 0;
    $("#cg-out-" + key).textContent = fmtVal(el.value);
  }
  renderLutSelect(c.lut || "");
}

function renderLutSelect(selected) {
  const sel = $("#cg-lut");
  sel.innerHTML = '<option value="">None</option>' + cgLuts.map(l => '<option value="' + esc(l.name) + '">' + esc(l.name) + '</option>').join("");
  sel.value = selected || "";
  if (sel.value !== (selected || "")) sel.value = "";
  $("#cg-lut-delete").disabled = !sel.value;
}

function renderState() {
  const st = cgStatus || {};
  const pill = $("#cg-state");
  let label = "Off", tone = "";
  if (cgColor && cgColor.enabled) {
    if (st.last_error) { label = "Error"; tone = " crit"; }
    else if (cgColor.bypass) { label = "Bypass"; tone = " warn"; }
    else if (st.active) { label = "Grading"; tone = " good"; }
    else { label = "Starting"; }
  }
  pill.className = "pill" + tone;
  pill.textContent = label;
  const parts = [];
  if (st.encoder_active) parts.push("Encoder " + st.encoder_active);
  else if (cgColor) parts.push("Encoder " + (cgColor.encoder || "auto"));
  if (st.live_mode) parts.push(st.live_mode === "zmq" ? "Live zmq" : "Live restart");
  if (st.note) parts.push(st.note);
  $("#cg-readout").textContent = parts.join("  ·  ");
  cgError(st.last_error || "");
}

async function loadLuts() {
  const res = await japi("/api/luts");
  cgLuts = res.luts || [];
}

async function refreshColorStatus() {
  if (!cgId) return;
  try {
    const st = await japi("/api/status");
    const ch = (st.channels || []).find(c => c.id === cgId);
    cgStatus = ch && ch.color ? ch.color : null;
    renderState();
  } catch {}
}

async function refreshPreview() {
  if (!cgId) return;
  try {
    const res = await fetch("/api/channels/" + encodeURIComponent(cgId) + "/preview.jpg?t=" + Date.now(), { cache: "no-store" });
    if (res.status === 200) {
      const blob = await res.blob();
      if (cgPreviewURL) URL.revokeObjectURL(cgPreviewURL);
      cgPreviewURL = URL.createObjectURL(blob);
      const img = $("#cg-preview");
      img.src = cgPreviewURL;
      img.style.display = "block";
      $("#cg-preview-empty").classList.add("hidden");
      return;
    }
  } catch {}
  $("#cg-preview").style.display = "none";
  $("#cg-preview-empty").classList.remove("hidden");
}

async function openColor(id) {
  cgId = id;
  cgPending = {};
  $("#cg-channel").textContent = id;
  $("#cg-backdrop").classList.remove("hidden");
  cgError("");
  try {
    await loadLuts();
    const res = await japi("/api/channels/" + encodeURIComponent(id) + "/color");
    fillForm(res.color);
    cgStatus = res.status;
    renderState();
  } catch (err) {
    cgError(err.message);
  }
  await refreshPreview();
  clearInterval(cgPreviewTimer);
  cgPreviewTimer = setInterval(() => { refreshPreview(); refreshColorStatus(); }, 1000);
}

function closeColor() {
  cgId = null;
  clearInterval(cgPreviewTimer);
  clearTimeout(cgTimer);
  $("#cg-backdrop").classList.add("hidden");
}

function queueSave(patch) {
  Object.assign(cgPending, patch);
  clearTimeout(cgTimer);
  cgTimer = setTimeout(flushSave, 160);
}

async function flushSave() {
  if (!cgId) return;
  const patch = cgPending;
  cgPending = {};
  if (!Object.keys(patch).length) return;
  const id = cgId;
  try {
    const res = await japi("/api/channels/" + encodeURIComponent(id) + "/color", { method: "PUT", body: patch });
    if (cgId === id) {
      cgColor = res.color;
      cgStatus = res.status;
      renderState();
    }
  } catch (err) {
    cgError(err.message);
  }
}

buildSliders();

document.addEventListener("click", e => {
  const b = e.target.closest("[data-color]");
  if (b) openColor(b.getAttribute("data-color"));
});

$("#cg-close").addEventListener("click", closeColor);
$("#cg-done").addEventListener("click", closeColor);
$("#cg-backdrop").addEventListener("click", e => { if (e.target === $("#cg-backdrop")) closeColor(); });
document.addEventListener("keydown", e => { if (e.key === "Escape" && cgId) closeColor(); });

$("#cg-enabled").addEventListener("change", e => queueSave({ enabled: e.target.checked }));
$("#cg-bypass").addEventListener("change", e => queueSave({ bypass: e.target.checked }));
$("#cg-encoder").addEventListener("change", e => queueSave({ encoder: e.target.value }));
$("#cg-bitrate").addEventListener("change", e => {
  const v = Math.round(Number(e.target.value) || 12000);
  queueSave({ bitrate_kbps: v });
});
$("#cg-lut").addEventListener("change", e => {
  $("#cg-lut-delete").disabled = !e.target.value;
  queueSave({ lut: e.target.value });
});

$(".cg-body").addEventListener("input", e => {
  const key = e.target.getAttribute && e.target.getAttribute("data-cg-key");
  if (!key) return;
  const v = Number(e.target.value);
  const out = $("#cg-out-" + key);
  if (out) out.textContent = fmtVal(v);
  queueSave({ [key]: v });
});

$("#cg-reset").addEventListener("click", () => {
  const patch = { bypass: false, brightness: 0, contrast: 1, saturation: 1, gamma: 1, temperature: 0, tint: 0 };
  for (const [rk] of RGB_ROWS) for (const [ck] of RGB_COLS) patch[rk + "_" + ck] = 0;
  fillForm({ ...(cgColor || {}), ...patch });
  queueSave(patch);
});

$("#cg-lut-file").addEventListener("change", async e => {
  const f = e.target.files && e.target.files[0];
  e.target.value = "";
  if (!f) return;
  const fd = new FormData();
  fd.append("file", f, f.name);
  try {
    const res = await fetch("/api/luts", { method: "POST", body: fd });
    let data = null;
    try { data = await res.json(); } catch {}
    if (!res.ok) throw new Error((data && data.error) || ("HTTP " + res.status));
    cgLuts = data.luts || [];
    const name = data.lut && data.lut.name;
    renderLutSelect(name || "");
    if (name) queueSave({ lut: name });
    cgError("");
  } catch (err) {
    cgError(err.message);
  }
});

$("#cg-lut-delete").addEventListener("click", async () => {
  const name = $("#cg-lut").value;
  if (!name) return;
  try {
    const res = await fetch("/api/luts/" + encodeURIComponent(name), { method: "DELETE" });
    let data = null;
    try { data = await res.json(); } catch {}
    if (!res.ok) throw new Error((data && data.error) || ("HTTP " + res.status));
    cgLuts = data.luts || [];
    const wasSelected = cgColor && cgColor.lut === name;
    renderLutSelect(wasSelected ? "" : (cgColor ? cgColor.lut : ""));
    if (wasSelected) queueSave({ lut: "" });
  } catch (err) {
    cgError(err.message);
  }
});

// Channel row Color buttons + state pills, injected into receiver channel cards.
function decorateChannels() {
  const cards = document.querySelectorAll("#ch-list .ch-card");
  if (!cards.length) return;
  fetch("/api/status").then(r => r.json()).then(st => {
    const byId = {};
    (st.channels || []).forEach(c => { byId[c.id] = c; });
    cards.forEach(card => {
      const id = card.getAttribute("data-ch-id");
      const ch = byId[id];
      if (!ch || ch.role !== "receiver") return;
      const actions = card.querySelector(".ch-actions");
      if (!actions || actions.querySelector("[data-color]")) return;
      const c = ch.color || {};
      let pill = "";
      if (c.enabled) {
        const tone = c.last_error ? " crit" : c.bypass ? " warn" : c.active ? " good" : "";
        const txt = c.last_error ? "Grade error" : c.bypass ? "Bypass" : c.active ? "Grade" : "Grade";
        pill = '<span class="pill cg-pill' + tone + '">' + txt + '</span>';
      }
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "btn sm";
      btn.setAttribute("data-color", id);
      btn.title = "Color grade";
      btn.innerHTML = ICON_COLOR + '<span>Color</span>' + pill;
      const edit = actions.querySelector("[data-edit]");
      actions.insertBefore(btn, edit || null);
    });
  }).catch(() => {});
}

const list = $("#ch-list");
if (list) {
  new MutationObserver(() => decorateChannels()).observe(list, { childList: true });
  decorateChannels();
}
