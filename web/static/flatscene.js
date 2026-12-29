// Fallback view when WebGL is unavailable (some VMs, remote desktops, browsers
// with hardware acceleration off): the part drawn in isometric projection on a
// plain 2D canvas, with the same colours as the 3D view. Same interface as
// PrintScene. Open the page with ?view=2d to force it.
import { layerHeightMM, spaghetti } from "./scene-util.js";

const COS30 = Math.cos(Math.PI / 6), SIN30 = 0.5;
const BEAD = 0.45; // extrusion width for G-code toolpaths, mm

// Face shades: top, left side, right side.
const SHADES = {
  printed: ["#fbbf24", "#f59e0b", "#c2740a"],
  printing: ["#fde68a", "#fbbf24", "#f59e0b"],
  defect: ["#ef4444", "#b91c1c", "#8f1515"],
};
const GHOST = "rgba(148,163,184,0.22)";
const GHOST_PATH = "rgba(148,163,184,0.10)";

export class FlatScene {
  constructor(container) {
    this.canvas = document.createElement("canvas");
    container.appendChild(this.canvas);
    this.ctx = this.canvas.getContext("2d");
    this.container = container;
    this.layers = [];
    this.preview = null;
    this.view = { printed: 0, printingIndex: 0, defect: false };
    this.printing = null;
    this.dirty = true;
    new ResizeObserver(() => this.resize()).observe(container);
    this.resize();
    const loop = () => {
      if (this.dirty || this.printing) this.draw();
      requestAnimationFrame(loop);
    };
    requestAnimationFrame(loop);
  }

  resize() {
    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    this.w = this.container.clientWidth || 400;
    this.h = this.container.clientHeight || 400;
    this.dpr = dpr;
    this.canvas.width = this.w * dpr;
    this.canvas.height = this.h * dpr;
    this.ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    this.cache = null;
    this.dirty = true;
  }

  setLayers(layers, preview) {
    this.layers = layers || [];
    this.preview = preview && this.layers[0]?.shape.kind === "path" ? preview : null;
    // Like the 3D view, new layers start unprinted until the next update.
    this.view = { printed: 0, printingIndex: 0, defect: false };
    this.printing = null;
    this.defectLayer = 0;
    this.cache = null;
    this.dirty = true;
  }

  /** Shows a simulated defect on layer n (1-based); 0 removes it. */
  setDefect(n) {
    this.defectLayer = n;
    this.dirty = true;
  }

  update({ printed, printingIndex, layerTimeMs, defect }) {
    const v = this.view;
    if (v.printed !== printed || v.printingIndex !== printingIndex || v.defect !== defect) {
      this.cache = null;
      this.dirty = true;
    }
    this.view = { printed, printingIndex, defect };
    if (printingIndex && (!this.printing || this.printing.index !== printingIndex)) {
      this.printing = { index: printingIndex, started: performance.now(), duration: layerTimeMs || 4000 };
    } else if (!printingIndex) {
      this.printing = null;
    }
  }

  // ---------- geometry ----------

  /** Part footprint in mm: { w (x), d (z) } and total height. */
  bounds() {
    let w = 0, d = 0, top = 0;
    for (const { shape: s } of this.layers) {
      top += layerHeightMM(s);
      if (s.kind === "square") { w = Math.max(w, s.size_mm); d = Math.max(d, s.size_mm); }
      else if (s.kind === "path") { w = Math.max(w, (s.width_um || 20000) / 1000); d = Math.max(d, (s.depth_um || 20000) / 1000); }
      else { w = Math.max(w, 2 * s.outer_mm); d = Math.max(d, 2 * s.outer_mm); }
    }
    if (this.preview) {
      const p = this.preview;
      w = (p.max[0] - p.min[0]) * p.unit_mm;
      d = (p.max[1] - p.min[1]) * p.unit_mm;
    }
    return { w: w || 20, d: d || 20, top: top || 1 };
  }

