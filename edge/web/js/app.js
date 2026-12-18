const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];

let lastConfig = null;
let lastStatus = null;
let devDirty = false;
let editingChannelId = null;
let modalRole = "receiver";
let pendingDeleteId = null;
let deleteTimer = null;

// Log viewer state
let logEntries = [];
let logLatestSeq = 0;
let logChannelFilter = "";
let logFollow = true;
const MAX_LOGS = 500;

const ICON_COPY = '<svg class="i" viewBox="0 0 24 24"><rect x="9" y="9" width="13" height="13" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg>';
const ICON_RECONNECT = '<svg class="i" viewBox="0 0 24 24"><path d="M21 12a9 9 0 1 1-2.64-6.36"/><path d="M21 3v6h-6"/></svg>';
const ICON_EDIT = '<svg class="i" viewBox="0 0 24 24"><path d="M12 20h9"/><path d="M16.5 3.5a2.12 2.12 0 0 1 3 3L7 19l-4 1 1-4Z"/></svg>';
const ICON_TRASH = '<svg class="i" viewBox="0 0 24 24"><path d="M3 6h18"/><path d="M8 6V4h8v2"/><path d="M19 6l-1 14H6L5 6"/></svg>';
const ICON_CHECK = '<svg class="i" viewBox="0 0 24 24"><path d="M20 6 9 17l-5-5"/></svg>';
const ICON_X = '<svg class="i" viewBox="0 0 24 24"><path d="M18 6 6 18M6 6l12 12"/></svg>';
const ICON_ALERT = '<svg class="i" viewBox="0 0 24 24"><circle cx="12" cy="12" r="10"/><path d="M12 8v4M12 16h.01"/></svg>';

function esc(s) {
  return String(s ?? "").replace(/[&<>"']/g, c => (
    { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]
  ));
}

let toastTimer = null;
function toast(msg, tone = "") {
  const el = $("#toast");
  el.textContent = msg;
  el.className = "toast show" + (tone ? " " + tone : "");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => el.classList.remove("show"), 2600);
}

async function api(path, opts = {}) {
  const init = {
    method: opts.method || "GET",
    headers: { Accept: "application/json" },
  };
  if (opts.body !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(opts.body);
  }
  const res = await fetch(path, init);
  let data = null;
  try { data = await res.json(); } catch {}
  if (!res.ok) {
    throw new Error((data && data.error) || ("HTTP " + res.status));
  }
  return data;
}

function fmtUptime(sec) {
  sec = Math.max(0, Math.floor(Number(sec) || 0));
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  const s = sec % 60;
  if (d > 0) return d + "d " + h + "h";
  if (h > 0) return h + "h " + m + "m";
  if (m > 0) return m + "m " + s + "s";
  return s + "s";
}

function fmtNum(v, digits = 1) {
  if (v === null || v === undefined || Number.isNaN(Number(v))) return "—";
  return Number(v).toFixed(digits);
}

function stateTone(state) {
  switch (state) {
    case "connected": return ["good", "Connected"];
    case "connecting": return ["warn", "Connecting"];
    case "degraded": return ["warn", "Degraded"];
    case "error": return ["crit", "Error"];
    case "disabled": return ["idle", "Disabled"];
    case "unconfigured": return ["idle", "Unconfigured"];
    default: return ["idle", state || "Unknown"];
  }
}

function rttTone(ms) {
  if (ms === null || ms === undefined || ms <= 0) return "";
  if (ms < 60) return "good";
  if (ms < 150) return "warn";
  return "crit";
}

function lossTone(pct) {
  if (pct === null || pct === undefined) return "";
  if (pct <= 0.1) return "good";
  if (pct <= 1.5) return "warn";
  return "crit";
}

