const $ = (id) => document.getElementById(id);

const state = {
  role: "receiver",
  hasToken: false,
  hasPassphrase: false,
  lastOutputUrl: "",
  polling: false,
};

function isPlaceholder(v) {
  if (!v || typeof v !== "string") return false;
  const s = v.trim();
  return s.includes("<") || s.includes(">") || s.toLowerCase().includes("example.com");
}

function cleanVal(v) {
  if (v === null || v === undefined) return "";
  const s = String(v);
  return isPlaceholder(s) ? "" : s;
}

function intOrZero(v) {
  const n = parseInt(String(v ?? "").trim(), 10);
  return Number.isFinite(n) && n >= 0 ? n : 0;
}

function fmtUptime(sec) {
  const s = Math.max(0, Math.floor(Number(sec) || 0));
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  const r = s % 60;
  if (d > 0) return `${d}d ${h}h ${m}m`;
  if (h > 0) return `${h}h ${m}m ${r}s`;
  if (m > 0) return `${m}m ${r}s`;
  return `${r}s`;
}

function fmtBitrate(kbps) {
  const v = Number(kbps) || 0;
  if (v <= 0) return { val: "0.00", unit: "Mbps" };
  if (v >= 1000) return { val: (v / 1000).toFixed(2), unit: "Mbps" };
  return { val: Math.round(v).toString(), unit: "kbps" };
}

function fmtClock(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return d.toLocaleTimeString([], { hour12: false });
}

async function api(method, path, body) {
  const opts = { method, headers: {} };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  const text = await res.text();
  let data = null;
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
    data = { error: text || `HTTP ${res.status}` };
  }
  return { ok: res.ok, status: res.status, data };
}

/* ---- Status rendering (isolated from form inputs) ---- */

function setBadge(el, st) {
  const map = {
    connected: { cls: "good", label: "Connected" },
    connecting: { cls: "warn", label: "Connecting" },
    error: { cls: "crit", label: "Error" },
    unconfigured: { cls: "idle", label: "Unconfigured" },
  };
  const m = map[st] || { cls: "idle", label: st || "Unknown" };
  el.className = `badge ${m.cls}`;
  el.innerHTML = `<span class="dot ${m.cls}"></span><span>${m.label}</span>`;
}

function setMetric(id, val, unit, tone = "") {
  const el = $(id);
  if (!el) return;
  el.className = tone ? `metric ${tone}` : "metric";
  const mv = el.querySelector(".mv");
  if (!mv) return;
  mv.innerHTML = unit ? `${val}<small>${unit}</small>` : String(val);
}

