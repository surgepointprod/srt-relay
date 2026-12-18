// SRT Relay dashboard: auth, live WebSocket state, routing and views.
import { api, ApiError, setUnauthorizedHandler, esc, icon, setHTML, copyText, has, DASH,
  num, int, prec, unit, dur, clock, dateTime, bytes, kbps, healthClass, HEALTH_LABEL, fecLabel } from "./util.js";
import { Chart } from "./chart.js";

const MAX_SAMPLES = 300;
const $ = (s, r = document) => r.querySelector(s);
const appEl = $("#app");

const S = {
  authEnabled: true, srtVersion: "", info: null,
  streams: [], edges: [], serverT: 0, lastTickAt: 0, loaded: false,
  view: "streams", sel: null, leg: null, win: 60000,
  hist: new Map(), // "<stream>|<connId>" -> {m: Map<t,Sample>, a: Sample[]}
  urls: {}, reveal: {},
  ws: null, wsState: "connecting", retry: 0, retryTimer: 0, closing: false,
  charts: null, detailKey: "", copies: new Map(), copySeq: 0,
};

// ---------- history ----------
function addSamples(stream, conn) {
  if (!conn) return;
  const key = stream + "|" + conn.id;
  let h = S.hist.get(key);
  if (!h) { h = { m: new Map(), a: [] }; S.hist.set(key, h); }
  const list = (conn.history || []).concat(conn.sample ? [conn.sample] : []);
  let dirty = false;
  for (const s of list) if (s && has(s.t) && !h.m.has(s.t)) { h.m.set(s.t, s); dirty = true; }
  if (!dirty) return;
  h.a = [...h.m.values()].sort((x, y) => x.t - y.t);
  if (h.a.length > MAX_SAMPLES) {
    for (const s of h.a.slice(0, h.a.length - MAX_SAMPLES)) h.m.delete(s.t);
    h.a = h.a.slice(-MAX_SAMPLES);
  }
}
function ingestStream(sv) {
  addSamples(sv.name, sv.uplink);
  for (const d of sv.downlinks || []) addSamples(sv.name, d);
}
const histOf = (stream, conn) => (conn ? (S.hist.get(stream + "|" + conn.id) || { a: [] }).a : []);

async function backfill(name) {
  try { ingestStream(await api("GET", "/api/streams/" + encodeURIComponent(name) + "?history=300")); } catch { /* next tick fills in */ }
}

// ---------- copy registry ----------
function copyBtn(text, label = "Copy") {
  const id = "c" + (++S.copySeq);
  S.copies.set(id, text);
  return '<button class="btn sm ghost" data-action="copy" data-id="' + id + '" title="' + esc(label) + '">' + icon("copy") + "</button>";
}

// ---------- toasts & modal ----------
function toast(msg, bad = false) {
  const t = document.createElement("div");
  t.className = "toast" + (bad ? " crit" : "");
  t.textContent = msg;
  $("#toasts").appendChild(t);
  setTimeout(() => t.remove(), bad ? 6000 : 3500);
}
function modal(title, body, foot) {
  closeModal();
  const bg = document.createElement("div");
  bg.className = "modal-bg"; bg.id = "modal";
  bg.innerHTML = '<div class="modal" role="dialog" aria-modal="true" aria-label="' + esc(title) + '"><div class="modal-h"><h3>' + esc(title) +
    '</h3><button class="btn icon ghost" data-action="close-modal" title="Close">' + icon("x") + '</button></div><div class="modal-b">' + body +
    '</div><div class="modal-f">' + foot + "</div></div>";
  bg.addEventListener("mousedown", (e) => { if (e.target === bg) closeModal(); });
  document.body.appendChild(bg);
  const f = bg.querySelector("input,select,button.primary");
  if (f) f.focus();
  return bg;
}
let edgeLogsTimer = 0;
function closeModal() {
  if (edgeLogsTimer) { clearInterval(edgeLogsTimer); edgeLogsTimer = 0; }
  const m = $("#modal"); if (m) m.remove();
}

// ---------- auth ----------
function showLogin(msg = "") {
  stopWS();
  S.loaded = false;
  closeModal();
  appEl.innerHTML = '<div class="login"><div class="login-card"><h1>' + icon("logo") + 'SRT Relay</h1>' +
    '<form id="login-form" autocomplete="on"><label class="f">Password<input type="password" name="password" id="pw" autocomplete="current-password" required></label>' +
    '<div class="err" id="login-err">' + esc(msg) + '</div><button class="btn primary" type="submit" id="login-btn">Sign in</button></form>' +
    '<div class="login-foot"><span>' + (S.srtVersion ? "libsrt " + esc(S.srtVersion) : "") + "</span></div></div></div>";
  $("#pw").focus();
  $("#login-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    const btn = $("#login-btn"), err = $("#login-err");
    btn.disabled = true; err.textContent = "";
    try {
      await api("POST", "/api/login", { password: $("#pw").value });
      startApp();
    } catch (x) {
      err.textContent = x.status === 401 ? "Wrong password" : x.message;
      btn.disabled = false;
      $("#pw").select();
    }
  });
}
async function logout() {
  S.closing = true;
  try { await api("POST", "/api/logout"); } catch { /* cookie cleared either way */ }
  S.hist.clear(); S.urls = {}; S.reveal = {};
  showLogin();
}
setUnauthorizedHandler(() => { if (S.loaded) showLogin("Session expired. Sign in again."); });

// ---------- WebSocket ----------
function stopWS() {
  clearTimeout(S.retryTimer);
  if (S.ws) { S.ws.onclose = null; S.ws.close(); S.ws = null; }
}
function connectWS() {
  stopWS();
  S.closing = false;
  S.wsState = S.retry ? "reconnecting" : "connecting";
  renderConn();
  const ws = new WebSocket((location.protocol === "https:" ? "wss://" : "ws://") + location.host + "/api/ws");
  S.ws = ws;
  let first = true;
  ws.onmessage = (ev) => {
    let m; try { m = JSON.parse(ev.data); } catch { return; }
    if (m.type !== "tick") return;
    const wasRetry = S.retry > 0;
    S.retry = 0; S.wsState = "live";
    onTick(m);
    if (first) { first = false; if (wasRetry) for (const s of m.streams) backfill(s.name); }
  };
  ws.onclose = async () => {
    S.ws = null;
    if (S.closing) return;
    S.wsState = "reconnecting"; renderConn();
    try {
      const s = await api("GET", "/api/session");
      if (s.auth_enabled && !s.authenticated) { showLogin("Session expired. Sign in again."); return; }
    } catch { /* relay down: keep retrying */ }
    const delay = Math.min(15000, 1000 * Math.pow(2, S.retry++));
    S.retryTimer = setTimeout(connectWS, delay);
  };
}
const known = new Set();
function onTick(m) {
  S.serverT = m.t; S.lastTickAt = Date.now();
  S.streams = m.streams || []; S.edges = m.edges || [];
  for (const s of S.streams) {
    ingestStream(s);
    if (!known.has(s.name)) { known.add(s.name); backfill(s.name); }
  }
  renderConn();
  renderCounts();
  update();
}
setInterval(() => {
  if (S.loaded && S.wsState === "live" && Date.now() - S.lastTickAt > 4000) { S.wsState = "stale"; renderConn(); }
}, 1000);

