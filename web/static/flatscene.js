// Fallback view when WebGL is unavailable: a 2D side profile of the part,
// same interface as PrintScene.
import { layerHeightMM } from "./scene-util.js";
export class FlatScene {
  constructor(container) {
    this.canvas = document.createElement("canvas");
    container.appendChild(this.canvas);
    this.ctx = this.canvas.getContext("2d");
    this.container = container;
    this.layers = [];
    this.view = { printed: 0, printingIndex: 0, defect: false };
    this.printing = null;
    new ResizeObserver(() => this.resize()).observe(container);
    this.resize();
    const loop = () => { this.draw(); requestAnimationFrame(loop); };
    requestAnimationFrame(loop);
  }

  resize() {
    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    this.canvas.width = (this.container.clientWidth || 400) * dpr;
    this.canvas.height = (this.container.clientHeight || 400) * dpr;
    this.ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  }

  setLayers(layers) { this.layers = layers; }

  update({ printed, printingIndex, layerTimeMs, defect }) {
    this.view = { printed, printingIndex, defect };
    if (printingIndex && (!this.printing || this.printing.index !== printingIndex)) {
      this.printing = { index: printingIndex, started: performance.now(), duration: layerTimeMs || 4000 };
    } else if (!printingIndex) {
      this.printing = null;
    }
  }

  draw() {
    const { ctx } = this;
    const w = this.container.clientWidth || 400, h = this.container.clientHeight || 400;
    ctx.clearRect(0, 0, w, h);
    if (!this.layers.length) return;
    const width = (s) => s.size_mm || (s.width_um ? s.width_um / 1000 : 2 * s.outer_mm);
    const totalH = this.layers.reduce((s, l) => s + layerHeightMM(l.shape), 0);
    const maxW = Math.max(...this.layers.map((l) => width(l.shape)));
    const scale = Math.min((w * 0.6) / maxW, (h * 0.7) / totalH);
    const base = h * 0.88, cx = w / 2;
    ctx.fillStyle = "#2b313d";
    ctx.fillRect(cx - (maxW * scale) / 2 - 30, base, maxW * scale + 60, 8);
    let y = base;
    this.layers.forEach((l, i) => {
      const n = i + 1, s = l.shape, lh = layerHeightMM(s) * scale;
      const outer = width(s) * scale;
      let frac = 1, color = null;
      if (n <= this.view.printed) color = this.view.defect && n === this.view.printed ? "#b91c1c" : "#f59e0b";
      else if (n === this.view.printingIndex && this.printing) {
        color = "#fbbf24";
        frac = Math.max(0.05, Math.min(1, (performance.now() - this.printing.started) / this.printing.duration));
      }
      y -= lh;
      if (color) {
        ctx.fillStyle = color;
        if (s.kind === "ring") {
          const wall = (s.outer_mm - s.inner_mm) * scale;
          ctx.fillRect(cx - outer / 2, y + lh * (1 - frac), wall, lh * frac - 0.5);
          ctx.fillRect(cx + outer / 2 - wall, y + lh * (1 - frac), wall, lh * frac - 0.5);
        } else {
          ctx.fillRect(cx - outer / 2, y + lh * (1 - frac), outer, lh * frac - 0.5);
        }
      } else {
        ctx.strokeStyle = "rgba(148,163,184,0.25)";
        ctx.strokeRect(cx - outer / 2, y, outer, lh);
      }
    });
    ctx.fillStyle = "#5d6678";
    ctx.font = "11px system-ui";
    ctx.textAlign = "right";
    ctx.fillText("2D view (WebGL unavailable)", w - 14, h - 16);
    ctx.textAlign = "left";
  }
}