  /** Fits the part and its bed into the canvas; sets the scale and the origin. */
  layout() {
    const { w, d, top } = this.bounds();
    const b = (this.bedHalf = (Math.max(w, d) * (this.preview ? 1.2 : 1.6) + 10) / 2);
    // Above the origin: the bed's back corner or the top of the part; below: the front corner.
    const up = Math.max(b, top + Math.max(w, d) / 2), down = b + 2;
    this.k = Math.min((this.w * 0.84) / (4 * b * COS30), (this.h * 0.8) / (up + down));
    this.ox = this.w / 2;
    this.oy = this.h / 2 + ((up - down) * this.k) / 2;
  }

  /** Isometric projection of a point in mm: x right-back, z left-back, y up. */
  p(x, y, z) {
    return [this.ox + (x - z) * COS30 * this.k, this.oy + ((x + z) * SIN30 - y) * this.k];
  }

  // ---------- drawing ----------

  draw() {
    const { ctx } = this;
    this.dirty = false;
    ctx.clearRect(0, 0, this.w, this.h);
    if (!this.layers.length) return this.label();
    if (!this.cache) this.renderCache();
    const pi = this.printing ? this.printing.index : 0;
    ctx.drawImage(this.cache.below, 0, 0, this.w, this.h);
    if (pi) {
      const frac = Math.max(0.05, Math.min(1, (performance.now() - this.printing.started) / this.printing.duration));
      const glow = 0.85 + 0.15 * Math.sin(performance.now() / 120);
      ctx.save();
      ctx.globalAlpha = glow;
      this.drawLayer(ctx, pi - 1, "printing", frac);
      ctx.restore();
    }
    ctx.drawImage(this.cache.above, 0, 0, this.w, this.h);
    if (this.defectLayer) this.drawSpaghetti(ctx, this.defectLayer);
    this.label();
  }

  /** Loose strands of filament on top of layer n. */
  drawSpaghetti(ctx, n) {
    const s = this.layers[n - 1]?.shape;
    if (!s) return;
    let hw, hd;
    if (s.kind === "square") hw = hd = s.size_mm / 2;
    else if (s.kind === "path") { hw = (s.width_um || 20000) / 2000; hd = (s.depth_um || 20000) / 2000; }
    else hw = hd = s.outer_mm;
    const y0 = this.ys[n - 1] + layerHeightMM(s);
    ctx.lineCap = "round";
    ctx.lineJoin = "round";
    for (const [w, c] of [[Math.max(2.5, 0.9 * this.k), "rgba(60,30,0,0.55)"], [Math.max(1.5, 0.55 * this.k), "#fcd34d"]]) {
      ctx.lineWidth = w;
      ctx.strokeStyle = c;
      for (const pts of spaghetti(hw, hd, n)) {
        const q = pts.map(([x, y, z]) => this.p(x, y0 + y, z));
        ctx.beginPath();
        ctx.moveTo(...q[0]);
        for (let i = 1; i + 1 < q.length; i++) {
          const mx = (q[i][0] + q[i + 1][0]) / 2, my = (q[i][1] + q[i + 1][1]) / 2;
          ctx.quadraticCurveTo(q[i][0], q[i][1], mx, my);
        }
        ctx.lineTo(...q[q.length - 1]);
        ctx.stroke();
      }
    }
  }

  /** Pre-renders the bed and every layer below / above the layer in progress. */
  renderCache() {
    this.layout();
    const mk = () => {
      const c = document.createElement("canvas");
      c.width = this.w * this.dpr;
      c.height = this.h * this.dpr;
      const x = c.getContext("2d");
      x.setTransform(this.dpr, 0, 0, this.dpr, 0, 0);
      return [c, x];
    };
    const [below, bx] = mk(), [above, ax] = mk();
    this.drawBed(bx);
    const { printed, defect } = this.view;
    const pi = this.printing ? this.printing.index : 0;
    let y = 0;
    this.ys = this.layers.map((l) => { const y0 = y; y += layerHeightMM(l.shape); return y0; });
    this.layers.forEach((l, i) => {
      const n = i + 1;
      if (n === pi) return;
      if (n <= printed) this.drawLayer(bx, i, defect && n === printed ? "defect" : "printed");
      else this.drawLayer(n < pi ? bx : ax, i, "ghost");
    });
    this.cache = { below, above };
  }