// ---------- app shell ----------
async function startApp() {
  S.loaded = true;
  appEl.innerHTML = '<header class="top"><div class="brand">' + icon("logo") + '<span>SRT Relay</span></div>' +
    '<nav class="tabs">' +
    '<button class="tab" data-action="tab" data-v="streams">' + icon("stream") + 'Streams <span class="cnt" id="cnt-streams"></span></button>' +
    '<button class="tab" data-action="tab" data-v="optimizer">' + icon("gauge") + 'Optimizer</button>' +
    '<button class="tab" data-action="tab" data-v="edges">' + icon("edge") + 'Edges <span class="cnt" id="cnt-edges"></span></button>' +
    '</nav><div class="top-r"><div class="conn" id="conn"></div>' +
    (S.authEnabled ? '<button class="btn sm ghost" data-action="logout" title="Sign out">' + icon("logout") + '<span class="lt">Sign out</span></button>' : "") +
    '</div></header><main class="page" id="page"></main>';
  try { S.info = await api("GET", "/api/info"); } catch (e) { if (e.status === 401) return; }
  try {
    const [st, ed] = await Promise.all([api("GET", "/api/streams"), api("GET", "/api/edges")]);
    if (!S.lastTickAt) { S.streams = st || []; S.edges = ed || []; }
  } catch (e) { if (e.status === 401) return; }
  route();
  connectWS();
}
function renderConn() {
  const el = $("#conn"); if (!el) return;
  const m = { live: ["good", "Live"], stale: ["warn", "No data"], reconnecting: ["warn", "Reconnecting"], connecting: ["idle", "Connecting"] }[S.wsState] || ["idle", S.wsState];
  const t = S.wsState === "live" && S.serverT ? " \u00b7 " + clock(S.serverT) : "";
  setHTML(el, '<span class="dot ' + m[0] + '"></span><span>' + m[1] + '<span class="lt num">' + t + "</span></span>");
}
function renderCounts() {
  const a = $("#cnt-streams"), b = $("#cnt-edges");
  if (a) a.textContent = S.streams.length;
  if (b) b.textContent = S.edges.filter((e) => e.online).length + "/" + S.edges.length;
}
function route() {
  const h = location.hash.replace(/^#\/?/, "").split("/");
  S.view = ["streams", "optimizer", "edges"].includes(h[0]) ? h[0] : "streams";
  if (S.view === "streams" && h[1]) S.sel = decodeURIComponent(h[1]);
  for (const t of document.querySelectorAll(".tab")) t.classList.toggle("on", t.dataset.v === S.view);
  const page = $("#page"); if (!page) return;
  S.detailKey = ""; S.charts = null;
  page.innerHTML = S.view === "streams" ? '<div class="streams"><div class="panel"><div class="panel-h"><h2>Streams</h2><div class="sp"><button class="btn sm" data-action="new-stream">' + icon("plus") + 'New stream</button></div></div><div class="slist" id="slist"></div></div><div class="detail" id="detail"></div></div>'
    : S.view === "optimizer" ? '<div class="opt" id="opt"></div>' : '<div id="edges-wrap"></div>';
  update();
}
window.addEventListener("hashchange", () => { if (S.loaded) route(); });
function go(view, sel) {
  const h = "#/" + view + (sel ? "/" + encodeURIComponent(sel) : "");
  if (location.hash !== h) location.hash = h; else route();
}
function update() {
  if (!S.loaded) return;
  S.copies.clear();
  if (S.view === "streams") updateStreams();
  else if (S.view === "optimizer") updateOptimizer();
  else updateEdges();
}

// ---------- helpers on data ----------
const presetName = (id) => {
  if (!id) return DASH;
  if (id === "custom") return "Custom";
  const p = (S.info?.presets || []).find((x) => x.id === id);
  return p ? p.name : id;
};
const healthBadge = (h, txt) => '<span class="badge ' + healthClass(h) + '"><span class="dot ' + healthClass(h) + '"></span>' + esc(txt || HEALTH_LABEL[healthClass(h)]) + "</span>";
function senderEdge(sv) {
  const c = S.edges.filter((e) => e.role === "sender" && e.stream === sv.name);
  return c.find((e) => sv.uplink && e.id === sv.uplink.user) || c[0] || null;
}
const edgeById = (id) => S.edges.find((e) => e.id === id) || null;
const connLabel = (c) => (c.leg === "uplink" ? "Uplink" : "Downlink");

// ---------- streams view ----------
function updateStreams() {
  const list = $("#slist"), detail = $("#detail");
  if (!list) return;
  if (!S.streams.find((s) => s.name === S.sel)) S.sel = S.streams[0]?.name || null;
  setHTML(list, S.streams.length ? S.streams.map((s) => {
    const up = s.uplink, smp = up?.sample;
    return '<button class="srow' + (s.name === S.sel ? " on" : "") + '" data-action="sel-stream" data-name="' + esc(s.name) + '">' +
      '<span class="dot ' + healthClass(s.health) + '" title="' + HEALTH_LABEL[healthClass(s.health)] + '"></span><span class="nm">' + esc(s.name) + "</span>" +
      '<span class="rt num">' + (smp ? num(smp.bitrate_mbps, 2) + " Mbps" : "") + "</span>" +
      '<span class="sub">' + (up ? "<span>" + esc(up.user || up.peer) + (up.group ? " \u00b7 " + esc(up.group) : "") + "</span>" : "<span>No publisher</span>") +
      "<span>" + s.downlinks.length + " sub" + (s.downlinks.length === 1 ? "" : "s") + "</span>" +
      (s.encrypted ? '<span title="Encrypted">' + icon("lock") + "</span>" : "") + "</span></button>";
  }).join("") : '<div class="empty">No streams</div>');

  const sv = S.streams.find((s) => s.name === S.sel);
  if (!sv) { S.detailKey = ""; S.charts = null; setHTML(detail, '<div class="panel"><div class="empty">Create a stream to get started.</div></div>'); return; }
  const legs = (sv.uplink ? [sv.uplink] : []).concat(sv.downlinks || []);
  if (!legs.find((c) => c.id === S.leg)) S.leg = legs[0]?.id ?? null;
  const key = sv.name;
  if (S.detailKey !== key) {
    S.detailKey = key;
    detail._h = null;
    detail.innerHTML = '<div class="dh" id="d-head"></div><div class="kv" id="d-kv"></div>' +
      '<div class="panel"><div class="panel-h"><h3>Connections</h3><div class="sp legs" id="d-legs"></div></div><div id="d-leg"></div></div>' +
      '<div class="charts" id="d-charts"></div><div id="d-members"></div>' +
      '<div class="panel"><div class="panel-h"><h3>Latency breakdown</h3><div class="sp"><span class="muted" style="font-size:12px" title="SRT transport only: excludes encode, decode, capture and display. RTT/2 is an estimate; SRT does not measure one-way delay.">SRT transport, per subscriber</span></div></div><div class="panel-b" id="d-lat"></div></div>' +
      '<div class="panel"><div class="panel-h"><h3>Device URLs</h3><div class="sp" id="d-urls-act"></div></div><div class="panel-b" id="d-urls"></div></div>';
    buildCharts();
    loadUrls(sv.name);
  }
  setHTML($("#d-head"), "<h2>" + esc(sv.name) + "</h2>" + healthBadge(sv.health) +
    '<span class="badge">' + icon(sv.encrypted ? "lock" : "unlock") + (sv.encrypted ? "AES" : "Unencrypted") + "</span>" +
    '<div class="sp"><button class="btn sm" data-action="go-opt">' + icon("gauge") + 'Optimizer</button><button class="btn sm danger" data-action="del-stream" data-name="' + esc(sv.name) + '">' + icon("trash") + "Delete</button></div>");
  setHTML($("#d-kv"), [
    ["Profile", esc(presetName(sv.profile))],
    ["Latency", sv.latency_ms ? unit(sv.latency_ms, "ms", 0) : '<span title="Stream uses its profile latency">Profile</span>'],
    ["Publisher", sv.uplink ? esc(sv.uplink.user || sv.uplink.peer) : '<span class="muted">None</span>'],
    ["Subscribers", int(sv.downlinks.length)],
    ["Publishes", int(sv.publish_count) + '<small title="Reconnects">' + (sv.reconnects ? " \u00b7 " + int(sv.reconnects) + " reconnect" + (sv.reconnects === 1 ? "" : "s") : "") + "</small>"],
    ["Forwarded", int(sv.forwarded_pkts) + "<small>pkts</small>"],
    ["Relay transit", sv.publish_count ? unit(sv.relay_transit_us, "\u00b5s", 1) : DASH],
    ["Fixed ports", has(sv.publish_port) || has(sv.play_port) ? (has(sv.publish_port) ? "pub " + sv.publish_port : "") + (has(sv.play_port) ? " \u00b7 play " + sv.play_port : "") : '<span class="muted">Stream ID</span>'],
    ["Created", esc(dateTime(sv.created_at))],
  ].map(([k, v]) => '<div><div class="lbl">' + k + '</div><div class="v">' + v + "</div></div>").join(""));

  setHTML($("#d-legs"), legs.map((c) => '<button class="leg' + (c.id === S.leg ? " on" : "") + '" data-action="sel-leg" data-id="' + c.id + '"><span class="dot ' + healthClass(c.analysis?.health) + '"></span>' + connLabel(c) + " <b>" + esc(c.user || c.peer) + "</b></button>").join(""));
  const c = legs.find((l) => l.id === S.leg);
  setHTML($("#d-leg"), c ? legHTML(c) : '<div class="empty">' + (sv.publish_count ? "Publisher disconnected" : "Nothing publishing yet") + "</div>");
  updateCharts(sv, c);
  setHTML($("#d-members"), c && c.members && c.members.length ? membersHTML(c) : "");
  setHTML($("#d-lat"), latencyHTML(sv));
  renderUrls(sv.name);
}

function legHTML(c) {
  const s = c.sample, t = c.totals || {};
  const cell = (k, v, tip) => '<div' + (tip ? ' title="' + esc(tip) + '"' : "") + '><div class="lbl">' + k + '</div><div class="v">' + v + "</div></div>";
  return '<div class="kv" style="border:0;border-radius:0">' +
    cell("Peer", '<span class="mono">' + esc(c.peer) + "</span>") +
    cell("Group", c.group ? esc(c.group) + "<small>" + c.members.length + " links</small>" : "Single") +
    cell("Latency", unit(c.latency_ms, "ms", 0), "Negotiated TSBPD latency") +
    cell("FEC", '<span class="mono">' + esc(fecLabel(c.fec)) + "</span>", c.fec || "No packet filter negotiated") +
    cell("Uptime", dur(c.uptime_s)) +
    cell("libsrt", esc(c.peer_version || DASH)) +
    cell("RTT", s ? unit(s.rtt_ms, "ms", 1) : DASH) +
    cell("RTT \u03c3", s ? unit(s.rtt_var_ms, "ms", 1) : DASH, "Std-dev of RTT over the last 10 samples") +
    cell("Bitrate", s ? unit(s.bitrate_mbps, "Mbps", 2) : DASH) +
    cell("Est. bandwidth", s ? unit(s.est_bw_mbps, "Mbps", 0) : DASH, "libsrt link capacity estimate") +
    cell("Loss", s ? '<span class="' + (s.loss_pct >= 1 ? "c-warn" : "") + '">' + unit(s.loss_pct, "%", 2) + "</span>" : DASH) +
    cell("Buffer", s ? unit(s.buffer_ms, "ms", 0) : DASH, c.leg === "uplink" ? "Receive buffer" : "Send buffer") +
    cell("Lost / s", s ? int(s.lost_pkts) : DASH) +
    cell("Retrans / s", s ? int(s.retrans_pkts) : DASH) +
    cell("Drops / s", s ? '<span class="' + (s.drop_pkts > 0 ? "c-crit" : "") + '">' + int(s.drop_pkts) + "</span>" : DASH, "Too late, lost for good") +
    cell("FEC rec. / s", s ? int(s.fec_recovered) : DASH) +
    cell("Total lost", int(t.lost)) +
    cell("Total retrans", int(t.retrans)) +
    cell("Total dropped", '<span class="' + (t.dropped > 0 ? "c-crit" : "") + '">' + int(t.dropped) + "</span>") +
    cell("Total FEC rec.", int(t.fec_recovered)) +
    cell("Data", bytes(t.bytes)) +
    (c.leg === "downlink" ? cell("Queue drops", '<span class="' + (c.queue_drops > 0 ? "c-warn" : "") + '">' + int(c.queue_drops) + "</span>", "Sends refused because the subscriber send buffer was full") : "") +
    (t.undecrypt ? cell("Undecryptable", '<span class="c-crit">' + int(t.undecrypt) + "</span>", "Passphrase mismatch") : "") +
    "</div>";
}

const CH = [
  { id: "rtt", title: "RTT", unit: "ms", digits: 1, series: [{ key: "rtt_ms", label: "RTT", color: "#e8eaed" }] },
  { id: "loss", title: "Loss & recovery", unit: "pkts/s", digits: 0, series: [
    { key: "lost_pkts", label: "Lost", color: "#e8eaed" },
    { key: "retrans_pkts", label: "Retransmits", color: "#8d949d", dash: "4 3" },
    { key: "fec_recovered", label: "FEC recovered", color: "#b9bfc6", dash: "1.5 2.5", width: 2 },
    { key: "drop_pkts", label: "Dropped", color: "#f2554a" }] },
  { id: "rate", title: "Bitrate", unit: "Mbps", digits: 2, series: [{ key: "bitrate_mbps", label: "Bitrate", color: "#e8eaed" }] },
  { id: "buf", title: "Buffer", unit: "ms", digits: 0, series: [
    { key: "buffer_ms", label: "Buffer", color: "#e8eaed" },
    { key: "latency_ms", label: "Latency", color: "#6f7781", dash: "4 3" }] },
];
function buildCharts() {
  const el = $("#d-charts");
  el.innerHTML = CH.map((c) => '<div class="panel chart-p"><div class="panel-h"><h3>' + c.title + ' <span class="muted" style="font-weight:400">' + c.unit + '</span></h3><div class="sp legend">' +
    (c.series.length > 1 ? c.series.map((s) => '<span><i style="border-top-color:' + s.color + (s.dash ? ";border-top-style:dashed" : "") + '"></i>' + s.label + "</span>").join("") : "") +
    (c.id === "rtt" ? '<div class="win"><button data-action="win" data-w="60000">1m</button><button data-action="win" data-w="300000">5m</button></div>' : "") +
    '</div></div><div class="chart" id="ch-' + c.id + '"></div></div>').join("");
  S.charts = CH.map((c) => new Chart($("#ch-" + c.id), c));
}
function updateCharts(sv, c) {
  if (!S.charts) return;
  for (const b of document.querySelectorAll(".win button")) b.classList.toggle("on", Number(b.dataset.w) === S.win);
  const h = histOf(sv.name, c);
  const now = Math.max(S.serverT || 0, h.length ? h[h.length - 1].t : 0);
  for (const ch of S.charts) ch.update(h, S.win, now);
}
window.addEventListener("resize", () => { if (S.charts) for (const c of S.charts) c.draw(); });

function membersHTML(c) {
  const st = (m) => ({ running: "good", idle: "idle", pending: "warn", broken: "crit" }[m] || "idle");
  return '<div class="panel"><div class="panel-h"><h3>Group members</h3><div class="sp"><span class="badge">' + esc(c.group) + "</span></div></div>" +
    '<div class="tw"><table class="t"><thead><tr><th>Member</th><th>Peer</th><th>Socket</th><th>State</th><th class="r">Weight</th><th>Traffic</th><th class="r">RTT ms</th><th class="r">Mbps</th><th class="r">Loss %</th><th class="r">Buffer ms</th></tr></thead><tbody>' +
    c.members.map((m) => {
      const s = m.sample;
      return '<tr><td class="mono">' + m.id + '</td><td class="mono">' + esc(m.peer) + "</td><td>" + esc(m.sock_state) + "</td><td>" + healthBadge(st(m.member_state), m.member_state) +
        '</td><td class="r">' + int(m.weight) + "</td><td>" + (m.active ? '<span class="c-good">Active</span>' : '<span class="muted">Standby</span>') +
        '</td><td class="r">' + (s ? num(s.rtt_ms, 1) : DASH) + '</td><td class="r">' + (s ? num(s.bitrate_mbps, 2) : DASH) + '</td><td class="r">' + (s ? num(s.loss_pct, 2) : DASH) +
        '</td><td class="r">' + (s ? int(s.buffer_ms) : DASH) + "</td></tr>";
    }).join("") + "</tbody></table></div></div>";
}

function latencyHTML(sv) {
  if (!sv.uplink) return '<div class="empty">No publisher connected</div>';
  if (!sv.downlinks || !sv.downlinks.length) return '<div class="empty">No subscribers connected</div>';
  if (!sv.latency_paths || !sv.latency_paths.length) return '<div class="empty">No latency data yet</div>';
  return '<div class="lat">' + sv.latency_paths.map((p) => {
    const parts = [
      ["Uplink latency", p.uplink_latency_ms, "Negotiated TSBPD latency of the publisher leg"],
      ["Uplink RTT/2", has(p.uplink_rtt_ms) ? p.uplink_rtt_ms / 2 : null, "Estimate: publisher RTT " + num(p.uplink_rtt_ms, 1) + " ms / 2"],
      ["Relay transit", p.relay_transit_ms, "Measured relay forwarding time"],
      ["Downlink latency", p.downlink_latency_ms, "Negotiated TSBPD latency of this subscriber"],
      ["Downlink RTT/2", has(p.downlink_rtt_ms) ? p.downlink_rtt_ms / 2 : null, "Estimate: subscriber RTT " + num(p.downlink_rtt_ms, 1) + " ms / 2"],
    ];
    const sum = parts.reduce((a, x) => a + (x[1] || 0), 0) || 1;
    return '<div class="lat-row"><div class="lat-name">' + esc(p.subscriber || "#" + p.subscriber_id) + ' <span class="dim mono">#' + p.subscriber_id + "</span></div>" +
      '<div class="lat-total" title="uplink latency + uplink RTT/2 + relay transit + downlink latency + downlink RTT/2"><div class="lbl">Total</div><div class="n num">' + num(p.total_ms, 1) + "<small>ms</small></div></div>" +
      '<div style="grid-column:1;display:flex;flex-direction:column;gap:10px"><div class="bar">' +
      parts.map((x, i) => '<span class="s' + i + '" style="flex:' + Math.max(0.004, (x[1] || 0) / sum) + '" title="' + esc(x[0]) + ": " + prec(x[1]) + ' ms"></span>').join("") + "</div>" +
      '<div class="lat-cells">' + parts.map((x, i) => '<div title="' + esc(x[2]) + '"><span class="k"><i class="bar-k" style="background:' + ["#d9dde2", "#9aa1aa", "#e8eaed", "#6f7781", "#4b525b"][i] + '"></i>' + esc(x[0]) + (i === 1 || i === 4 ? " est." : "") + '</span><span class="v num">' + prec(x[1]) + "<small>ms</small></span></div>").join("") + "</div></div></div>";
  }).join("") + "</div>";
}

// ---------- device URLs ----------
async function loadUrls(name) {
  S.urls[name] = { loading: true };
  try { S.urls[name] = { data: await api("GET", "/api/streams/" + encodeURIComponent(name) + "/urls") }; }
  catch (e) { S.urls[name] = { err: e.message }; }
  if (S.sel === name) renderUrls(name);
}
const maskPass = (s, pass) => (pass ? s.split(pass).join("\u2022".repeat(8)) : s);
function renderUrls(name) {
  const box = $("#d-urls"), act = $("#d-urls-act");
  if (!box) return;
  const u = S.urls[name] || {};
  const rev = !!S.reveal[name];
  const pass = (u.data || []).map((d) => d.fields && d.fields.Passphrase).find(Boolean) || "";
  setHTML(act, pass ? '<button class="btn sm ghost" data-action="reveal" data-name="' + esc(name) + '">' + icon(rev ? "eyeOff" : "eye") + (rev ? "Hide" : "Show") + " passphrase</button>" : "");
  if (u.loading) return setHTML(box, '<div class="muted">Loading</div>');
  if (u.err) return setHTML(box, '<div class="err">' + esc(u.err) + "</div>");
  const shown = (s) => esc(rev ? s : maskPass(s, pass));
  setHTML(box, '<div class="urls">' + (u.data || []).map((d) => {
    const f = d.fields || {};
    return '<div class="ucard"><div class="ucard-h"><b>' + esc(d.device) + '</b><span class="badge">' + esc(d.role) + "</span></div>" +
      '<div class="urlbox"><code title="' + shown(d.url) + '">' + shown(d.url) + "</code>" + copyBtn(d.url, "Copy URL") + "</div>" +
      '<div class="fields">' + Object.keys(f).map((k) => '<div class="fk">' + esc(k) + '</div><div><span class="fv">' + (k === "Passphrase" && !rev ? "\u2022".repeat(8) : esc(f[k])) + '</span></div><div class="fc">' + copyBtn(f[k], "Copy " + k) + "</div>").join("") + "</div>" +
      (d.snippet ? '<details class="snip"><summary>' + icon("chev") + 'Edge config JSON<span style="margin-left:auto">' + copyBtn(d.snippet, "Copy JSON") + "</span></summary><pre>" + shown(d.snippet) + "</pre></details>" : "") +
      "</div>";
  }).join("") + "</div>");
}

// ---------- optimizer view ----------
function updateOptimizer() {
  const el = $("#opt"); if (!el) return;
  if (!S.streams.length) return setHTML(el, '<div class="panel"><div class="empty">No streams</div></div>');
  const presets = S.info?.presets || [];
  setHTML(el, S.streams.map((sv) => {
    const edge = senderEdge(sv);
    const rec = sv.uplink?.analysis?.recommendation;
    const active = edge ? edge.desired?.preset || edge.config?.preset : null;
    const legs = (sv.uplink ? [sv.uplink] : []).concat(sv.downlinks || []);
    const profOpts = presets.map((p) => '<option value="' + esc(p.id) + '"' + (p.id === sv.profile ? " selected" : "") + ">" + esc(p.name) + "</option>").join("") +
      (sv.profile === "custom" || !presets.find((p) => p.id === sv.profile) ? '<option value="' + esc(sv.profile) + '" selected>' + esc(presetName(sv.profile)) + "</option>" : "");
    return '<section class="opt-s"><div class="opt-sh"><h2>' + esc(sv.name) + "</h2>" + healthBadge(sv.health) +
      '<div class="sp"><label class="muted" style="font-size:12px;display:flex;gap:8px;align-items:center" title="Profile used for analysis and recommendations">Profile <select data-action="set-profile" data-name="' + esc(sv.name) + '">' + profOpts + "</select></label>" +
      '<span class="muted" style="font-size:12px">Sender edge <b class="mono" style="color:var(--text)">' + (edge ? esc(edge.id) : DASH) + "</b></span></div></div>" +
      '<div class="presets">' + presets.map((p) => {
        const isRec = rec && rec.preset === p.id, isAct = active === p.id;
        return '<div class="preset' + (isRec ? " rec" : "") + '"><div class="ph"><b>' + esc(p.name) + "</b>" +
          (p.id === S.info.default_profile ? '<span class="badge">Default</span>' : "") + (isRec ? '<span class="badge warn">Recommended</span>' : "") + (isAct ? '<span class="badge good">Active</span>' : "") + "</div>" +
          "<dl><dt>Latency</dt><dd>" + int(p.latency_ms) + " ms</dd><dt>FEC</dt><dd" + (p.fec ? ' title="' + esc(p.fec) + '"' : "") + ">" + (p.fec ? fecShort(p.fec) + " \u00b7 " + num(p.fec_overhead_pct, 1) + "%" : "Off \u00b7 ARQ only") + "</dd>" +
          "<dt>Overhead BW</dt><dd>" + int(p.oheadbw_pct) + "%</dd><dt>ABR</dt><dd>" + (p.abr?.enabled ? int(p.abr.min_kbps) + "\u2013" + int(p.abr.max_kbps) + " kbps" : "Off") + "</dd><dt>Multi-WAN</dt><dd>" + esc(p.multi_wan) + "</dd></dl>" +
          '<button class="btn sm' + (isRec ? " primary" : "") + '" data-action="apply-preset" data-stream="' + esc(sv.name) + '" data-preset="' + esc(p.id) + '"' + (edge ? "" : ' disabled title="No sender edge reporting for this stream"') + ">Apply</button></div>";
      }).join("") + "</div>" +
      (legs.length ? '<div class="legcards">' + legs.map((c) => legCard(sv, c)).join("") + "</div>" : '<div class="panel"><div class="empty">No connections</div></div>') + "</section>";
  }).join(""));
}
function fecShort(f) {
  const m = {}; for (const kv of f.split(",").slice(1)) { const [k, v] = kv.split(":"); m[k] = v; }
  return (m.cols && m.rows ? m.cols + "\u00d7" + m.rows : "FEC") + (m.arq ? " " + m.arq : "");
}
function legCard(sv, c) {
  const a = c.analysis || {}, m = a.metrics || {}, r = a.recommendation;
  const h = healthClass(a.health);
  const edge = c.leg === "uplink" ? senderEdge(sv) : edgeById(c.user);
  const cfg = edge?.config;
  const metric = (k, v, tip) => '<div' + (tip ? ' title="' + esc(tip) + '"' : "") + '><div class="k">' + k + '</div><div class="v num">' + v + "</div></div>";
  let cmp = "";
  if (r) {
    const rows = [
      ["Latency", unit(m.latency_ms, "ms", 0), unit(r.latency_ms, "ms", 0), m.latency_ms !== r.latency_ms],
      ["FEC", '<span class="mono">' + esc(fecLabel(a.current_fec)) + "</span>", '<span class="mono">' + esc(fecLabel(r.fec)) + "</span>", (a.current_fec || "") !== (r.fec || "")],
      ["FEC overhead", DASH, r.fec ? num(r.fec_overhead_pct, 1) + "%" + (r.fec_recovery_ms ? ' <span class="muted">\u00b7 ' + num(r.fec_recovery_ms, 1) + " ms recovery</span>" : "") : "0%", false],
      ["Overhead BW", cfg ? int(cfg.oheadbw_pct) + "%" : DASH, int(r.oheadbw_pct) + "%", cfg && cfg.oheadbw_pct !== r.oheadbw_pct],
      ["Max bitrate", cfg?.abr?.enabled ? kbps(cfg.abr.max_kbps) : DASH, kbps(r.max_bitrate_kbps), false],
      ["Multi-WAN", cfg ? esc(cfg.multi_wan) : DASH, esc(r.multi_wan), cfg && cfg.multi_wan !== r.multi_wan],
      ["Preset", cfg ? esc(presetName(cfg.preset)) : DASH, esc(presetName(r.preset)), cfg && cfg.preset !== r.preset],
    ];
    cmp = '<div class="tw"><table class="t cmp wrapcells"><thead><tr><th></th><th>Current</th><th>Recommended</th></tr></thead><tbody>' +
      rows.map((x) => "<tr><td class=\"muted\">" + x[0] + "</td><td>" + x[1] + '</td><td class="' + (x[3] ? "diff" : "") + '">' + x[2] + "</td></tr>").join("") + "</tbody></table></div>" +
      (r.reasons?.length ? '<ul class="reasons">' + r.reasons.map((x) => "<li>" + esc(x) + "</li>").join("") + "</ul>" : "");
  }
  return '<div class="panel legcard"><div class="panel-h"><h3>' + connLabel(c) + ' <span class="muted" style="font-weight:400">' + esc(c.user || c.peer) + "</span></h3>" +
    '<div class="sp">' + (c.group ? '<span class="badge">' + esc(c.group) + "</span>" : "") + healthBadge(a.health) + "</div></div>" +
    '<div class="panel-b"><div class="grade"><div class="g c-' + h + '">' + (a.grade ? esc(a.grade) : DASH) + '</div><div class="sc num">' + (a.grade ? int(a.score) + " / 100" : "No samples") +
    '</div><div class="sc num">' + int(m.samples) + " s window</div></div><div style=\"min-width:0\">" +
    (a.issues?.length ? '<div class="issues">' + a.issues.map((i) => '<div class="issue" data-code="' + esc(i.code) + '"><span class="dot sv ' + healthClass(i.severity) + '"></span><b>' + esc(i.title) + "</b><span>" + esc(i.detail) + "</span></div>").join("") + "</div>" : a.grade ? '<div class="issues"><div class="issue"><span class="dot sv good"></span><b>No issues detected</b><span></span></div></div>' : "") +
    '<div class="mgrid">' +
    metric("RTT avg", unit(m.rtt_avg_ms, "ms", 1)) + metric("RTT min", unit(m.rtt_min_ms, "ms", 1)) + metric("RTT p95", unit(m.rtt_p95_ms, "ms", 1)) + metric("Jitter", unit(m.jitter_ms, "ms", 1)) +
    metric("Loss avg", unit(m.loss_avg_pct, "%", 2)) + metric("Loss peak", unit(m.loss_peak_pct, "%", 2)) + metric("Burst s", int(m.burst_seconds), "Seconds with loss >= " + (S.info?.thresholds?.burst_loss_pct ?? 3) + "%") + metric("RTT spikes", int(m.rtt_spikes), "> " + (S.info?.thresholds?.rtt_spike_ms ?? 60) + " ms over min") +
    metric("Retrans", int(m.retrans)) + metric("Drops", int(m.drops)) + metric("FEC rec.", int(m.fec_recovered)) + metric("Bitrate", unit(m.bitrate_avg_mbps, "Mbps", 2)) +
    metric("Est. BW", unit(m.bandwidth_avg_mbps, "Mbps", 0)) + metric("Headroom", unit(m.headroom_pct, "%", 1)) + metric("Buffer", has(m.buffer_min_ms) ? int(m.buffer_min_ms) + "\u2013" + int(m.buffer_max_ms) + "<small>ms</small>" : DASH) + metric("Pkt rate", unit(m.pkt_rate, "/s", 0)) +
    "</div></div>" + (cmp ? '<div class="cmpw">' + cmp + "</div>" : "") + "</div></div>";
}

// ---------- edges view ----------
function updateEdges() {
  const el = $("#edges-wrap"); if (!el) return;
  if (!S.edges.length) return setHTML(el, '<div class="panel"><div class="empty">No edge agents have reported yet</div></div>');
  const sorted = [...S.edges].sort((a, b) => (a.role === b.role ? a.id.localeCompare(b.id) : a.role === "sender" ? -1 : 1));
  setHTML(el, '<div class="edges">' + sorted.map(edgeCard).join("") + "</div>");
}
const pctMeter = (v, warn = 75, crit = 90) => (has(v) ? '<div class="meter"><span class="' + (v >= crit ? "crit" : v >= warn ? "warn" : "") + '" style="width:' + Math.min(100, v) + '%"></span></div>' : "");
function rows(list) {
  return '<div class="rows">' + list.filter(Boolean).map(([k, v, tip]) => '<div class="k">' + k + '</div><div class="v"' + (tip ? ' title="' + esc(tip) + '"' : "") + ">" + v + "</div>").join("") + "</div>";
}
function subp(title, right, body) {
  return '<div class="subp"><div class="subp-h">' + title + '<div class="sp">' + (right || "") + "</div></div>" + body + "</div>";
}
function edgeStateBadge(state, online) {
  if (!online) return healthBadge("idle", "offline");
  const map = { connected: "good", connecting: "warn", degraded: "warn", error: "crit", disabled: "idle", unconfigured: "idle" };
  return healthBadge(map[state] || "idle", state || "online");
}
function edgeRevBadge(e) {
  const appRev = Number(e.applied_config_rev ?? e.config_rev ?? 0);
  const pendRev = Number(e.pending_config_rev ?? 0);
  if (pendRev > appRev) {
    return '<span class="badge warn" title="Waiting for edge heartbeat to apply desired config">Syncing (rev ' + int(pendRev) + ")…</span>";
  }
  if (appRev > 0) {
    return '<span class="badge good" title="Running remote config revision">rev ' + int(appRev) + " synced</span>";
  }
  const cfg = e.config || {}, des = e.desired || {};
  if (e.pending) return '<span class="badge warn" title="Edge has not applied the desired config yet">Pending v' + int(des.version) + "</span>";
  if (cfg.version) return '<span class="badge">Config v' + int(cfg.version) + "</span>";
  return '<span class="badge">rev 0</span>';
}
function edgeChannelCard(edgeId, ch, online) {
  const srt = ch.srt || {}, s = online ? srt.sample : null;
  const chState = !ch.enabled ? "disabled" : (ch.state || (srt.connected ? "connected" : "connecting"));
  const badge = edgeStateBadge(chState, online);
  const rtt = s ? num(s.rtt_ms, 1) + "<small>ms</small>" : DASH;
  const mbps = s ? num(s.bitrate_mbps, 2) + "<small>Mbps</small>" : DASH;
  const loss = s ? '<span class="' + (s.loss_pct >= 1 ? "c-warn" : "") + '">' + num(s.loss_pct, 2) + "<small>%</small></span>" : DASH;
  const buf = s ? int(s.buffer_ms) + " / " + int(srt.latency_ms || ch.latency_ms) + "<small>ms</small>" : DASH;
  const links = int(srt.wan_links || 1);
  const recon = int(srt.reconnects || 0);
  const outHtml = ch.output_url
    ? '<div class="ech-out"><span class="badge">' + esc((ch.output_mode || "srt").toUpperCase()) + '</span><code title="' + esc(ch.output_url) + '">' + esc(ch.output_url) + "</code>" + copyBtn(ch.output_url, "Copy output URL") + "</div>"
    : "";
  const errTxt = ch.last_error || (srt.last_error && !srt.connected ? srt.last_error : "");
  const errHtml = errTxt ? '<div class="ech-err">' + esc(errTxt) + "</div>" : "";
  return '<div class="ech-card' + (ch.enabled ? "" : " disabled") + '" data-ech-id="' + esc(ch.id) + '">' +
    '<div class="ech-head"><div class="ech-ident">' + badge +
    '<span class="ech-name">' + esc(ch.name || ch.id) + '</span>' +
    '<span class="mono muted">' + esc(ch.id) + '</span>' +
    '<span class="badge">' + esc((ch.role || "receiver").toUpperCase()) + '</span>' +
    '<span class="badge mono">' + esc(ch.stream || DASH) + '</span>' +
    '<span class="badge mono">' + esc(ch.profile || "balanced") + " · " + int(ch.latency_ms || srt.latency_ms || 0) + " ms</span>" +
    '</div><div class="sp">' +
    '<button class="btn sm" data-action="edge-ch-reconnect" data-id="' + esc(edgeId) + '" data-ch="' + esc(ch.id) + '" title="Reconnect channel">' + icon("refresh") + "Reconnect</button>" +
    '</div></div>' +
    '<div class="ech-metrics">' +
    '<div class="ech-m"><div class="k">RTT</div><div class="v">' + rtt + "</div></div>" +
    '<div class="ech-m"><div class="k">Bitrate</div><div class="v">' + mbps + "</div></div>" +
    '<div class="ech-m"><div class="k">Loss</div><div class="v">' + loss + "</div></div>" +
    '<div class="ech-m"><div class="k">Buffer / Lat</div><div class="v">' + buf + "</div></div>" +
    '<div class="ech-m"><div class="k">Links</div><div class="v">' + links + "</div></div>" +
    '<div class="ech-m"><div class="k">Reconnects</div><div class="v">' + recon + "</div></div>" +
    "</div>" + outHtml + errHtml + "</div>";
}
function edgeCard(e) {
  const on = e.online, srt = e.srt || {}, s = on ? srt.sample : null;
  const live = (v) => (on ? v : DASH);
  const cell = (k, v) => '<div><div class="k">' + k + '</div><div class="v">' + v + "</div></div>";
  const cfg = e.config || {}, des = e.desired || {};
  const channels = Array.isArray(e.channels) ? e.channels : [];
  const hasChannels = channels.length > 0;
  const dotCls = !on ? "idle" : e.state === "error" ? "crit" : (e.state === "degraded" || e.state === "connecting") ? "warn" : "good";
  const errBanner = (e.last_remote_config_error || e.last_error)
    ? '<div class="edge-alert">' + esc(e.last_remote_config_error || e.last_error) + "</div>"
    : "";

  const header = '<div class="panel edge" data-edge-id="' + esc(e.id) + '"><div class="panel-h"><span class="dot ' + dotCls + '"></span><h3>' + esc(e.name || e.id) + "</h3>" +
    '<span class="mono muted">' + esc(e.id) + '</span><div class="sp">' + edgeRevBadge(e) +
    '<button class="btn sm" data-action="edge-logs" data-id="' + esc(e.id) + '">' + icon("logs") + "Logs</button>" +
    '<button class="btn sm" data-action="edge-reconnect" data-id="' + esc(e.id) + '">' + icon("refresh") + "Reconnect</button>" +
    '<button class="btn sm" data-action="edge-remote-config" data-id="' + esc(e.id) + '">' + icon("sliders") + "Config</button>" +
    (!hasChannels ? '<button class="btn sm ghost" data-action="edge-config" data-id="' + esc(e.id) + '">Tune</button>' : "") +
    "</div></div>";

  const connectedCh = channels.filter((c) => c.state === "connected").length;
  const enabledCh = channels.filter((c) => c.enabled).length;
  const summaryGrid = '<div class="egrid">' +
    cell("Status", on ? '<span class="c-good">Online</span> <small title="Since last heartbeat">' + num(e.age_s, 1) + "s</small>" : '<span class="muted">Offline</span> <small>' + esc(clock(e.last_seen)) + "</small>") +
    cell("State", hasChannels ? edgeStateBadge(e.state || "connected", on) : esc(e.role) + " <small>" + esc(e.role === "sender" ? e.input_mode || "" : e.output_mode || "") + "</small>") +
    cell(hasChannels ? "Channels" : "Stream", hasChannels ? (int(connectedCh) + " / " + int(enabledCh) + " <small>(" + int(channels.length) + " total)</small>") : esc(e.stream || DASH)) +
    cell("Uptime", live(dur(e.uptime_s))) +
    cell("CPU", live(unit(e.cpu_pct, "%", 1)) + (on ? pctMeter(e.cpu_pct) : "")) +
    cell("Memory", live(unit(e.mem_pct, "%", 1)) + (on ? pctMeter(e.mem_pct) : "")) +
    cell("Temp", live(has(e.temp_c) ? unit(e.temp_c, "°C", 1) : DASH)) +
    cell("Version", esc(e.version || DASH) + (e.srt_version ? ' <small>libsrt ' + esc(e.srt_version) + "</small>" : "")) +
    "</div>" + errBanner;

  if (hasChannels) {
    return header + '<div class="panel-b">' + summaryGrid +
      '<div class="ech-list">' + channels.map((ch) => edgeChannelCard(e.id, ch, on)).join("") + "</div></div></div>";
  }

  // Legacy single-stream edge fallback
  const mode = srt.group || "single";
  const memberState = (st) => ({ running: "good", idle: "idle", pending: "warn", broken: "crit", down: "crit", srtla: "idle" }[st] || "idle");
  const members = srt.members || [];
  const wan = subp("Multi-WAN", '<span class="badge">' + esc(mode) + '</span><span class="muted num">' + int(srt.wan_links) + " link" + (srt.wan_links === 1 ? "" : "s") + "</span>",
    members.length ? '<div class="tw"><table class="t"><thead><tr><th>Link</th><th>Local</th><th>State</th><th class="r">Weight</th><th class="r">RTT ms</th><th class="r">Mbps</th><th class="r">Loss %</th><th class="r">Retrans</th></tr></thead><tbody>' +
      members.map((m) => {
        const ms = on ? m.sample : null;
        return "<tr><td><b>" + esc(m.iface || m.id) + '</b></td><td class="mono">' + esc(m.local || DASH) + "</td><td>" + healthBadge(memberState(m.state), m.state) +
          '</td><td class="r">' + (m.state === "srtla" ? DASH : int(m.weight)) + '</td><td class="r">' + (ms ? num(ms.rtt_ms, 1) : DASH) + '</td><td class="r">' + (ms ? num(ms.bitrate_mbps, 2) : DASH) +
          '</td><td class="r">' + (ms ? num(ms.loss_pct, 2) : DASH) + '</td><td class="r">' + (ms ? int(ms.retrans_pkts) : DASH) + "</td></tr>";
      }).join("") + "</tbody></table></div>" + (mode === "srtla" ? '<div class="empty" style="padding:8px 12px;text-align:left" title="srtla_send manages the links and exposes no per-link stats">No per-link stats in SRTLA mode</div>' : "")
      : '<div class="empty" style="padding:10px 12px;text-align:left">Single socket</div>');
  const fecRow = (c) => {
    const inactive = c.multi_wan === "broadcast" && c.fec;
    return '<span class="mono">' + esc(fecLabel(c.fec)) + "</span>" + (inactive ? ' <span class="badge warn" title="libsrt 1.5.7 does not support FEC on broadcast groups; the edge runs ARQ only">inactive</span>' : "");
  };
  const cfgRows = [
    ["Version", "v" + int(cfg.version), "v" + int(des.version)],
    ["Preset", esc(presetName(cfg.preset)), esc(presetName(des.preset))],
    ["Profile", esc(presetName(cfg.profile)), esc(presetName(des.profile))],
    ["Latency", int(cfg.latency_ms) + " ms", int(des.latency_ms) + " ms"],
    ["FEC", fecRow(cfg), fecRow(des)],
    ["Overhead BW", int(cfg.oheadbw_pct) + "%", int(des.oheadbw_pct) + "%"],
    ["ABR", cfg.abr?.enabled ? int(cfg.abr.min_kbps) + "–" + int(cfg.abr.max_kbps) + " kbps" : "Off", des.abr?.enabled ? int(des.abr.min_kbps) + "–" + int(des.abr.max_kbps) + " kbps" : "Off"],
    ["Multi-WAN", esc(cfg.multi_wan), esc(des.multi_wan)],
  ];
  const cfgT = '<div class="tw"><table class="t"><thead><tr><th>Setting</th><th>Applied</th><th>Desired</th></tr></thead><tbody>' +
    cfgRows.map(([k, a, b]) => "<tr><td class='muted'>" + k + "</td><td>" + a + "</td><td" + (a !== b ? ' class="c-warn"' : "") + ">" + b + "</td></tr>").join("") + "</tbody></table></div>";
  const z = e.zcam, enc = e.encoder, a = e.abr;
  const abrState = (st) => ({ holding: "good", probing: "good", stepping_up: "good", stepping_down: "warn", at_floor: "crit" }[st] || "idle");
  return header + '<div class="panel-b">' + summaryGrid + '<div class="cols2">' +
    subp("SRT", healthBadge(on && srt.connected ? "good" : on ? "crit" : "idle", on ? srt.state || (srt.connected ? "connected" : "disconnected") : "offline"), rows([
      ["Relay", '<span class="mono">' + esc(srt.relay || DASH) + "</span>"],
      ["Latency", int(srt.latency_ms) + " ms"],
      ["FEC", '<span class="mono">' + esc(fecLabel(srt.fec)) + "</span>", srt.fec],
      ["Encrypted", srt.encrypted ? "AES" : "No"],
      ["RTT", s ? num(s.rtt_ms, 1) + " ms" : DASH],
      ["Bitrate", s ? num(s.bitrate_mbps, 2) + " Mbps" : DASH],
      ["Loss", s ? '<span class="' + (s.loss_pct >= 1 ? "c-warn" : "") + '">' + num(s.loss_pct, 2) + " %</span>" : DASH],
      ["Buffer", s ? int(s.buffer_ms) + " ms" : DASH],
      ["Reconnects", int(srt.reconnects)],
      srt.last_error ? ["Last error", '<span class="c-crit">' + esc(srt.last_error) + "</span>", srt.last_error] : null,
    ])) +
    (enc ? subp("Encoder", healthBadge(on && enc.running ? "good" : on ? "crit" : "idle", on ? (enc.running ? "running" : "stopped") : "offline"), rows([
      ["Mode", esc(enc.mode)], ["Codec", esc(enc.codec) + (enc.codec === "copy" ? ' <span class="muted">remux</span>' : "")],
      ["Bitrate", has(enc.bitrate_kbps) ? int(enc.bitrate_kbps) + " kbps" : DASH], ["Input", on ? num(enc.input_mbps, 2) + " Mbps" : DASH],
      ["Restarts", int(enc.restarts)], enc.last_error ? ["Last error", '<span class="c-crit">' + esc(enc.last_error) + "</span>", enc.last_error] : null,
    ])) : "") +
    (z ? subp("Z CAM", healthBadge(z.reachable ? "good" : "crit", z.reachable ? "reachable" : "unreachable"), rows([
      ["Host", '<span class="mono">' + esc(z.host) + "</span>"], ["Model", esc(z.model || DASH) + (z.firmware ? ' <span class="muted">' + esc(z.firmware) + "</span>" : "")],
      ["Serial", esc(z.serial || DASH)], ["Camera bitrate", int(z.bitrate_kbps) + " kbps"], ["Resolution", esc(z.resolution || DASH) + (z.codec ? " · " + esc(z.codec) : "")],
      ["Last set", int(z.last_set_kbps) + " kbps" + (z.last_set_at ? ' <span class="muted">' + esc(clock(z.last_set_at)) + "</span>" : "")], ["Set count", int(z.set_count)],
      z.last_error ? ["Last error", '<span class="c-crit">' + esc(z.last_error) + "</span>", z.last_error] : null,
    ])) : "") +
    (a ? subp("ABR", healthBadge(abrState(a.state), a.state.replace("_", " ")), rows([
      ["Current", int(a.current_kbps) + " kbps"], ["Range", int(a.min_kbps) + "–" + int(a.max_kbps) + " kbps"],
      ["Last reason", esc(a.last_reason || DASH)], ["Baseline RTT", a.baseline_rtt_ms ? num(a.baseline_rtt_ms, 1) + " ms" : DASH],
      ["Steps", int(a.steps_down) + " down · " + int(a.steps_up) + " up"],
    ])) : "") +
    "</div>" + wan + subp("Config", e.pending ? '<span class="badge warn">pending</span>' : '<span class="badge good">applied</span>', cfgT) + "</div></div>";
}

// ---------- edge reconnect, live logs & remote config modals ----------
async function reconnectEdge(id, channelId = "") {
  try {
    const body = channelId ? { channel_id: channelId } : {};
    await api("POST", "/api/edges/" + encodeURIComponent(id) + "/reconnect", body);
    toast("Queued reconnect for " + id + (channelId ? " (" + channelId + ")" : " (all channels)"));
  } catch (e) { toast(e.message, true); }
}

function openEdgeLogs(id) {
  const e = edgeById(id);
  const channels = (e && Array.isArray(e.channels)) ? e.channels.map((c) => c.id) : [];
  const bg = modal("Edge Logs — " + ((e && e.name) || id),
    '<div class="elog-bar"><div class="elog-bar-l"><select id="elog-ch"><option value="">All channels</option>' +
    channels.map((c) => '<option value="' + esc(c) + '">' + esc(c) + "</option>").join("") +
    '</select><span class="mono muted" id="elog-count">0 entries</span></div>' +
    '<div class="elog-bar-r"><button type="button" class="btn sm" id="elog-follow" aria-pressed="true">Auto-scroll: On</button>' +
    '<button type="button" class="btn sm" id="elog-clear">Clear</button></div></div>' +
    '<div class="elog-box" id="elog-box"><div class="elog-empty">Loading logs…</div></div>',
    '<button class="btn" data-action="close-modal">Close</button>');
  $(".modal", bg).classList.add("wide");

  let entries = [];
  let latestSeq = 0;
  let chFilter = "";
  let follow = true;

  const fmtT = (ts) => {
    const d = new Date(ts);
    return isNaN(d) ? esc(ts || "") : d.toLocaleTimeString("en-US", { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
  };
  const render = () => {
    const box = $("#elog-box"), cnt = $("#elog-count");
    if (!box) return;
    if (cnt) cnt.textContent = entries.length + " entr" + (entries.length === 1 ? "y" : "ies");
    if (!entries.length) { box.innerHTML = '<div class="elog-empty">No log entries</div>'; return; }
    box.innerHTML = entries.map((x) =>
      '<div class="elog-line"><span class="elog-ts">' + fmtT(x.ts) + '</span>' +
      '<span class="elog-lvl ' + esc(x.level || "info") + '">' + esc(x.level || "info") + '</span>' +
      (x.channel ? '<span class="elog-ch">' + esc(x.channel) + "</span>" : "") +
      '<span class="elog-msg">' + esc(x.msg) + "</span></div>"
    ).join("");
    if (follow) box.scrollTop = box.scrollHeight;
  };
  const poll = async () => {
    if (!$("#elog-box")) return;
    try {
      const q = new URLSearchParams({ limit: "200", since_seq: String(latestSeq) });
      if (chFilter) q.set("channel", chFilter);
      const res = await api("GET", "/api/edges/" + encodeURIComponent(id) + "/logs?" + q.toString());
      if (typeof res.latest_seq === "number" && res.latest_seq > latestSeq) latestSeq = res.latest_seq;
      const inc = res.entries || [];
      if (inc.length) {
        entries.push(...inc);
        if (entries.length > 500) entries = entries.slice(-500);
        // Sync any new channels into filter dropdown
        const sel = $("#elog-ch");
        if (sel) {
          const have = new Set([...sel.options].map((o) => o.value));
          for (const x of inc) if (x.channel && !have.has(x.channel)) {
            const opt = document.createElement("option"); opt.value = x.channel; opt.textContent = x.channel; sel.appendChild(opt); have.add(x.channel);
          }
        }
      }
      render();
    } catch (err) {
      const box = $("#elog-box");
      if (box && !entries.length) box.innerHTML = '<div class="elog-empty">' + esc(err.message) + "</div>";
    }
  };

  $("#elog-ch").addEventListener("change", () => { chFilter = $("#elog-ch").value; entries = []; latestSeq = 0; render(); poll(); });
  $("#elog-follow").addEventListener("click", () => {
    follow = !follow;
    const b = $("#elog-follow");
    b.setAttribute("aria-pressed", String(follow));
    b.textContent = "Auto-scroll: " + (follow ? "On" : "Paused");
    if (follow && $("#elog-box")) $("#elog-box").scrollTop = $("#elog-box").scrollHeight;
  });
  $("#elog-clear").addEventListener("click", () => { entries = []; render(); });
  poll();
  edgeLogsTimer = setInterval(poll, 1500);
}

async function openRemoteEdgeConfig(id) {
  let data;
  try { data = await api("GET", "/api/edges/" + encodeURIComponent(id) + "/config"); }
  catch (e) { toast(e.message, true); return; }

  const rc = data.desired_config || data.config || { id, relay: {}, channels: [] };
  const state = {
    name: rc.name || id,
    relay: {
      host: rc.relay?.host || "",
      srt_port: rc.relay?.srt_port || 9000,
      api: rc.relay?.api || "",
      token: "",
      has_token: !!rc.relay?.has_token,
    },
    channels: (rc.channels || []).map((c) => JSON.parse(JSON.stringify(c))),
    editIdx: -1, // -1 = none, -2 = adding new, >=0 = editing index
  };

  const bg = modal("Remote Config — " + (rc.name || id),
    '<div id="rc-root" style="display:flex;flex-direction:column;gap:12px"></div><div class="err" id="rc-err"></div>',
    '<button class="btn ghost" data-action="close-modal">Cancel</button><button class="btn primary" id="rc-push">Push Config</button>');
  $(".modal", bg).classList.add("wide");

  const renderRC = () => {
    const root = $("#rc-root"); if (!root) return;
    const syncInfo = (data.pending_config_rev > data.applied_config_rev)
      ? '<span class="badge warn">Pending rev ' + int(data.pending_config_rev) + " (applied rev " + int(data.applied_config_rev) + ")</span>"
      : '<span class="badge good">Applied rev ' + int(data.applied_config_rev || 0) + "</span>";
    const errHtml = data.last_remote_config_error ? '<div class="edge-alert">' + esc(data.last_remote_config_error) + "</div>" : "";

    const chListHtml = state.channels.length
      ? state.channels.map((ch, idx) =>
          '<div class="rc-ch-row"><div class="rc-ch-info">' +
          '<span class="badge ' + (ch.enabled !== false ? "good" : "idle") + '">' + (ch.enabled !== false ? "Enabled" : "Disabled") + "</span>" +
          '<b>' + esc(ch.name || ch.id || ("ch-" + (idx + 1))) + '</b>' +
          '<span class="mono muted">' + esc(ch.id || "auto") + '</span>' +
          '<span class="badge">' + esc((ch.role || "receiver").toUpperCase()) + '</span>' +
          '<span class="badge mono">' + esc(ch.stream || DASH) + '</span>' +
          '<span class="badge mono">' + esc(ch.profile || "balanced") + (ch.latency_ms ? " · " + int(ch.latency_ms) + " ms" : "") + "</span>" +
          '</div><div class="rc-ch-acts">' +
          '<button type="button" class="btn sm" data-rc-toggle="' + idx + '">' + (ch.enabled !== false ? "Disable" : "Enable") + "</button>" +
          '<button type="button" class="btn sm" data-rc-edit="' + idx + '">' + icon("edit") + "Edit</button>" +
          '<button type="button" class="btn sm danger" data-rc-del="' + idx + '">' + icon("trash") + "</button>" +
          "</div></div>"
        ).join("")
      : '<div class="empty" style="padding:14px">No channels configured</div>';

    let editorHtml = "";
    if (state.editIdx !== -1) {
      const ch = state.editIdx >= 0 ? state.channels[state.editIdx] : { id: "", name: "", enabled: true, role: "receiver", stream: "", passphrase: "", profile: "balanced", latency_ms: 0, output: { mode: "srt", srt_listen: "0.0.0.0:7001" }, input: { mode: "zcam", zcam: { host: "", control: true } }, abr: { enabled: false }, wan: { mode: "single" } };
      const isRx = (ch.role || "receiver") === "receiver";
      const om = ch.output?.mode || "srt";
      const im = ch.input?.mode || "zcam";
      editorHtml = '<div class="rc-editor" id="rc-ch-ed">' +
        '<div class="rc-sec-h"><span class="rc-sec-t">' + (state.editIdx >= 0 ? "Edit Channel: " + esc(ch.id) : "Add Channel") + '</span>' +
        '<button type="button" class="btn sm ghost" id="rc-ed-cancel">Cancel</button></div>' +
        '<div class="g3">' +
        '<label class="f">Channel ID<input type="text" class="mono" id="rce-id" value="' + esc(ch.id || "") + '" placeholder="auto from stream"></label>' +
        '<label class="f">Name<input type="text" id="rce-name" value="' + esc(ch.name || "") + '" placeholder="Camera 1"></label>' +
        '<label class="rc-inline-check" style="margin-top:16px"><input type="checkbox" id="rce-en"' + (ch.enabled !== false ? " checked" : "") + '><span>Enabled</span></label>' +
        "</div><div class='g3'>" +
        '<label class="f">Role<select id="rce-role"><option value="receiver"' + (isRx ? " selected" : "") + '>receiver</option><option value="sender"' + (!isRx ? " selected" : "") + '>sender</option></select></label>' +
        '<label class="f">Stream<input type="text" class="mono" id="rce-stream" value="' + esc(ch.stream || "") + '" placeholder="cam-1"></label>' +
        '<label class="f"><span>Passphrase' + (ch.has_passphrase ? '<span class="rc-tag-saved">Saved</span>' : "") + '</span><input type="password" class="mono" id="rce-pass" value="' + esc(ch.passphrase || "") + '" placeholder="' + (ch.has_passphrase ? "Blank keeps saved" : "10-79 chars") + '"></label>' +
        "</div><div class='g2'>" +
        '<label class="f">Profile<select id="rce-profile">' + ["ultra_low_latency", "low_latency", "balanced", "high_resilience", "starlink_safe"].map((p) => '<option value="' + p + '"' + ((ch.profile || "balanced") === p ? " selected" : "") + ">" + p + "</option>").join("") + "</select></label>" +
        '<label class="f">Latency Override (ms)<input type="number" min="0" max="8000" class="mono" id="rce-lat" value="' + esc(ch.latency_ms || "") + '" placeholder="0 = profile default"></label>' +
        "</div>" +
        '<div id="rce-rx" class="g2' + (isRx ? "" : " hidden") + '">' +
        '<label class="f">Output Mode<select id="rce-om"><option value="srt"' + (om === "srt" ? " selected" : "") + '>srt</option><option value="udp"' + (om === "udp" ? " selected" : "") + '>udp</option><option value="decklink"' + (om === "decklink" ? " selected" : "") + '>decklink</option></select></label>' +
        '<label class="f">Output Target<input type="text" class="mono" id="rce-ot" value="' + esc(om === "udp" ? (ch.output?.udp || "") : om === "decklink" ? (ch.output?.decklink || "") : (ch.output?.srt_listen || "0.0.0.0:7001")) + '" placeholder="0.0.0.0:7001 or 10.0.0.10:5000"></label>' +
        "</div>" +
        '<div id="rce-tx" class="g2' + (!isRx ? "" : " hidden") + '">' +
        '<label class="f">Input Mode<select id="rce-im"><option value="zcam"' + (im === "zcam" ? " selected" : "") + '>zcam</option><option value="lan"' + (im === "lan" ? " selected" : "") + '>lan</option><option value="sdi"' + (im === "sdi" ? " selected" : "") + '>sdi</option></select></label>' +
        '<label class="f">Input Target / Host<input type="text" class="mono" id="rce-it" value="' + esc(im === "lan" ? (ch.input?.lan?.listen || "udp://0.0.0.0:5000") : im === "sdi" ? (ch.input?.sdi?.decklink || "") : (ch.input?.zcam?.host || "")) + '" placeholder="192.168.1.50 or udp://0.0.0.0:5000"></label>' +
        "</div>" +
        '<div style="display:flex;justify-content:flex-end;gap:8px"><button type="button" class="btn sm primary" id="rc-ed-save">' + (state.editIdx >= 0 ? "Apply Channel" : "Add to List") + "</button></div>" +
        "</div>";
    }

    root.innerHTML = errHtml +
      '<div class="rc-sec"><div class="rc-sec-h"><span class="rc-sec-t">Device Settings</span>' + syncInfo + "</div>" +
      '<div class="g2">' +
      '<label class="f">Display Name<input type="text" id="rc-name" value="' + esc(state.name) + '"></label>' +
      '<label class="f">Relay Host<input type="text" class="mono" id="rc-host" value="' + esc(state.relay.host) + '"></label>' +
      '<label class="f">SRT Port<input type="number" class="mono" id="rc-port" value="' + esc(state.relay.srt_port) + '"></label>' +
      '<label class="f">Relay API URL<input type="text" class="mono" id="rc-api" value="' + esc(state.relay.api) + '"></label>' +
      '<label class="f" style="grid-column:1/-1"><span>Edge Token' + (state.relay.has_token ? '<span class="rc-tag-saved">Saved</span>' : "") + '</span><input type="password" class="mono" id="rc-tok" value="' + esc(state.relay.token) + '" placeholder="' + (state.relay.has_token ? "Blank keeps saved" : "Edge bearer token") + '"></label>' +
      "</div></div>" +
      '<div class="rc-sec"><div class="rc-sec-h"><span class="rc-sec-t">Channels (' + state.channels.length + ')</span>' +
      '<button type="button" class="btn sm primary" id="rc-add-ch">' + icon("plus") + "Add Channel</button></div>" +
      '<div class="rc-ch-list">' + chListHtml + "</div>" + editorHtml + "</div>";

    const syncDeviceInputs = () => {
      state.name = $("#rc-name").value.trim();
      state.relay.host = $("#rc-host").value.trim();
      state.relay.srt_port = Number($("#rc-port").value) || 9000;
      state.relay.api = $("#rc-api").value.trim();
      state.relay.token = $("#rc-tok").value.trim();
    };
    for (const sel of ["#rc-name", "#rc-host", "#rc-port", "#rc-api", "#rc-tok"]) {
      $(sel).addEventListener("input", syncDeviceInputs);
    }
    $("#rc-add-ch").addEventListener("click", () => { syncDeviceInputs(); state.editIdx = -2; renderRC(); });
    root.querySelectorAll("[data-rc-toggle]").forEach((b) => b.addEventListener("click", () => {
      syncDeviceInputs();
      const idx = Number(b.dataset.rcToggle);
      state.channels[idx].enabled = state.channels[idx].enabled === false;
      renderRC();
    }));
    root.querySelectorAll("[data-rc-edit]").forEach((b) => b.addEventListener("click", () => {
      syncDeviceInputs();
      state.editIdx = Number(b.dataset.rcEdit);
      renderRC();
    }));
    root.querySelectorAll("[data-rc-del]").forEach((b) => b.addEventListener("click", () => {
      syncDeviceInputs();
      const idx = Number(b.dataset.rcDel);
      state.channels.splice(idx, 1);
      if (state.editIdx === idx) state.editIdx = -1;
      else if (state.editIdx > idx) state.editIdx--;
      renderRC();
    }));
    if (state.editIdx !== -1) {
      $("#rce-role").addEventListener("change", () => {
        const rx = $("#rce-role").value === "receiver";
        $("#rce-rx").classList.toggle("hidden", !rx);
        $("#rce-tx").classList.toggle("hidden", rx);
      });
      $("#rc-ed-cancel").addEventListener("click", () => { state.editIdx = -1; renderRC(); });
      $("#rc-ed-save").addEventListener("click", () => {
        const role = $("#rce-role").value;
        const stream = $("#rce-stream").value.trim();
        if (!stream) { $("#rc-err").textContent = "Stream name is required"; return; }
        $("#rc-err").textContent = "";
        const prev = state.editIdx >= 0 ? state.channels[state.editIdx] : {};
        const ch = {
          ...prev,
          id: $("#rce-id").value.trim() || prev.id || stream,
          name: $("#rce-name").value.trim(),
          enabled: $("#rce-en").checked,
          role,
          stream,
          passphrase: $("#rce-pass").value,
          profile: $("#rce-profile").value,
          latency_ms: Number($("#rce-lat").value) || 0,
        };
        if (role === "receiver") {
          const om = $("#rce-om").value, ot = $("#rce-ot").value.trim();
          ch.output = { mode: om };
          if (om === "srt") ch.output.srt_listen = ot;
          else if (om === "udp") ch.output.udp = ot;
          else ch.output.decklink = ot;
        } else {
          const im = $("#rce-im").value, it = $("#rce-it").value.trim();
          ch.input = { mode: im };
          if (im === "zcam") ch.input.zcam = { host: it, control: true };
          else if (im === "lan") ch.input.lan = { listen: it };
          else ch.input.sdi = { device: "decklink", decklink: it };
        }
        if (state.editIdx >= 0) state.channels[state.editIdx] = ch;
        else state.channels.push(ch);
        state.editIdx = -1;
        renderRC();
      });
    }
  };

  renderRC();
  $("#rc-push").addEventListener("click", async () => {
    const errEl = $("#rc-err");
    errEl.textContent = "";
    const btn = $("#rc-push");
    btn.disabled = true;
    try {
      const payload = {
        id,
        name: state.name,
        relay: { host: state.relay.host, srt_port: state.relay.srt_port, api: state.relay.api, token: state.relay.token },
        channels: state.channels.map((c) => {
          const cp = { ...c };
          delete cp.has_passphrase;
          return cp;
        }),
      };
      const res = await api("PUT", "/api/edges/" + encodeURIComponent(id) + "/config", payload);
      const edge = edgeById(id);
      if (edge && res.pending_config_rev) edge.pending_config_rev = res.pending_config_rev;
      closeModal();
      toast("Queued remote config rev " + res.pending_config_rev + " for " + id);
      update();
    } catch (e) {
      errEl.textContent = e.message;
    } finally {
      btn.disabled = false;
    }
  });
}

// ---------- modals: create/delete stream, edge config, preset ----------
function openNewStream() {
  const presets = S.info?.presets || [];
  modal("New stream",
    '<form id="ns-form" class="modal-b" style="padding:0"><label class="f">Name<input type="text" name="name" required maxlength="63" pattern="[A-Za-z0-9._\\-]+" placeholder="cam-a" autocomplete="off"></label>' +
    '<label class="f">Passphrase<input type="text" name="passphrase" minlength="10" maxlength="79" placeholder="Optional, 10\u201379 characters" autocomplete="off"></label>' +
    '<div class="g2"><label class="f">Profile<select name="profile">' + presets.map((p) => '<option value="' + esc(p.id) + '"' + (p.id === S.info.default_profile ? " selected" : "") + ">" + esc(p.name) + "</option>").join("") + '<option value="custom">Custom</option></select></label>' +
    '<label class="f">Latency ms<input type="number" name="latency_ms" min="0" placeholder="Profile"></label></div>' +
    '<div class="g2"><label class="f" title="Dedicated UDP listener for devices that cannot send a Stream ID">Publish port<input type="number" name="publish_port" min="1" max="65535" placeholder="Stream ID"></label>' +
    '<label class="f" title="Dedicated UDP listener for devices that cannot send a Stream ID">Play port<input type="number" name="play_port" min="1" max="65535" placeholder="Stream ID"></label></div>' +
    '<div class="err" id="ns-err"></div><button type="submit" class="hidden"></button></form>',
    '<button class="btn ghost" data-action="close-modal">Cancel</button><button class="btn primary" data-action="ns-submit">Create</button>');
  $("#ns-form").addEventListener("submit", (e) => { e.preventDefault(); submitNewStream(); });
}
async function submitNewStream() {
  const f = $("#ns-form"), err = $("#ns-err");
  const v = (n) => f.elements[n].value.trim();
  const body = { name: v("name") };
  if (!/^[A-Za-z0-9._-]{1,63}$/.test(body.name)) { err.textContent = "Name: letters, digits, . _ - (max 63)"; return; }
  if (v("passphrase")) {
    if (v("passphrase").length < 10 || v("passphrase").length > 79) { err.textContent = "Passphrase must be 10\u201379 characters"; return; }
    body.passphrase = v("passphrase");
  }
  body.profile = v("profile");
  for (const k of ["latency_ms", "publish_port", "play_port"]) if (v(k)) body[k] = Number(v(k));
  try {
    const sv = await api("POST", "/api/streams", body);
    closeModal();
    toast("Created " + sv.name);
    if (!S.streams.find((s) => s.name === sv.name)) S.streams = S.streams.concat([sv]);
    S.sel = sv.name; delete S.urls[sv.name];
    go("streams", sv.name);
  } catch (e) { err.textContent = e.message; }
}
function openDelete(name) {
  const sv = S.streams.find((s) => s.name === name);
  modal("Delete " + name,
    '<div>Disconnects ' + (sv?.uplink ? "the publisher and " : "") + int(sv?.downlinks.length || 0) + " subscriber" + ((sv?.downlinks.length || 0) === 1 ? "" : "s") + '.</div><div class="err" id="del-err"></div>',
    '<button class="btn ghost" data-action="close-modal">Cancel</button><button class="btn danger" data-action="del-confirm" data-name="' + esc(name) + '">' + icon("trash") + "Delete stream</button>");
}
async function doDelete(name) {
  try {
    await api("DELETE", "/api/streams/" + encodeURIComponent(name));
    closeModal(); toast("Deleted " + name);
    S.streams = S.streams.filter((s) => s.name !== name); known.delete(name);
    for (const k of [...S.hist.keys()]) if (k.startsWith(name + "|")) S.hist.delete(k);
    delete S.urls[name];
    S.sel = S.streams[0]?.name || null;
    go("streams", S.sel);
  } catch (e) { const el = $("#del-err"); if (el) el.textContent = e.message; }
}
function openPreset(stream, presetId) {
  const sv = S.streams.find((s) => s.name === stream), edge = sv && senderEdge(sv);
  const p = (S.info?.presets || []).find((x) => x.id === presetId);
  if (!edge || !p) return;
  const multi = (edge.srt?.wan_links || 0) >= 2 && edge.desired?.multi_wan !== "srtla";
  modal("Apply " + p.name,
    rows([["Edge", '<span class="mono">' + esc(edge.id) + "</span>"], ["Latency", int(p.latency_ms) + " ms"],
      ["FEC", '<span class="mono">' + esc(multi && p.multi_wan === "broadcast" ? "ARQ only (broadcast)" : fecLabel(p.fec)) + "</span>"], ["Overhead BW", int(p.oheadbw_pct) + "%"],
      ["ABR", p.abr?.enabled ? int(p.abr.min_kbps) + "\u2013" + int(p.abr.max_kbps) + " kbps" : "Off"],
      ["Multi-WAN", esc(multi ? p.multi_wan : edge.desired?.multi_wan || "single") + (multi ? "" : ' <span class="muted">' + ((edge.srt?.wan_links || 0) < 2 ? "1 link" : "unchanged") + "</span>")]]) +
    '<div class="err" id="pr-err"></div>',
    '<button class="btn ghost" data-action="close-modal">Cancel</button><button class="btn primary" data-action="preset-confirm" data-edge="' + esc(edge.id) + '" data-preset="' + esc(p.id) + '">Apply to ' + esc(edge.id) + "</button>");
  $("#modal .modal-b").firstElementChild.style.border = "1px solid var(--line)";
  $("#modal .modal-b").firstElementChild.style.borderRadius = "7px";
}
async function pushEdge(id, patch, errEl) {
  try {
    const c = await api("POST", "/api/edges/" + encodeURIComponent(id) + "/config", patch);
    closeModal();
    toast("Pushed config v" + c.version + " to " + id);
    const e = edgeById(id); if (e) { e.desired = c; e.pending = true; }
    update();
  } catch (e) { const el = $(errEl); if (el) el.textContent = e.message; }
}
function openEdgeConfig(id) {
  const e = edgeById(id); if (!e) return;
  const d = e.desired || {}, links = e.srt?.wan_links || 0;
  const presets = S.info?.presets || [];
  modal("Configure " + (e.name || e.id),
    '<form id="ec-form" class="modal-b" style="padding:0" data-id="' + esc(id) + '">' +
    '<div><div class="lbl" style="margin-bottom:6px">Preset</div><div class="seg" id="ec-preset">' + presets.map((p) => '<button type="button" data-p="' + esc(p.id) + '">' + esc(p.name) + "</button>").join("") + "</div></div>" +
    '<div class="g3"><label class="f">Latency ms<input type="number" name="latency_ms" min="20" max="20000" value="' + esc(d.latency_ms) + '"></label>' +
    '<label class="f" title="SRTO_OHEADBW retransmission headroom">Overhead BW %<input type="number" name="oheadbw_pct" min="5" max="100" value="' + esc(d.oheadbw_pct) + '"></label>' +
    '<label class="f">Multi-WAN<select name="multi_wan">' + ["single", "broadcast", "backup", "srtla"].map((m) => '<option value="' + m + '"' + (m === d.multi_wan ? " selected" : "") + (m !== "single" && links < 2 ? " disabled" : "") + ">" + m + "</option>").join("") + "</select></label></div>" +
    '<label class="f" title="libsrt packet filter; empty = ARQ only">FEC<input type="text" name="fec" class="mono" value="' + esc(d.fec || "") + '" placeholder="ARQ only" autocomplete="off"></label>' +
    '<div class="g3" style="align-items:end"><label class="chk"><input type="checkbox" name="abr_enabled"' + (d.abr?.enabled ? " checked" : "") + '>ABR</label>' +
    '<label class="f">ABR min kbps<input type="number" name="abr_min" min="100" max="200000" value="' + esc(d.abr?.min_kbps ?? "") + '"></label>' +
    '<label class="f">ABR max kbps<input type="number" name="abr_max" min="100" max="200000" value="' + esc(d.abr?.max_kbps ?? "") + '"></label></div>' +
    '<div class="muted" style="font-size:12px">' + int(links) + " WAN link" + (links === 1 ? "" : "s") + " \u00b7 desired v" + int(d.version) + (e.pending ? ' \u00b7 <span class="c-warn">pending</span>' : "") + "</div>" +
    '<div class="err" id="ec-err"></div><button type="submit" class="hidden"></button></form>',
    '<button class="btn ghost" data-action="close-modal">Cancel</button><button class="btn primary" data-action="ec-submit">Push to edge</button>');
  const f = $("#ec-form");
  const syncFec = () => {
    const b = f.elements.multi_wan.value === "broadcast";
    f.elements.fec.disabled = b;
    f.elements.fec.placeholder = b ? "Off: libsrt 1.5.7 broadcast" : "ARQ only";
    if (b) f.elements.fec.value = "";
  };
  f.elements.multi_wan.addEventListener("change", syncFec);
  if (d.multi_wan === "broadcast") syncFec();
  f.addEventListener("submit", (ev) => { ev.preventDefault(); submitEdgeConfig(); });
  $("#ec-preset").addEventListener("click", (ev) => {
    const b = ev.target.closest("button"); if (!b) return;
    const on = !b.classList.contains("on");
    for (const x of $("#ec-preset").children) x.classList.remove("on");
    b.classList.toggle("on", on);
    f.dataset.preset = on ? b.dataset.p : "";
    const p = presets.find((x) => x.id === b.dataset.p);
    if (on && p) {
      f.elements.latency_ms.value = p.latency_ms; f.elements.oheadbw_pct.value = p.oheadbw_pct;
      f.elements.abr_enabled.checked = !!p.abr?.enabled; f.elements.abr_min.value = p.abr?.min_kbps ?? ""; f.elements.abr_max.value = p.abr?.max_kbps ?? "";
      if (links >= 2 && d.multi_wan !== "srtla") f.elements.multi_wan.value = p.multi_wan;
      f.elements.fec.disabled = false; f.elements.fec.value = p.fec; syncFec();
    }
  });
}
function submitEdgeConfig() {
  const f = $("#ec-form"), err = $("#ec-err"), id = f.dataset.id;
  const e = edgeById(id); if (!e) return;
  const d = e.desired || {};
  const n = (k) => (f.elements[k].value === "" ? null : Number(f.elements[k].value));
  const patch = {};
  if (f.dataset.preset) patch.preset = f.dataset.preset;
  const p = patch.preset ? (S.info?.presets || []).find((x) => x.id === patch.preset) : null;
  const base = p ? { latency_ms: p.latency_ms, oheadbw_pct: p.oheadbw_pct, fec: p.fec, abr: p.abr, multi_wan: d.multi_wan } : d;
  const lat = n("latency_ms"), oh = n("oheadbw_pct");
  if (lat !== null && lat !== base.latency_ms) patch.latency_ms = lat;
  if (oh !== null && oh !== base.oheadbw_pct) patch.oheadbw_pct = oh;
  const mw = f.elements.multi_wan.value;
  if (mw !== d.multi_wan && !(p && mw === p.multi_wan && (e.srt?.wan_links || 0) >= 2)) patch.multi_wan = mw;
  if (!f.elements.fec.disabled && f.elements.fec.value.trim() !== (base.fec || "")) patch.fec = f.elements.fec.value.trim();
  const abr = { enabled: f.elements.abr_enabled.checked, min_kbps: n("abr_min") ?? 0, max_kbps: n("abr_max") ?? 0 };
  const ba = base.abr || {};
  if (abr.enabled !== !!ba.enabled || abr.min_kbps !== (ba.min_kbps ?? 0) || abr.max_kbps !== (ba.max_kbps ?? 0)) patch.abr = abr;
  if (!Object.keys(patch).length) { err.textContent = "No changes"; return; }
  err.textContent = "";
  pushEdge(id, patch, "#ec-err");
}

// ---------- events ----------
document.addEventListener("click", async (ev) => {
  const t = ev.target.closest("[data-action]");
  if (!t) return;
  const a = t.dataset.action;
  if (a === "tab") go(t.dataset.v, t.dataset.v === "streams" ? S.sel : null);
  else if (a === "logout") logout();
  else if (a === "sel-stream") { S.sel = t.dataset.name; S.leg = null; go("streams", S.sel); }
  else if (a === "sel-leg") { S.leg = Number(t.dataset.id); update(); }
  else if (a === "win") { S.win = Number(t.dataset.w); update(); }
  else if (a === "go-opt") go("optimizer");
  else if (a === "new-stream") openNewStream();
  else if (a === "ns-submit") submitNewStream();
  else if (a === "del-stream") openDelete(t.dataset.name);
  else if (a === "del-confirm") { t.disabled = true; await doDelete(t.dataset.name); t.disabled = false; }
  else if (a === "close-modal") closeModal();
  else if (a === "reveal") { S.reveal[t.dataset.name] = !S.reveal[t.dataset.name]; renderUrls(t.dataset.name); }
  else if (a === "copy") {
    ev.preventDefault(); ev.stopPropagation();
    const ok = await copyText(S.copies.get(t.dataset.id) ?? "");
    t.innerHTML = icon(ok ? "check" : "x");
    setTimeout(() => { t.innerHTML = icon("copy"); }, 1200);
    if (!ok) toast("Copy failed", true);
  }
  else if (a === "apply-preset") openPreset(t.dataset.stream, t.dataset.preset);
  else if (a === "preset-confirm") { t.disabled = true; await pushEdge(t.dataset.edge, { preset: t.dataset.preset }, "#pr-err"); t.disabled = false; }
  else if (a === "edge-config") openEdgeConfig(t.dataset.id);
  else if (a === "edge-remote-config") openRemoteEdgeConfig(t.dataset.id);
  else if (a === "edge-logs") openEdgeLogs(t.dataset.id);
  else if (a === "edge-reconnect") reconnectEdge(t.dataset.id, "");
  else if (a === "edge-ch-reconnect") reconnectEdge(t.dataset.id, t.dataset.ch);
  else if (a === "ec-submit") submitEdgeConfig();
});
document.addEventListener("change", async (ev) => {
  const t = ev.target;
  if (t.dataset?.action !== "set-profile") return;
  const name = t.dataset.name, val = t.value;
  t.blur();
  try { await api("POST", "/api/streams/" + encodeURIComponent(name) + "/profile", { profile: val }); toast(name + " profile: " + presetName(val)); }
  catch (e) { toast(e.message, true); }
});
document.addEventListener("keydown", (ev) => { if (ev.key === "Escape") closeModal(); });

// ---------- boot ----------
(async function boot() {
  try { S.srtVersion = (await api("GET", "/api/health")).srt_version || ""; } catch { /* optional */ }
  try {
    const s = await api("GET", "/api/session");
    S.authEnabled = !!s.auth_enabled;
    if (s.auth_enabled && !s.authenticated) return showLogin();
    startApp();
  } catch (e) { showLogin(e.message); }
})();