function renderStatus(s) {
  if (!s) return;
  setBadge($("hdr-badge"), s.state);

  const metaParts = [];
  if (s.id) metaParts.push(s.id);
  if (s.role) metaParts.push(s.role);
  $("hdr-meta").textContent = metaParts.join(" · ");

  const srt = s.srt || {};
  const connText = s.state === "connected"
    ? (srt.state && srt.state !== "connected" ? `Connected (${srt.state})` : "Connected")
    : s.state === "connecting"
    ? "Connecting"
    : s.state === "error"
    ? "Error"
    : "Unconfigured";
  $("st-conn").textContent = connText;

  $("st-stream").textContent = cleanVal(s.stream) || "—";
  const rHost = cleanVal(s.relay_host);
  $("st-relay").textContent = rHost ? `${rHost}:${s.relay_port || 9000}` : "—";
  $("st-role").textContent = s.role ? (s.role === "sender" ? "Sender" : "Receiver") : "—";

  const hbTime = fmtClock(s.last_heartbeat_at);
  $("st-hb").textContent = s.relay_heartbeat_ok
    ? (hbTime ? `Heartbeat OK (${hbTime})` : "Heartbeat OK")
    : (s.worker_running ? "Heartbeat —" : "Heartbeat idle");
  $("st-uptime").textContent = `Uptime ${fmtUptime(s.uptime_s)}`;
  $("st-starts").textContent = `Starts ${Number(s.worker_starts) || 0}`;

  if (s.config_path) $("cfg-path").textContent = s.config_path;

  const connected = Boolean(srt.connected);
  if (connected) {
    const rtt = Number(srt.rtt_ms) || 0;
    const rttTone = rtt >= 150 ? "crit" : rtt >= 80 ? "warn" : "";
    setMetric("m-rtt", rtt.toFixed(1), "ms", rttTone);

    const br = fmtBitrate(srt.bitrate_kbps);
    setMetric("m-bitrate", br.val, br.unit);

    const loss = Number(srt.loss_pct) || 0;
    const lossTone = loss >= 2 ? "crit" : loss > 0.2 ? "warn" : "good";
    setMetric("m-loss", loss.toFixed(2), "%", lossTone);

    const retx = Number(srt.retrans_pkts) || 0;
    setMetric("m-retrans", retx.toString(), "", retx > 25 ? "warn" : "");

    const buf = Number(srt.buffer_ms) || 0;
    const lat = Number(srt.latency_ms) || 0;
    setMetric("m-buf", `${buf} / ${lat}`, "ms");
  } else {
    setMetric("m-rtt", "—", "ms");
    setMetric("m-bitrate", "—", "Mbps");
    setMetric("m-loss", "—", "%");
    setMetric("m-retrans", "—", "");
    const lat = Number(srt.latency_ms) || 0;
    setMetric("m-buf", lat > 0 ? `0 / ${lat}` : "—", "ms");
  }

  const active = Number(srt.active_members) || 0;
  const total = Number(srt.wan_links) || 0;
  setMetric("m-links", total > 0 ? `${active} / ${total}` : "—", "");

  // Active output URL
  const outWrap = $("st-output-wrap");
  if (s.output_url) {
    state.lastOutputUrl = s.output_url;
    $("st-output-mode").textContent = (s.output_mode || "srt").toUpperCase();
    $("st-output-url").textContent = s.output_url;
    outWrap.classList.remove("hidden");
  } else {
    state.lastOutputUrl = "";
    outWrap.classList.add("hidden");
  }

  // Last error
  const errMsg = s.last_error || srt.last_error || "";
  const errBox = $("st-error");
  if (errMsg && s.state !== "unconfigured") {
    $("st-error-text").textContent = errMsg;
    errBox.className = s.state === "connected" ? "alert warn" : "alert";
    errBox.classList.remove("hidden");
  } else {
    errBox.classList.add("hidden");
  }

  const verParts = [];
  if (s.version) verParts.push(`srt-edge ${s.version}`);
  if (s.srt_version) verParts.push(`libsrt ${s.srt_version}`);
  $("foot-ver").textContent = verParts.join(" · ");
  $("foot-poll").textContent = `Updated ${new Date().toLocaleTimeString([], { hour12: false })}`;
}

async function pollStatus() {
  if (state.polling) return;
  state.polling = true;
  try {
    const r = await api("GET", "/api/status");
    if (r.ok && r.data) renderStatus(r.data);
  } catch {
    setBadge($("hdr-badge"), "error");
  } finally {
    state.polling = false;
  }
}

/* ---- Form state & role/mode toggles ---- */

function setRole(role) {
  state.role = role === "sender" ? "sender" : "receiver";
  $("role-receiver").classList.toggle("active", state.role === "receiver");
  $("role-sender").classList.toggle("active", state.role === "sender");
  $("sec-receiver").classList.toggle("hidden", state.role !== "receiver");
  $("sec-sender").classList.toggle("hidden", state.role !== "sender");
}

function syncOutputMode() {
  const m = $("f-out-mode").value || "srt";
  $("wrap-out-srt").classList.toggle("hidden", m !== "srt");
  $("wrap-out-udp").classList.toggle("hidden", m !== "udp");
  $("wrap-out-decklink").classList.toggle("hidden", m !== "decklink");
}

function syncInputMode() {
  const m = $("f-in-mode").value || "zcam";
  const isZcam = m === "zcam";
  const isLan = m === "lan";
  const isSdi = m === "sdi";
  $("wrap-zcam-host").classList.toggle("hidden", !isZcam);
  $("wrap-zcam-rtsp").classList.toggle("hidden", !isZcam);
  $("wrap-zcam-abr").classList.toggle("hidden", !isZcam);
  $("wrap-lan-listen").classList.toggle("hidden", !isLan);
  $("wrap-sdi").classList.toggle("hidden", !isSdi);
  syncAbrInputs();
}

function syncAbrInputs() {
  const on = $("f-abr-enabled").checked;
  $("f-abr-min").disabled = !on;
  $("f-abr-max").disabled = !on;
}

function syncWanMode() {
  const m = $("f-wan-mode").value || "single";
  const isSrtla = m === "srtla";
  $("wrap-srtla-port").classList.toggle("hidden", !isSrtla);
  $("wrap-srtla-local").classList.toggle("hidden", !isSrtla);
  $("wrap-srtla-ips").classList.toggle("hidden", !isSrtla);
  const list = $("wan-links-list");
  $("wan-links-wrap").classList.toggle("hidden", m === "single" && list.children.length === 0);
}