  drawBed(ctx) {
    const b = this.bedHalf;
    const c = [this.p(-b, 0, -b), this.p(b, 0, -b), this.p(b, 0, b), this.p(-b, 0, b)];
    const t = 1.6; // plate thickness, mm
    const cb = [this.p(b, -t, -b), this.p(b, -t, b), this.p(-b, -t, b)];
    ctx.fillStyle = "#1c2029";
    ctx.beginPath();
    ctx.moveTo(...c[1]); ctx.lineTo(...cb[0]); ctx.lineTo(...cb[1]); ctx.lineTo(...cb[2]); ctx.lineTo(...c[3]); ctx.lineTo(...c[2]);
    ctx.closePath();
    ctx.fill();
    ctx.fillStyle = "#2b313d";
    this.poly(ctx, c);
    ctx.fill();
    ctx.strokeStyle = "#353c4a";
    ctx.lineWidth = 1;
    const step = (2 * b) / 16;
    ctx.beginPath();
    for (let i = 1; i < 16; i++) {
      const v = -b + i * step;
      ctx.moveTo(...this.p(v, 0, -b)); ctx.lineTo(...this.p(v, 0, b));
      ctx.moveTo(...this.p(-b, 0, v)); ctx.lineTo(...this.p(b, 0, v));
    }
    ctx.stroke();
  }

  poly(ctx, pts) {
    ctx.beginPath();
    ctx.moveTo(...pts[0]);
    for (let i = 1; i < pts.length; i++) ctx.lineTo(...pts[i]);
    ctx.closePath();
  }

  /** Draws layer i as kind (printed / printing / defect / ghost), frac of its height. */
  drawLayer(ctx, i, kind, frac = 1) {
    const s = this.layers[i].shape;
    const y0 = this.ys[i], h = layerHeightMM(s) * frac;
    if (s.kind === "path") return this.drawPaths(ctx, i, kind, y0, h, frac);
    if (s.kind === "square") return this.drawBox(ctx, s.size_mm / 2, y0, h, kind);
    this.drawCyl(ctx, s.outer_mm, s.kind === "ring" ? s.inner_mm : 0, y0, h, kind);
  }

  drawBox(ctx, a, y0, h, kind) {
    const y1 = y0 + h;
    const top = [this.p(-a, y1, -a), this.p(a, y1, -a), this.p(a, y1, a), this.p(-a, y1, a)];
    const left = [this.p(-a, y0, a), this.p(a, y0, a), this.p(a, y1, a), this.p(-a, y1, a)];
    const right = [this.p(a, y0, -a), this.p(a, y0, a), this.p(a, y1, a), this.p(a, y1, -a)];
    if (kind === "ghost") {
      ctx.strokeStyle = GHOST;
      ctx.lineWidth = 1;
      for (const f of [left, right, top]) { this.poly(ctx, f); ctx.stroke(); }
      return;
    }
    const [ct, cl, cr] = SHADES[kind];
    ctx.fillStyle = cl; this.poly(ctx, left); ctx.fill();
    ctx.fillStyle = cr; this.poly(ctx, right); ctx.fill();
    ctx.fillStyle = ct; this.poly(ctx, top); ctx.fill();
    this.seam(ctx, [left[0], left[1], right[0]]);
  }

  /** A faint dark line along the bottom edge of a layer, so layers read as layers. */
  seam(ctx, pts) {
    ctx.strokeStyle = "rgba(0,0,0,0.18)";
    ctx.lineWidth = 1;
    ctx.beginPath();
    ctx.moveTo(...pts[0]); ctx.lineTo(...pts[1]); ctx.lineTo(...pts[2]);
    ctx.stroke();
  }

