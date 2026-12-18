// Shared helpers: formatting, escaping, icons, API client.

export const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

export const DASH = "\u2014";
export const has = (v) => v !== null && v !== undefined && !(typeof v === "number" && !Number.isFinite(v));

/** Fixed decimals, em dash when the field is absent. */
export function num(v, d = 1) {
  if (!has(v)) return DASH;
  return Number(v).toLocaleString("en-US", { minimumFractionDigits: d, maximumFractionDigits: d });
}
export const int = (v) => (has(v) ? Math.round(Number(v)).toLocaleString("en-US") : DASH);
/** Small values (relay transit) keep enough precision to stay meaningful. */
export function prec(v) {
  if (!has(v)) return DASH;
  const a = Math.abs(v);
  return num(v, a === 0 ? 0 : a < 0.1 ? 3 : a < 10 ? 1 : 0);
}
export function unit(v, u, d = 1) {
  return has(v) ? num(v, d) + '<small>' + esc(u) + "</small>" : DASH;
}
export function dur(s) {
  if (!has(s)) return DASH;
  s = Math.max(0, Math.floor(s));
  const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600), m = Math.floor((s % 3600) / 60), x = s % 60;
  if (d) return d + "d " + h + "h";
  if (h) return h + "h " + String(m).padStart(2, "0") + "m";
  if (m) return m + "m " + String(x).padStart(2, "0") + "s";
  return x + "s";
}
export function clock(ms) {
  if (!has(ms)) return DASH;
  const d = new Date(ms);
  return d.toLocaleTimeString("en-US", { hour12: false, hour: "2-digit", minute: "2-digit", second: "2-digit" });
}
export function dateTime(v) {
  if (!v) return DASH;
  const d = new Date(v);
  if (isNaN(d)) return DASH;
  return d.toLocaleString("en-US", { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hour12: false });
}
export function bytes(v) {
  if (!has(v)) return DASH;
  const u = ["B", "KB", "MB", "GB", "TB"];
  let i = 0, n = Number(v);
  while (n >= 1000 && i < u.length - 1) { n /= 1000; i++; }
  return num(n, i ? 1 : 0) + " " + u[i];
}
export const kbps = (v) => (has(v) ? int(v) + "<small>kbps</small>" : DASH);
export const healthClass = (h) => (h === "good" || h === "warn" || h === "crit" ? h : "idle");
export const HEALTH_LABEL = { good: "Good", warn: "Warning", crit: "Critical", idle: "Idle" };
export const fecLabel = (f) => (f ? f : "ARQ only");

// Inline SVG icons (stroke-based, currentColor).
const I = {
  logo: '<path d="M4 15a8 8 0 0 1 16 0"/><path d="M7.5 15a4.5 4.5 0 0 1 9 0"/><circle cx="12" cy="15" r="1.4" fill="currentColor"/><path d="M12 16.5V21"/>',
  copy: '<rect x="8" y="8" width="12" height="12" rx="2"/><path d="M16 8V6a2 2 0 0 0-2-2H6a2 2 0 0 0-2 2v8a2 2 0 0 0 2 2h2"/>',
  check: '<path d="M5 12.5l4.5 4.5L19 7.5"/>',
  eye: '<path d="M2 12s3.6-7 10-7 10 7 10 7-3.6 7-10 7S2 12 2 12z"/><circle cx="12" cy="12" r="3"/>',
  eyeOff: '<path d="M3 3l18 18"/><path d="M10.6 5.1A10.6 10.6 0 0 1 12 5c6.4 0 10 7 10 7a17 17 0 0 1-3.2 4"/><path d="M6.6 6.6C3.8 8.4 2 12 2 12s3.6 7 10 7a9.7 9.7 0 0 0 5.4-1.6"/><path d="M9.9 9.9a3 3 0 0 0 4.2 4.2"/>',
  trash: '<path d="M4 7h16"/><path d="M10 11v6M14 11v6"/><path d="M6 7l1 13h10l1-13"/><path d="M9 7V4h6v3"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  logout: '<path d="M15 4h3a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2h-3"/><path d="M10 17l-5-5 5-5"/><path d="M5 12h11"/>',
  lock: '<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/>',
  unlock: '<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 7.5-2"/>',
  x: '<path d="M6 6l12 12M18 6L6 18"/>',
  sliders: '<path d="M4 6h10M18 6h2M4 12h4M12 12h8M4 18h12M20 18h0"/><circle cx="16" cy="6" r="2"/><circle cx="10" cy="12" r="2"/><circle cx="18" cy="18" r="2"/>',
  stream: '<path d="M3 12h4l3-7 4 14 3-7h4"/>',
  gauge: '<path d="M4.5 18a9 9 0 1 1 15 0"/><path d="M12 13l4-4"/><circle cx="12" cy="13" r="1.2" fill="currentColor"/>',
  edge: '<rect x="3" y="5" width="18" height="11" rx="2"/><path d="M8 20h8M12 16v4"/>',
  link: '<path d="M10 14a4 4 0 0 0 5.7 0l3-3a4 4 0 0 0-5.7-5.7l-1 1"/><path d="M14 10a4 4 0 0 0-5.7 0l-3 3a4 4 0 0 0 5.7 5.7l1-1"/>',
  chev: '<path d="M9 6l6 6-6 6"/>',
  logs: '<path d="M4 6h16M4 12h16M4 18h10"/>',
  refresh: '<path d="M21 12a9 9 0 1 1-2.64-6.36"/><path d="M21 3v6h-6"/>',
  edit: '<path d="M12 20h9"/><path d="M16.5 3.5a2.12 2.12 0 0 1 3 3L7 19l-4 1 1-4Z"/>',
};
export const icon = (n, cls = "") => '<svg class="i ' + cls + '" viewBox="0 0 24 24" aria-hidden="true">' + (I[n] || "") + "</svg>";

export class ApiError extends Error {
  constructor(status, msg) { super(msg); this.status = status; }
}
let onUnauthorized = () => {};
export const setUnauthorizedHandler = (fn) => { onUnauthorized = fn; };

export async function api(method, path, body) {
  const opt = { method, credentials: "same-origin", headers: {} };
  if (body !== undefined) { opt.headers["Content-Type"] = "application/json"; opt.body = JSON.stringify(body); }
  let res;
  try { res = await fetch(path, opt); } catch (e) { throw new ApiError(0, "Relay unreachable"); }
  let data = null;
  const text = await res.text();
  if (text) { try { data = JSON.parse(text); } catch { data = null; } }
  if (!res.ok) {
    const msg = (data && data.error) || res.status + " " + res.statusText;
    if (res.status === 401 && path !== "/api/login") onUnauthorized();
    throw new ApiError(res.status, msg);
  }
  return data;
}

/** Copy text; falls back to execCommand on plain-http hosts where navigator.clipboard is unavailable. */
export async function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) {
    try { await navigator.clipboard.writeText(text); return true; } catch { /* fall through */ }
  }
  const ta = document.createElement("textarea");
  ta.value = text; ta.setAttribute("readonly", ""); ta.style.position = "fixed"; ta.style.opacity = "0";
  document.body.appendChild(ta); ta.select();
  let ok = false;
  try { ok = document.execCommand("copy"); } catch { ok = false; }
  ta.remove();
  return ok;
}

/** Replace a region's HTML unless unchanged or the user is typing in it. */
export function setHTML(el, html) {
  if (!el) return;
  if (el._h === html) return;
  const a = document.activeElement;
  if (a && a !== document.body && el.contains(a) && /^(INPUT|SELECT|TEXTAREA)$/.test(a.tagName)) return;
  el._h = html;
  el.innerHTML = html;
}