function addWanRow(link = {}) {
  const list = $("wan-links-list");
  const row = document.createElement("div");
  row.className = "wan-row";
  row.innerHTML = `
    <input type="text" class="mono w-iface" placeholder="eth0" spellcheck="false">
    <input type="text" class="mono w-ip" placeholder="192.168.1.10" spellcheck="false">
    <input type="number" class="mono w-weight" min="0" placeholder="100">
    <input type="text" class="mono w-target" placeholder="Optional host:port" spellcheck="false">
    <button type="button" class="btn icon danger wan-del" title="Remove link" aria-label="Remove WAN link">
      <svg class="i" viewBox="0 0 24 24"><path d="M18 6 6 18M6 6l12 12"/></svg>
    </button>
  `;
  row.querySelector(".w-iface").value = link.iface || "";
  row.querySelector(".w-ip").value = link.source_ip || "";
  row.querySelector(".w-weight").value = link.weight ? String(link.weight) : "";
  row.querySelector(".w-target").value = link.target || "";
  row.querySelector(".wan-del").addEventListener("click", () => {
    row.remove();
    syncWanMode();
  });
  list.appendChild(row);
  $("wan-links-wrap").classList.remove("hidden");
}

function readWanLinks() {
  const rows = Array.from($("wan-links-list").querySelectorAll(".wan-row"));
  const links = [];
  for (const r of rows) {
    const iface = r.querySelector(".w-iface").value.trim();
    const source_ip = r.querySelector(".w-ip").value.trim();
    const weight = intOrZero(r.querySelector(".w-weight").value);
    const target = r.querySelector(".w-target").value.trim();
    if (!iface && !source_ip && !target) continue;
    const item = { iface, source_ip, weight };
    if (target) item.target = target;
    links.push(item);
  }
  return links;
}

function updateSecretHints() {
  $("tag-token").classList.toggle("hidden", !state.hasToken);
  $("f-relay-token").placeholder = state.hasToken ? "Leave blank to keep" : "Paste edge token";
  $("tag-passphrase").classList.toggle("hidden", !state.hasPassphrase);
  $("f-passphrase").placeholder = state.hasPassphrase ? "Leave blank to keep" : "Optional (10-79 chars)";
}

function populateForm(cfg) {
  if (!cfg) return;
  $("f-id").value = cleanVal(cfg.id);
  $("f-name").value = cleanVal(cfg.name);
  setRole(cfg.role || "receiver");

  const relay = cfg.relay || {};
  $("f-relay-host").value = cleanVal(relay.host);
  $("f-relay-port").value = relay.srt_port ? String(relay.srt_port) : "9000";
  $("f-relay-api").value = cleanVal(relay.api);
  $("f-relay-token").value = "";
  $("f-relay-srtla-port").value = relay.srtla_port ? String(relay.srtla_port) : "";

  $("f-stream").value = cleanVal(cfg.stream);
  $("f-passphrase").value = "";

  const srt = cfg.srt || {};
  $("f-srt-profile").value = srt.profile || "ultra_low_latency";
  $("f-srt-latency").value = srt.latency_ms ? String(srt.latency_ms) : "";

  // Receiver output
  const out = cfg.output || {};
  const outMode = out.mode || (out.srt_listen ? "srt" : out.decklink ? "decklink" : out.udp ? "udp" : "srt");
  $("f-out-mode").value = outMode;
  $("f-out-srt").value = cleanVal(out.srt_listen) || (outMode === "srt" ? "0.0.0.0:7001" : "");
  $("f-out-udp").value = cleanVal(out.udp);
  $("f-out-decklink").value = cleanVal(out.decklink);
  syncOutputMode();

  // Sender input
  const inp = cfg.input || {};
  const inMode = inp.mode || "zcam";
  $("f-in-mode").value = inMode;
  const zcam = inp.zcam || {};
  $("f-zcam-host").value = cleanVal(zcam.host);
  $("f-zcam-rtsp").value = cleanVal(zcam.rtsp_url);
  $("f-zcam-control").checked = zcam.control !== false;
  $("f-lan-listen").value = cleanVal((inp.lan || {}).listen);

  const sdi = inp.sdi || {};
  $("f-sdi-device").value = sdi.device || "decklink";
  $("f-sdi-target").value = cleanVal(sdi.decklink || sdi.v4l2);
  $("f-sdi-codec").value = sdi.codec || "h264";
  $("f-sdi-hwaccel").value = sdi.hwaccel || "none";

  const abr = cfg.abr || {};
  $("f-abr-enabled").checked = Boolean(abr.enabled);
  $("f-abr-min").value = abr.min_kbps ? String(abr.min_kbps) : "";
  $("f-abr-max").value = abr.max_kbps ? String(abr.max_kbps) : "";
  syncInputMode();

  // Multi-WAN
  const wan = cfg.wan || {};
  $("f-wan-mode").value = wan.mode || "single";
  const srtla = wan.srtla || {};
  $("f-wan-srtla-local").value = srtla.local_port ? String(srtla.local_port) : "";
  $("f-wan-srtla-ips").value = cleanVal(srtla.ips_file);
  $("wan-links-list").innerHTML = "";
  if (Array.isArray(wan.links)) {
    for (const l of wan.links) addWanRow(l);
  }
  syncWanMode();

  state.hasToken = Boolean(cfg.has_token);
  state.hasPassphrase = Boolean(cfg.has_passphrase);
  updateSecretHints();
}