  /** Cylinder (disc) or tube (ring). A circle of radius r projects to an ellipse. */
  drawCyl(ctx, r, inner, y0, h, kind) {
    const rx = r * Math.SQRT2 * COS30 * this.k, ry = r * Math.SQRT2 * SIN30 * this.k;
    const [cx, cyB] = this.p(0, y0, 0), cyT = cyB - h * this.k;
    const side = () => {
      ctx.beginPath();
      ctx.ellipse(cx, cyB, rx, ry, 0, 0, Math.PI);
      ctx.lineTo(cx - rx, cyT);
      ctx.ellipse(cx, cyT, rx, ry, 0, Math.PI, 0, true);
      ctx.closePath();
    };
    const topFace = () => {
      ctx.beginPath();
      ctx.ellipse(cx, cyT, rx, ry, 0, 0, Math.PI * 2);
      if (inner) {
        const ix = inner * Math.SQRT2 * COS30 * this.k, iy = inner * Math.SQRT2 * SIN30 * this.k;
        ctx.moveTo(cx + ix, cyT);
        ctx.ellipse(cx, cyT, ix, iy, 0, 0, Math.PI * 2, true);
      }
    };
    if (kind === "ghost") {
      ctx.strokeStyle = GHOST;
      ctx.lineWidth = 1;
      side(); ctx.stroke();
      topFace(); ctx.stroke();
      return;
    }
    const [ct, cl, cr] = SHADES[kind];
    const g = ctx.createLinearGradient(cx - rx, 0, cx + rx, 0);
    g.addColorStop(0, cl); g.addColorStop(0.55, cl); g.addColorStop(1, cr);
    ctx.fillStyle = g;
    side(); ctx.fill();
    ctx.fillStyle = ct;
    topFace(); ctx.fill("evenodd");
    if (inner) {
      // The inside of the wall shows through the hole, in shadow.
      const ix = inner * Math.SQRT2 * COS30 * this.k, iy = inner * Math.SQRT2 * SIN30 * this.k;
      const gi = ctx.createLinearGradient(0, cyT - iy, 0, cyT + iy);
      gi.addColorStop(0, cr); gi.addColorStop(1, "#3a2606");
      ctx.fillStyle = gi;
      ctx.beginPath();
      ctx.ellipse(cx, cyT, ix, iy, 0, 0, Math.PI * 2);
      ctx.fill();
    }
    ctx.strokeStyle = "rgba(0,0,0,0.18)";
    ctx.lineWidth = 1;
    ctx.beginPath();
    ctx.ellipse(cx, cyB, rx, ry, 0, 0, Math.PI);
    ctx.stroke();
  }

  /** G-code layer: its toolpaths as beads at the layer's height. */
  drawPaths(ctx, i, kind, y0, h, frac) {
    const pv = this.preview;
    if (!pv) {
      const s = this.layers[i].shape;
      return this.drawBox(ctx, Math.max(s.width_um || 20000, s.depth_um || 20000) / 2000, y0, h, kind);
    }
    const paths = pv.layers[i] || [];
    const u = pv.unit_mm;
    const cx = ((pv.min[0] + pv.max[0]) / 2) * u, cy = ((pv.min[1] + pv.max[1]) / 2) * u;
    const y = y0 + layerHeightMM(this.layers[i].shape); // draw on top of the layer
    let total = 0;
    if (kind === "printing") for (const p of paths) total += p.length / 2 - 1;
    let budget = kind === "printing" ? Math.ceil(total * frac) : Infinity;
    ctx.lineCap = "round";
    ctx.lineJoin = "round";
    ctx.lineWidth = Math.max(1, BEAD * this.k);
    ctx.strokeStyle = kind === "ghost" ? GHOST_PATH : SHADES[kind][1];
    ctx.beginPath();
    for (const p of paths) {
      if (budget <= 0) break;
      ctx.moveTo(...this.p(p[0] * u - cx, y, -(p[1] * u - cy)));
      for (let j = 2; j + 1 < p.length && budget > 0; j += 2, budget--) {
        ctx.lineTo(...this.p(p[j] * u - cx, y, -(p[j + 1] * u - cy)));
      }
    }
    ctx.stroke();
  }

  label() {
    const { ctx } = this;
    ctx.fillStyle = "#5d6678";
    ctx.font = "12px system-ui";
    ctx.textAlign = "right";
    ctx.fillText("2D view (WebGL unavailable)", this.w - 14, 24);
    ctx.textAlign = "left";
  }
}