function fmtLogTime(ts) {
  if (!ts) return "--:--:--";
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return ts;
  return d.toLocaleTimeString([], { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

function setDevDirty(flag) {
  devDirty = flag;
  $("#dev-dirty").textContent = flag ? "Unsaved changes" : "";
}

function isDeviceInputFocused() {
  const active = document.activeElement;
  return active && $("#dev-form").contains(active) && (active.tagName === "INPUT" || active.tagName === "SELECT");
}

function applyConfigToDeviceForm(cfg, force = false) {
  if (!cfg) return;
  if (!force && (devDirty || isDeviceInputFocused())) return;
  $("#dev-id").value = cfg.id || "";
  $("#dev-name").value = cfg.name || "";
  $("#relay-host").value = (cfg.relay && cfg.relay.host) || "";
  $("#relay-port").value = (cfg.relay && cfg.relay.srt_port) || 9000;
  $("#relay-api").value = (cfg.relay && cfg.relay.api) || "";
  $("#relay-token").value = "";
  const hasTok = Boolean(cfg.has_token || (cfg.relay && cfg.relay.has_token));
  $("#tag-token-saved").classList.toggle("hidden", !hasTok);
  $("#relay-token").placeholder = hasTok ? "Blank keeps saved" : "Edge bearer token";
  $("#cfg-rev").textContent = "rev " + (cfg.config_rev || 0);
  setDevDirty(false);
}

function renderStatus(st) {
  lastStatus = st;
  const metaParts = [];
  if (st.id) metaParts.push(st.id);
  if (st.version) metaParts.push("v" + st.version);
  if (st.srt_version) metaParts.push("libsrt " + st.srt_version);
  $("#hdr-meta").textContent = metaParts.join(" · ");

  const [tone, label] = stateTone(st.state);
  const badge = $("#hdr-badge");
  badge.className = "badge " + tone;
  badge.innerHTML = '<span class="dot ' + tone + '"></span><span>' + esc(label) + '</span>';

  const hb = $("#hdr-hb");
  if (st.relay_api) {
    if (st.relay_heartbeat_ok) {
      hb.className = "badge good";
      hb.innerHTML = '<span class="dot good"></span><span>Relay OK</span>';
    } else {
      hb.className = "badge warn";
      hb.innerHTML = '<span class="dot warn"></span><span>Relay Pending</span>';
    }
  } else {
    hb.className = "badge idle";
    hb.innerHTML = '<span>No Relay API</span>';
  }

  $("#hdr-uptime").textContent = "Up " + fmtUptime(st.uptime_s);
  $("#cfg-rev").textContent = "rev " + (st.config_rev || 0);
  if (st.config_path) $("#cfg-path").textContent = st.config_path;

  const gErr = st.last_remote_config_error || st.last_error || "";
  $("#global-err").classList.toggle("hidden", !gErr);
  $("#global-err-text").textContent = gErr;

  renderChannels(st.channels || []);
  syncLogChannelFilterOptions(st.channels || []);
}

function renderChannels(channels) {
  const enabledCount = channels.filter(c => c.enabled).length;
  const connectedCount = channels.filter(c => c.state === "connected").length;
  $("#ch-summary").textContent = channels.length
    ? connectedCount + " / " + enabledCount + " connected (" + channels.length + " total)"
    : "0 channels";

  const list = $("#ch-list");
  if (!channels.length) {
    list.innerHTML = '<div class="empty-state"><span>No channels configured</span><button type="button" class="btn sm primary" data-empty-add>Add Channel</button></div>';
    const b = $("[data-empty-add]", list);
    if (b) b.addEventListener("click", () => openChannelModal(null));
    return;
  }

  list.innerHTML = channels.map(ch => {
    const [tone, label] = stateTone(ch.state);
    const srt = ch.srt || {};
    const conn = Boolean(srt.connected);
    const rtt = conn ? fmtNum(srt.rtt_ms, 1) : "—";
    const mbps = conn ? fmtNum((Number(srt.bitrate_kbps) || 0) / 1000, 2) : "—";
    const loss = conn ? fmtNum(srt.loss_pct, 2) : "—";
    const retrans = conn ? String(srt.retrans_pkts ?? 0) : "—";
    const buf = conn ? Math.round(Number(srt.buffer_ms) || 0) + " / " + (srt.latency_ms || ch.latency_ms || 0) : "— / " + (ch.latency_ms || 0);
    const links = (srt.active_members ?? 0) + " / " + (srt.wan_links ?? 1);
    const rClass = conn ? rttTone(srt.rtt_ms) : "";
    const lClass = conn ? lossTone(srt.loss_pct) : "";
    const isDelConfirm = pendingDeleteId === ch.id;

    let outHtml = "";
    if (ch.output_url) {
      outHtml = '<div class="output-bar">' +
        '<span class="ok">Output</span>' +
        '<span class="pill">' + esc((ch.output_mode || "srt").toUpperCase()) + '</span>' +
        '<code title="' + esc(ch.output_url) + '">' + esc(ch.output_url) + '</code>' +
        '<button type="button" class="btn sm" data-copy="' + esc(ch.output_url) + '">' + ICON_COPY + '<span>Copy</span></button>' +
      '</div>';
    }

    let errHtml = "";
    const errText = ch.last_error || (srt.last_error && !conn ? srt.last_error : "");
    if (errText) {
      errHtml = '<div class="alert" role="alert">' + ICON_ALERT + '<span>' + esc(errText) + '</span></div>';
    }

    return '<article class="ch-card' + (ch.enabled ? "" : " disabled") + '" data-ch-id="' + esc(ch.id) + '">' +
      '<div class="ch-head">' +
        '<div class="ch-ident">' +
          '<span class="badge ' + tone + '"><span class="dot ' + tone + '"></span><span>' + esc(label) + '</span></span>' +
          '<span class="ch-name">' + esc(ch.name || ch.id) + '</span>' +
          '<span class="ch-id">' + esc(ch.id) + '</span>' +
          '<span class="pill">' + esc((ch.role || "receiver").toUpperCase()) + '</span>' +
          '<span class="pill mono">' + esc(ch.stream || "—") + '</span>' +
          '<span class="pill mono">' + esc(ch.profile || "balanced") + ' · ' + esc(ch.latency_ms || 0) + ' ms</span>' +
        '</div>' +
        '<div class="ch-actions">' +
          '<label class="switch" title="' + (ch.enabled ? "Disable channel" : "Enable channel") + '">' +
            '<input type="checkbox" data-toggle="' + esc(ch.id) + '"' + (ch.enabled ? " checked" : "") + '>' +
            '<span class="switch-track"></span>' +
          '</label>' +
          '<button type="button" class="btn sm" data-reconnect="' + esc(ch.id) + '" title="Reconnect channel">' + ICON_RECONNECT + '<span>Reconnect</span></button>' +
          '<button type="button" class="btn sm" data-edit="' + esc(ch.id) + '" title="Edit channel">' + ICON_EDIT + '<span>Edit</span></button>' +
          '<button type="button" class="btn sm danger" data-delete="' + esc(ch.id) + '" title="Delete channel">' + ICON_TRASH + '<span>' + (isDelConfirm ? "Confirm" : "Delete") + '</span></button>' +
        '</div>' +
      '</div>' +
      '<div class="ch-metrics">' +
        '<div class="metric ' + rClass + '"><span class="mk">RTT</span><span class="mv num">' + rtt + '<small>ms</small></span></div>' +
        '<div class="metric"><span class="mk">Bitrate</span><span class="mv num">' + mbps + '<small>Mbps</small></span></div>' +
        '<div class="metric ' + lClass + '"><span class="mk">Loss</span><span class="mv num">' + loss + '<small>%</small></span></div>' +
        '<div class="metric"><span class="mk">Retransmits</span><span class="mv num">' + retrans + '</span></div>' +
        '<div class="metric"><span class="mk">Buffer / Lat</span><span class="mv num">' + buf + '<small>ms</small></span></div>' +
        '<div class="metric"><span class="mk">Links</span><span class="mv num">' + links + '</span></div>' +
      '</div>' +
      outHtml +
      errHtml +
    '</article>';
  }).join("");
}

function syncLogChannelFilterOptions(channels) {
  const sel = $("#log-ch-filter");
  const cur = sel.value;
  const ids = new Set(channels.map(c => c.id));
  logEntries.forEach(e => { if (e.channel) ids.add(e.channel); });
  const sorted = [...ids].sort();
  const existing = [...sel.options].slice(1).map(o => o.value);
  if (JSON.stringify(sorted) === JSON.stringify(existing)) return;
  sel.innerHTML = '<option value="">All channels</option>' +
    sorted.map(id => '<option value="' + esc(id) + '">' + esc(id) + '</option>').join("");
  if (cur && ids.has(cur)) sel.value = cur;
}

// Channel card event delegation
$("#ch-list").addEventListener("click", async e => {
  const copyBtn = e.target.closest("[data-copy]");
  if (copyBtn) {
    const val = copyBtn.getAttribute("data-copy");
    try {
      await navigator.clipboard.writeText(val);
      toast("Copied output URL", "good");
    } catch {
      toast("Copy failed", "crit");
    }
    return;
  }

  const reconBtn = e.target.closest("[data-reconnect]");
  if (reconBtn) {
    const id = reconBtn.getAttribute("data-reconnect");
    reconBtn.disabled = true;
    try {
      const res = await api("/api/channels/" + encodeURIComponent(id) + "/reconnect", { method: "POST" });
      if (res.status) renderStatus(res.status);
      toast("Reconnecting " + id, "good");
    } catch (err) {
      toast(err.message, "crit");
    } finally {
      reconBtn.disabled = false;
    }
    return;
  }

  const editBtn = e.target.closest("[data-edit]");
  if (editBtn) {
    const id = editBtn.getAttribute("data-edit");
    const ch = (lastConfig && lastConfig.channels || []).find(c => c.id === id);
    openChannelModal(ch || { id });
    return;
  }

  const delBtn = e.target.closest("[data-delete]");
  if (delBtn) {
    const id = delBtn.getAttribute("data-delete");
    if (pendingDeleteId !== id) {
      pendingDeleteId = id;
      clearTimeout(deleteTimer);
      deleteTimer = setTimeout(() => {
        pendingDeleteId = null;
        if (lastStatus) renderChannels(lastStatus.channels || []);
      }, 4000);
      if (lastStatus) renderChannels(lastStatus.channels || []);
      return;
    }
    pendingDeleteId = null;
    clearTimeout(deleteTimer);
    delBtn.disabled = true;
    try {
      const res = await api("/api/channels/" + encodeURIComponent(id), { method: "DELETE" });
      if (res.config) { lastConfig = res.config; applyConfigToDeviceForm(res.config); }
      if (res.status) renderStatus(res.status);
      toast("Deleted " + id, "good");
    } catch (err) {
      toast(err.message, "crit");
    }
    return;
  }
});

$("#ch-list").addEventListener("change", async e => {
  const tog = e.target.closest("[data-toggle]");
  if (!tog) return;
  const id = tog.getAttribute("data-toggle");
  const enabled = tog.checked;
  tog.disabled = true;
  try {
    const res = await api("/api/channels/" + encodeURIComponent(id), {
      method: "PUT",
      body: { enabled },
    });
    if (res.config) { lastConfig = res.config; }
    if (res.status) renderStatus(res.status);
    toast(id + (enabled ? " enabled" : " disabled"), "good");
  } catch (err) {
    tog.checked = !enabled;
    toast(err.message, "crit");
  } finally {
    tog.disabled = false;
  }
});

// Device settings form
$("#dev-form").addEventListener("input", () => setDevDirty(true));

function buildDevicePayload() {
  const token = $("#relay-token").value.trim();
  const relay = {
    host: $("#relay-host").value.trim(),
    srt_port: Number($("#relay-port").value) || 9000,
    api: $("#relay-api").value.trim(),
    token,
  };
  const payload = {
    id: $("#dev-id").value.trim(),
    name: $("#dev-name").value.trim(),
    relay,
  };
  if (lastConfig && Array.isArray(lastConfig.channels)) {
    payload.channels = lastConfig.channels.map(c => {
      const cp = { ...c };
      delete cp.has_passphrase;
      cp.passphrase = "";
      return cp;
    });
  }
  return payload;
}

$("#dev-form").addEventListener("submit", async e => {
  e.preventDefault();
  $("#dev-err").classList.add("hidden");
  const btn = $("#btn-save-dev");
  btn.disabled = true;
  try {
    const res = await api("/api/config", { method: "PUT", body: buildDevicePayload() });
    if (res.config) {
      lastConfig = res.config;
      applyConfigToDeviceForm(res.config, true);
    }
    if (res.status) renderStatus(res.status);
    toast("Device settings saved", "good");
  } catch (err) {
    $("#dev-err-text").textContent = err.message;
    $("#dev-err").classList.remove("hidden");
  } finally {
    btn.disabled = false;
  }
});

$("#btn-test").addEventListener("click", async () => {
  const btn = $("#btn-test");
  btn.disabled = true;
  $("#dev-err").classList.add("hidden");
  try {
    const res = await api("/api/test", { method: "POST", body: buildDevicePayload() });
    const box = $("#test-results");
    box.classList.remove("hidden");
    box.innerHTML = (res.checks || []).map(c =>
      '<div class="check-item ' + (c.ok ? "ok" : "fail") + '">' +
        (c.ok ? ICON_CHECK : ICON_X) +
        '<span class="check-name">' + esc(c.name) + '</span>' +
        '<span class="check-detail">' + esc(c.detail || (c.ok ? "OK" : "Failed")) + '</span>' +
      '</div>'
    ).join("");
    toast(res.ok ? "Connection test passed" : "Connection test failed", res.ok ? "good" : "crit");
  } catch (err) {
    $("#dev-err-text").textContent = err.message;
    $("#dev-err").classList.remove("hidden");
  } finally {
    btn.disabled = false;
  }
});

$("#btn-reconnect-all").addEventListener("click", async () => {
  const btn = $("#btn-reconnect-all");
  btn.disabled = true;
  try {
    const res = await api("/api/reconnect", { method: "POST", body: {} });
    if (res.status) renderStatus(res.status);
    toast("Reconnecting all channels", "good");
  } catch (err) {
    toast(err.message, "crit");
  } finally {
    btn.disabled = false;
  }
});

// Show/hide secret toggles
document.addEventListener("click", e => {
  const eye = e.target.closest("[data-eye]");
  if (!eye) return;
  const inp = $("#" + eye.getAttribute("data-eye"));
  if (!inp) return;
  inp.type = inp.type === "password" ? "text" : "password";
});

// Add / Edit Channel Modal
function updateModalVisibility() {
  const isRx = modalRole === "receiver";
  $("#sec-rx").classList.toggle("hidden", !isRx);
  $("#sec-tx").classList.toggle("hidden", isRx);

  const om = $("#out-mode").value;
  $("#out-srt-wrap").classList.toggle("hidden", om !== "srt");
  $("#out-udp-wrap").classList.toggle("hidden", om !== "udp");
  $("#out-dl-wrap").classList.toggle("hidden", om !== "decklink");

  const im = $("#in-mode").value;
  $("#in-zcam-host-wrap").classList.toggle("hidden", im !== "zcam");
  $("#in-zcam-rtsp-wrap").classList.toggle("hidden", im !== "zcam");
  $("#in-zcam-ctrl-wrap").classList.toggle("hidden", im !== "zcam");
  $("#in-lan-wrap").classList.toggle("hidden", im !== "lan");
  $("#in-sdi-wrap").classList.toggle("hidden", im !== "sdi");

  const wm = $("#wan-mode").value;
  const multi = wm !== "single";
  $("#btn-add-wan").classList.toggle("hidden", !multi);
  $("#wan-links").classList.toggle("hidden", !multi);
}

function setModalRole(role) {
  modalRole = role === "sender" ? "sender" : "receiver";
  $$("[data-role]").forEach(b => b.classList.toggle("active", b.getAttribute("data-role") === modalRole));
  updateModalVisibility();
}

function addWanLinkRow(link = {}) {
  const row = document.createElement("div");
  row.className = "wan-row";
  row.innerHTML =
    '<input class="in mono" data-wf="iface" placeholder="iface (eth0)" value="' + esc(link.iface || "") + '">' +
    '<input class="in mono" data-wf="source_ip" placeholder="source IP" value="' + esc(link.source_ip || "") + '">' +
    '<input class="in mono" type="number" min="0" data-wf="weight" placeholder="weight" value="' + esc(link.weight || "") + '">' +
    '<input class="in mono" data-wf="target" placeholder="target override" value="' + esc(link.target || "") + '">' +
    '<button type="button" class="btn icon danger" data-wan-rm aria-label="Remove link">' + ICON_X + '</button>';
  $("[data-wan-rm]", row).addEventListener("click", () => row.remove());
  $("#wan-links").appendChild(row);
}

function openChannelModal(ch) {
  editingChannelId = ch && ch.id ? ch.id : null;
  $("#ch-modal-title").textContent = editingChannelId ? "Edit Channel: " + editingChannelId : "Add Channel";
  $("#modal-err").classList.add("hidden");

  const idInput = $("#ch-id");
  idInput.value = ch ? (ch.id || "") : "";
  idInput.readOnly = Boolean(editingChannelId);
  $("#ch-name").value = ch ? (ch.name || "") : "";
  $("#ch-enabled").checked = ch ? (ch.enabled !== false) : true;
  setModalRole((ch && ch.role) || "receiver");
  $("#ch-stream").value = ch ? (ch.stream || "") : "";
  $("#ch-pass").value = "";
  const hasPass = Boolean(ch && ch.has_passphrase);
  $("#tag-ch-pass-saved").classList.toggle("hidden", !hasPass);
  $("#ch-pass").placeholder = hasPass ? "Blank keeps saved" : "10-79 chars";
  $("#ch-profile").value = (ch && ch.profile) || "balanced";
  $("#ch-latency").value = (ch && ch.latency_ms) ? String(ch.latency_ms) : "";

  const out = (ch && ch.output) || {};
  $("#out-mode").value = out.mode || "srt";
  $("#out-srt").value = out.srt_listen || "0.0.0.0:7001";
  $("#out-udp").value = out.udp || "";
  $("#out-dl").value = out.decklink || "";

  const inp = (ch && ch.input) || {};
  $("#in-mode").value = inp.mode || "zcam";
  $("#in-zcam-host").value = (inp.zcam && inp.zcam.host) || "";
  $("#in-zcam-rtsp").value = (inp.zcam && inp.zcam.rtsp_url) || "";
  $("#in-zcam-ctrl").checked = !(inp.zcam && inp.zcam.control === false);
  $("#in-lan-listen").value = (inp.lan && inp.lan.listen) || "udp://0.0.0.0:5000";
  const sdi = inp.sdi || {};
  $("#sdi-dev").value = sdi.device || "decklink";
  $("#sdi-dl").value = sdi.decklink || sdi.v4l2 || "";
  $("#sdi-codec").value = sdi.codec || "h264";
  $("#sdi-hw").value = sdi.hwaccel || "none";
  $("#sdi-fps").value = sdi.fps ? String(sdi.fps) : "";
  $("#sdi-gop").value = sdi.gop_seconds ? String(sdi.gop_seconds) : "";

  const abr = (ch && ch.abr) || {};
  $("#abr-enabled").checked = Boolean(abr.enabled);
  $("#abr-min").value = abr.min_kbps ? String(abr.min_kbps) : "";
  $("#abr-max").value = abr.max_kbps ? String(abr.max_kbps) : "";

  const wan = (ch && ch.wan) || { mode: "single", links: [] };
  $("#wan-mode").value = wan.mode || "single";
  $("#wan-links").innerHTML = "";
  (wan.links || []).forEach(addWanLinkRow);

  updateModalVisibility();
  $("#ch-modal-backdrop").classList.remove("hidden");
  (editingChannelId ? $("#ch-name") : $("#ch-stream")).focus();
}

function closeChannelModal() {
  $("#ch-modal-backdrop").classList.add("hidden");
  editingChannelId = null;
}

$("#btn-add-channel").addEventListener("click", () => openChannelModal(null));
$("#btn-modal-close").addEventListener("click", closeChannelModal);
$("#btn-modal-cancel").addEventListener("click", closeChannelModal);
$("#ch-modal-backdrop").addEventListener("click", e => {
  if (e.target === $("#ch-modal-backdrop")) closeChannelModal();
});
document.addEventListener("keydown", e => {
  if (e.key === "Escape" && !$("#ch-modal-backdrop").classList.contains("hidden")) closeChannelModal();
});

$$("[data-role]").forEach(b => b.addEventListener("click", () => setModalRole(b.getAttribute("data-role"))));
$("#out-mode").addEventListener("change", updateModalVisibility);
$("#in-mode").addEventListener("change", updateModalVisibility);
$("#wan-mode").addEventListener("change", () => {
  updateModalVisibility();
  if ($("#wan-mode").value !== "single" && !$("#wan-links").children.length) {
    addWanLinkRow();
    addWanLinkRow();
  }
});
$("#btn-add-wan").addEventListener("click", () => addWanLinkRow());

$("#ch-form").addEventListener("submit", async e => {
  e.preventDefault();
  $("#modal-err").classList.add("hidden");

  const payload = {
    id: $("#ch-id").value.trim(),
    name: $("#ch-name").value.trim(),
    enabled: $("#ch-enabled").checked,
    role: modalRole,
    stream: $("#ch-stream").value.trim(),
    passphrase: $("#ch-pass").value,
    profile: $("#ch-profile").value,
    latency_ms: Number($("#ch-latency").value) || 0,
  };

  if (modalRole === "receiver") {
    const mode = $("#out-mode").value;
    payload.output = { mode };
    if (mode === "srt") payload.output.srt_listen = $("#out-srt").value.trim();
    if (mode === "udp") payload.output.udp = $("#out-udp").value.trim();
    if (mode === "decklink") payload.output.decklink = $("#out-dl").value.trim();
  } else {
    const mode = $("#in-mode").value;
    payload.input = { mode };
    if (mode === "zcam") {
      payload.input.zcam = {
        host: $("#in-zcam-host").value.trim(),
        rtsp_url: $("#in-zcam-rtsp").value.trim(),
        control: $("#in-zcam-ctrl").checked,
      };
      payload.abr = {
        enabled: $("#abr-enabled").checked,
        min_kbps: Number($("#abr-min").value) || 0,
        max_kbps: Number($("#abr-max").value) || 0,
      };
    } else if (mode === "lan") {
      payload.input.lan = { listen: $("#in-lan-listen").value.trim() };
    } else if (mode === "sdi") {
      const dev = $("#sdi-dev").value;
      const target = $("#sdi-dl").value.trim();
      payload.input.sdi = {
        device: dev,
        decklink: dev === "decklink" ? target : "",
        v4l2: dev === "v4l2" ? target : "",
        codec: $("#sdi-codec").value,
        hwaccel: $("#sdi-hw").value,
        fps: Number($("#sdi-fps").value) || 0,
        gop_seconds: Number($("#sdi-gop").value) || 0,
      };
    }
  }

  const wm = $("#wan-mode").value;
  if (wm !== "single") {
    const links = $$(".wan-row", $("#wan-links")).map(row => ({
      iface: $("[data-wf=iface]", row).value.trim(),
      source_ip: $("[data-wf=source_ip]", row).value.trim(),
      weight: Number($("[data-wf=weight]", row).value) || 0,
      target: $("[data-wf=target]", row).value.trim(),
    })).filter(l => l.iface || l.source_ip || l.target);
    payload.wan = { mode: wm, links };
  } else {
    payload.wan = { mode: "single" };
  }

  const btn = $("#btn-modal-save");
  btn.disabled = true;
  try {
    const res = editingChannelId
      ? await api("/api/channels/" + encodeURIComponent(editingChannelId), { method: "PUT", body: payload })
      : await api("/api/channels", { method: "POST", body: payload });
    if (res.config) {
      lastConfig = res.config;
      applyConfigToDeviceForm(res.config);
    }
    if (res.status) renderStatus(res.status);
    toast(editingChannelId ? "Channel updated" : "Channel added", "good");
    closeChannelModal();
  } catch (err) {
    $("#modal-err-text").textContent = err.message;
    $("#modal-err").classList.remove("hidden");
  } finally {
    btn.disabled = false;
  }
});

// Live Log Viewer
function renderLogs() {
  const box = $("#log-box");
  if (!logEntries.length) {
    box.innerHTML = '<div class="log-empty">No log entries</div>';
    return;
  }
  box.innerHTML = logEntries.map(e =>
    '<div class="log-line">' +
      '<span class="log-ts num">' + esc(fmtLogTime(e.ts)) + '</span>' +
      '<span class="log-lvl ' + esc(e.level || "info") + '">' + esc(e.level || "info") + '</span>' +
      (e.channel ? '<span class="log-ch">' + esc(e.channel) + '</span>' : '') +
      '<span class="log-msg">' + esc(e.msg) + '</span>' +
    '</div>'
  ).join("");
  if (logFollow) box.scrollTop = box.scrollHeight;
}

async function pollLogs() {
  const params = new URLSearchParams({ limit: "200", since_seq: String(logLatestSeq) });
  if (logChannelFilter) params.set("channel", logChannelFilter);
  const res = await api("/api/logs?" + params.toString());
  const incoming = res.entries || [];
  if (typeof res.latest_seq === "number" && res.latest_seq > logLatestSeq) {
    logLatestSeq = res.latest_seq;
  }
  if (incoming.length) {
    logEntries.push(...incoming);
    if (logEntries.length > MAX_LOGS) {
      logEntries = logEntries.slice(-MAX_LOGS);
    }
    renderLogs();
    if (lastStatus) syncLogChannelFilterOptions(lastStatus.channels || []);
  }
}

$("#log-ch-filter").addEventListener("change", async () => {
  logChannelFilter = $("#log-ch-filter").value;
  logEntries = [];
  logLatestSeq = 0;
  renderLogs();
  try { await pollLogs(); } catch {}
});

$("#btn-log-follow").addEventListener("click", () => {
  logFollow = !logFollow;
  const b = $("#btn-log-follow");
  b.setAttribute("aria-pressed", String(logFollow));
  b.textContent = "Auto-scroll: " + (logFollow ? "On" : "Paused");
  if (logFollow) {
    const box = $("#log-box");
    box.scrollTop = box.scrollHeight;
  }
});

$("#btn-log-clear").addEventListener("click", () => {
  logEntries = [];
  renderLogs();
});

// Polling loop
async function refreshConfig() {
  const cfg = await api("/api/config");
  lastConfig = cfg;
  applyConfigToDeviceForm(cfg);
}

async function pollTick() {
  try {
    const st = await api("/api/status");
    const revChanged = lastConfig && st.config_rev !== lastConfig.config_rev;
    renderStatus(st);
    if (!lastConfig || revChanged) {
      await refreshConfig();
    }
  } catch {}
  try {
    await pollLogs();
  } catch {}
}

async function boot() {
  try {
    const [cfg, st] = await Promise.all([api("/api/config"), api("/api/status")]);
    lastConfig = cfg;
    applyConfigToDeviceForm(cfg, true);
    renderStatus(st);
    await pollLogs();
  } catch (err) {
    $("#global-err-text").textContent = "Failed to load srt-edge API: " + err.message;
    $("#global-err").classList.remove("hidden");
  }
  setInterval(pollTick, 1500);
}

boot();