function buildPayload() {
  const payload = {
    id: $("f-id").value.trim(),
    name: $("f-name").value.trim(),
    role: state.role,
    stream: $("f-stream").value.trim(),
    passphrase: $("f-passphrase").value,
    relay: {
      host: $("f-relay-host").value.trim(),
      srt_port: intOrZero($("f-relay-port").value) || 9000,
      api: $("f-relay-api").value.trim(),
      token: $("f-relay-token").value.trim(),
    },
    srt: {
      profile: $("f-srt-profile").value || "ultra_low_latency",
      latency_ms: intOrZero($("f-srt-latency").value),
    },
  };

  if (state.role === "receiver") {
    const mode = $("f-out-mode").value || "srt";
    payload.output = {
      mode,
      srt_listen: mode === "srt" ? $("f-out-srt").value.trim() : "",
      udp: mode === "udp" ? $("f-out-udp").value.trim() : "",
      decklink: mode === "decklink" ? $("f-out-decklink").value.trim() : "",
    };
  } else {
    const inMode = $("f-in-mode").value || "zcam";
    const input = { mode: inMode };
    if (inMode === "zcam") {
      input.zcam = {
        host: $("f-zcam-host").value.trim(),
        rtsp_url: $("f-zcam-rtsp").value.trim(),
        control: $("f-zcam-control").checked,
      };
      payload.abr = {
        enabled: $("f-abr-enabled").checked,
        min_kbps: $("f-abr-enabled").checked ? intOrZero($("f-abr-min").value) : 0,
        max_kbps: $("f-abr-enabled").checked ? intOrZero($("f-abr-max").value) : 0,
      };
    } else if (inMode === "lan") {
      input.lan = { listen: $("f-lan-listen").value.trim() };
    } else if (inMode === "sdi") {
      const dev = $("f-sdi-device").value || "decklink";
      const target = $("f-sdi-target").value.trim();
      input.sdi = {
        device: dev,
        decklink: dev === "decklink" ? target : "",
        v4l2: dev === "v4l2" ? target : "",
        codec: $("f-sdi-codec").value || "h264",
        hwaccel: $("f-sdi-hwaccel").value || "none",
      };
    }
    payload.input = input;

    const wanMode = $("f-wan-mode").value || "single";
    const links = readWanLinks();
    payload.wan = {
      mode: wanMode,
      links,
    };
    if (wanMode === "srtla") {
      const sp = intOrZero($("f-relay-srtla-port").value);
      if (sp > 0) payload.relay.srtla_port = sp;
      payload.wan.srtla = {
        local_port: intOrZero($("f-wan-srtla-local").value),
        ips_file: $("f-wan-srtla-ips").value.trim(),
      };
    }
  }
  return payload;
}

function setFeedback(msg, tone = "") {
  const el = $("form-feedback");
  el.className = tone ? `feedback ${tone}` : "feedback";
  el.textContent = msg || "";
}

function renderTestResults(res) {
  const box = $("test-results");
  if (!res || !Array.isArray(res.checks) || res.checks.length === 0) {
    box.classList.add("hidden");
    box.innerHTML = "";
    return;
  }
  const okSvg = `<svg class="i" viewBox="0 0 24 24"><path d="M20 6 9 17l-5-5"/></svg>`;
  const failSvg = `<svg class="i" viewBox="0 0 24 24"><path d="M18 6 6 18M6 6l12 12"/></svg>`;
  box.innerHTML = "";
  for (const c of res.checks) {
    const row = document.createElement("div");
    row.className = `test-row ${c.ok ? "ok" : "fail"}`;
    row.innerHTML = `${c.ok ? okSvg : failSvg}<span class="tn"></span><span class="td"></span>`;
    row.querySelector(".tn").textContent = c.name || "check";
    row.querySelector(".td").textContent = c.detail || (c.ok ? "OK" : "Failed");
    box.appendChild(row);
  }
  box.classList.remove("hidden");
}

