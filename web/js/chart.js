// Minimal self-contained SVG time-series chart (no external libraries).
import { esc, has, clock } from "./util.js";

const NS = "http://www.w3.org/2000/svg";

function nice(max) {
  if (!(max > 0)) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(max)));
  const n = max / p;
  const step = n <= 1 ? 1 : n <= 2 ? 2 : n <= 2.5 ? 2.5 : n <= 5 ? 5 : 10;
  return step * p;
}

export class Chart {
  /**
   * opts.series: [{key, label, color, dash?, width?}] (key = Sample field)
   * opts.unit, opts.digits
   */
  constructor(el, opts) {
    this.el = el;
    this.o = Object.assign({ digits: 1, unit: "" }, opts);
    this.samples = [];
    this.win = 60000;
    this.now = 0;
    this.hover = null;
    el.innerHTML = '<svg role="img"></svg><div class="tip hidden"></div><div class="nodata hidden">No samples</div>';
    this.svg = el.querySelector("svg");
    this.tip = el.querySelector(".tip");
    this.nodata = el.querySelector(".nodata");
    el.addEventListener("pointermove", (e) => { const r = this.svg.getBoundingClientRect(); this.hover = e.clientX - r.left; this.draw(); });
    el.addEventListener("pointerleave", () => { this.hover = null; this.draw(); });
  }

  update(samples, win, now) {
    this.samples = samples || [];
    this.win = win;
    this.now = now || (this.samples.length ? this.samples[this.samples.length - 1].t : 0);
    this.draw();
  }

  draw() {
    const W = this.svg.clientWidth || this.el.clientWidth, H = this.svg.clientHeight || 160;
    if (!W) return;
    const L = 44, R = 8, T = 8, B = 20;
    const pw = W - L - R, ph = H - T - B;
    const t1 = this.now, t0 = t1 - this.win;
    const pts = this.samples.filter((s) => s.t >= t0 - 1000 && s.t <= t1 + 1000);
    const series = this.o.series;
    let max = 0;
    for (const s of pts) for (const se of series) { const v = s[se.key]; if (has(v) && v > max) max = v; }
    const top = nice((max * 1.1) / 4) * 4;
    const x = (t) => L + ((t - t0) / this.win) * pw;
    const y = (v) => T + ph - (v / top) * ph;
    let g = "";
    // grid + y labels
    for (let i = 0; i <= 4; i++) {
      if (!pts.length && i) break;
      const v = (top / 4) * i, yy = Math.round(y(v)) + 0.5;
      g += '<line x1="' + L + '" x2="' + (W - R) + '" y1="' + yy + '" y2="' + yy + '" stroke="#24282e" stroke-width="1"/>';
      const lab = top >= 40 ? Math.round(v) : top >= 4 ? (Math.round(v * 10) / 10) : (Math.round(v * 100) / 100);
      g += '<text x="' + (L - 7) + '" y="' + (yy + 3.5) + '" text-anchor="end" fill="#6c737c" font-size="10.5">' + lab + "</text>";
    }
    // x labels (relative seconds)
    const stepS = this.win >= 300000 ? 60 : 15;
    for (let s = 0; s <= this.win / 1000; s += stepS) {
      const xx = Math.round(x(t1 - s * 1000)) + 0.5;
      const lab = s === 0 ? "now" : this.win >= 300000 ? "-" + s / 60 + "m" : "-" + s + "s";
      g += '<line x1="' + xx + '" x2="' + xx + '" y1="' + T + '" y2="' + (T + ph) + '" stroke="#1b1e23" stroke-width="1"/>';
      g += '<text x="' + xx + '" y="' + (H - 5) + '" text-anchor="' + (s === 0 ? "end" : "middle") + '" fill="#6c737c" font-size="10.5">' + lab + "</text>";
    }
    // lines; break on gaps > 2.5 s
    for (const se of series) {
      let d = "", prev = null;
      for (const s of pts) {
        const v = s[se.key];
        if (!has(v)) { prev = null; continue; }
        const px = x(s.t).toFixed(1), py = y(v).toFixed(1);
        d += (prev === null || s.t - prev > 2500 ? "M" : "L") + px + " " + py;
        prev = s.t;
      }
      if (d) g += '<path d="' + d + '" fill="none" stroke="' + se.color + '" stroke-width="' + (se.width || 1.5) + '" stroke-linejoin="round"' + (se.dash ? ' stroke-dasharray="' + se.dash + '"' : "") + "/>";
    }
    // hover
    let tipHtml = null, tipX = 0;
    if (this.hover !== null && pts.length) {
      const ht = t0 + ((this.hover - L) / pw) * this.win;
      let best = null;
      for (const s of pts) if (!best || Math.abs(s.t - ht) < Math.abs(best.t - ht)) best = s;
      if (best && Math.abs(best.t - ht) < 3000) {
        tipX = x(best.t);
        g += '<line x1="' + tipX + '" x2="' + tipX + '" y1="' + T + '" y2="' + (T + ph) + '" stroke="#8a919a" stroke-width="1"/>';
        for (const se of series) { const v = best[se.key]; if (has(v)) g += '<circle cx="' + tipX + '" cy="' + y(v) + '" r="3" fill="' + se.color + '"/>'; }
        tipHtml = '<div class="muted"><span>' + clock(best.t) + "</span></div>" + series.map((se) => {
          const v = best[se.key];
          return "<div><span>" + esc(se.label) + '</span><b class="num">' + (has(v) ? Number(v).toFixed(this.o.digits) + (this.o.unit ? " " + esc(this.o.unit) : "") : "\u2014") + "</b></div>";
        }).join("");
      }
    }
    this.svg.setAttribute("viewBox", "0 0 " + W + " " + H);
    this.svg.innerHTML = g;
    this.nodata.classList.toggle("hidden", pts.length > 0);
    if (tipHtml) {
      this.tip.innerHTML = tipHtml;
      this.tip.classList.remove("hidden");
      const tw = this.tip.offsetWidth;
      this.tip.style.left = Math.max(0, Math.min(W - tw, tipX + 10 > W - tw ? tipX - tw - 10 : tipX + 10)) + "px";
      this.tip.style.top = "6px";
    } else this.tip.classList.add("hidden");
  }
}