/* ---- Actions ---- */

async function loadConfig() {
  const r = await api("GET", "/api/config");
  if (r.ok && r.data) {
    populateForm(r.data);
  } else {
    setFeedback((r.data && r.data.error) || "Failed to load config", "crit");
  }
}

async function onTest() {
  const btn = $("btn-test");
  btn.disabled = true;
  setFeedback("Testing relay connection…");
  try {
    const r = await api("POST", "/api/test", buildPayload());
    if (!r.ok) {
      renderTestResults(null);
      setFeedback((r.data && r.data.error) || `Test failed (HTTP ${r.status})`, "crit");
      return;
    }
    renderTestResults(r.data);
    setFeedback(r.data.ok ? "All connectivity checks passed" : "One or more checks failed", r.data.ok ? "good" : "crit");
  } catch (e) {
    setFeedback(e.message || "Test request failed", "crit");
  } finally {
    btn.disabled = false;
  }
}

async function onSave(ev) {
  ev.preventDefault();
  const btn = $("btn-save");
  btn.disabled = true;
  setFeedback("Saving & connecting…");
  try {
    const r = await api("PUT", "/api/config", buildPayload());
    if (!r.ok) {
      setFeedback((r.data && r.data.error) || `Save failed (HTTP ${r.status})`, "crit");
      return;
    }
    if (r.data && r.data.config) {
      state.hasToken = Boolean(r.data.config.has_token);
      state.hasPassphrase = Boolean(r.data.config.has_passphrase);
      $("f-relay-token").value = "";
      $("f-passphrase").value = "";
      updateSecretHints();
    }
    if (r.data && r.data.status) {
      renderStatus(r.data.status);
    }
    setFeedback("Configuration saved — worker restarted", "good");
  } catch (e) {
    setFeedback(e.message || "Save request failed", "crit");
  } finally {
    btn.disabled = false;
  }
}

async function onReconnect() {
  const btn = $("btn-reconnect");
  btn.disabled = true;
  try {
    const r = await api("POST", "/api/reconnect");
    if (r.ok && r.data && r.data.status) {
      renderStatus(r.data.status);
    }
  } finally {
    btn.disabled = false;
  }
}

async function onCopyOutput() {
  if (!state.lastOutputUrl) return;
  const btn = $("btn-copy-output");
  const label = btn.querySelector("span");
  try {
    await navigator.clipboard.writeText(state.lastOutputUrl);
    label.textContent = "Copied";
    setTimeout(() => { label.textContent = "Copy"; }, 1400);
  } catch {
    const ta = document.createElement("textarea");
    ta.value = state.lastOutputUrl;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    document.execCommand("copy");
    ta.remove();
    label.textContent = "Copied";
    setTimeout(() => { label.textContent = "Copy"; }, 1400);
  }
}

/* ---- Wiring ---- */

$("role-receiver").addEventListener("click", () => setRole("receiver"));
$("role-sender").addEventListener("click", () => setRole("sender"));
$("f-out-mode").addEventListener("change", syncOutputMode);
$("f-in-mode").addEventListener("change", syncInputMode);
$("f-abr-enabled").addEventListener("change", syncAbrInputs);
$("f-wan-mode").addEventListener("change", syncWanMode);
$("btn-add-wan").addEventListener("click", () => addWanRow());

$("btn-test").addEventListener("click", onTest);
$("cfg-form").addEventListener("submit", onSave);
$("btn-reload").addEventListener("click", () => {
  renderTestResults(null);
  setFeedback("");
  loadConfig();
});
$("btn-reconnect").addEventListener("click", onReconnect);
$("btn-copy-output").addEventListener("click", onCopyOutput);

for (const btn of document.querySelectorAll("[data-toggle-secret]")) {
  btn.addEventListener("click", () => {
    const inp = $(btn.getAttribute("data-toggle-secret"));
    if (!inp) return;
    inp.type = inp.type === "password" ? "text" : "password";
  });
}

await Promise.all([loadConfig(), pollStatus()]);
setInterval(pollStatus, 1500);
