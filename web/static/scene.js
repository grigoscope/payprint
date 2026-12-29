// 3D view: the part grows layer by layer. Printed layers are solid, the
// layer being printed extrudes upward, unpaid layers are a faint ghost.
import * as THREE from "three";
import { OrbitControls } from "three/addons/controls/OrbitControls.js";
import { layerHeightMM, spaghetti } from "./scene-util.js";

const MM = 0.1; // scene units per millimetre
const BEAD = 0.45; // extrusion width for G-code toolpaths, mm


/**
 * Builds the toolpaths of one G-code layer as flat beads: for every segment
 * a box BEAD wide and h tall (top and sides only). Coordinates are in
 * preview units relative to the part's centre.
 */
function pathGeometry(paths, unit, cx, cy, h) {
  const pos = [];
  const w = (BEAD / 2) * MM;
  for (const p of paths) {
    for (let i = 0; i + 3 < p.length; i += 2) {
      const x0 = (p[i] * unit - cx) * MM, z0 = -(p[i + 1] * unit - cy) * MM;
      const x1 = (p[i + 2] * unit - cx) * MM, z1 = -(p[i + 3] * unit - cy) * MM;
      const dx = x1 - x0, dz = z1 - z0, len = Math.hypot(dx, dz);
      if (len < 1e-6) continue;
      const nx = (-dz / len) * w, nz = (dx / len) * w;
      const a = [x0 + nx, 0, z0 + nz], b = [x1 + nx, 0, z1 + nz], c = [x1 - nx, 0, z1 - nz], d = [x0 - nx, 0, z0 - nz];
      const up = (v) => [v[0], h, v[2]];
      const quad = (p0, p1, p2, p3) => pos.push(...p0, ...p1, ...p2, ...p0, ...p2, ...p3);
      quad(up(a), up(b), up(c), up(d)); // top
      quad(a, b, up(b), up(a)); // sides
      quad(d, up(d), up(c), c);
    }
  }
  const geo = new THREE.BufferGeometry();
  geo.setAttribute("position", new THREE.Float32BufferAttribute(pos, 3));
  geo.computeVertexNormals();
  return geo;
}

export class PrintScene {
  constructor(container) {
    this.container = container;
    this.renderer = new THREE.WebGLRenderer({ antialias: true, alpha: true });
    this.renderer.setPixelRatio(Math.min(window.devicePixelRatio, 2));
    container.appendChild(this.renderer.domElement);

    this.scene = new THREE.Scene();
    this.camera = new THREE.PerspectiveCamera(40, 1, 0.1, 100);
    this.camera.position.set(7, 6, 9);
    this.controls = new OrbitControls(this.camera, this.renderer.domElement);
    this.controls.target.set(0, 2, 0);
    this.controls.enableDamping = true;

    this.scene.add(new THREE.HemisphereLight(0xdde6ff, 0x202530, 1.6));
    const sun = new THREE.DirectionalLight(0xffffff, 2.2);
    sun.position.set(5, 10, 6);
    this.scene.add(sun);

    const plate = new THREE.Mesh(
      new THREE.BoxGeometry(8, 0.12, 8),
      new THREE.MeshStandardMaterial({ color: 0x2b313d, roughness: 0.9 }),
    );
    plate.position.y = -0.06;
    this.scene.add(plate);
    const grid = new THREE.GridHelper(8, 16, 0x4b5568, 0x353c4a);
    grid.position.y = 0.001;
    this.scene.add(grid);
    this.bed = [plate, grid];

    this.materials = {
      printed: new THREE.MeshStandardMaterial({ color: 0xf59e0b, roughness: 0.55, metalness: 0.05 }),
      printing: new THREE.MeshStandardMaterial({ color: 0xfbbf24, emissive: 0xf97316, emissiveIntensity: 0.6, roughness: 0.4 }),
      ghost: new THREE.MeshBasicMaterial({ color: 0x94a3b8, wireframe: true, transparent: true, opacity: 0.12 }),
      ghostPath: new THREE.MeshBasicMaterial({ color: 0x94a3b8, transparent: true, opacity: 0.07, depthWrite: false, side: THREE.DoubleSide }),
      defect: new THREE.MeshStandardMaterial({ color: 0xb91c1c, roughness: 0.6 }),
      spaghetti: new THREE.MeshStandardMaterial({ color: 0xfcd34d, roughness: 0.5 }),
    };
    this.defect = null; // simulated defect: a group of filament strands
    this.layers = [];
    this.printing = null; // { index, started, duration }

    this.resize();
    new ResizeObserver(() => this.resize()).observe(container);
    this.renderer.setAnimationLoop(() => this.frame());
  }

  resize() {
    const w = this.container.clientWidth || 400, h = this.container.clientHeight || 400;
    this.renderer.setSize(w, h, false);
    this.camera.aspect = w / h;
    this.camera.updateProjectionMatrix();
  }

  /**
   * Builds one mesh per layer from the API layer list. preview is the
   * toolpath outline of an uploaded G-code job (GET /jobs/{id}/preview).
   */
  setLayers(layers, preview) {
    this.setDefect(0);
    for (const l of this.layers) {
      this.scene.remove(l.mesh);
      l.mesh.geometry.dispose();
    }
    const gcode = preview && layers.length && layers[0].shape.kind === "path";
    let cx = 0, cy = 0, span = 40;
    if (gcode) {
      cx = ((preview.min[0] + preview.max[0]) / 2) * preview.unit_mm;
      cy = ((preview.min[1] + preview.max[1]) / 2) * preview.unit_mm;
      span = Math.max(preview.max[0] - preview.min[0], preview.max[1] - preview.min[1]) * preview.unit_mm;
    }
    let y = 0;
    this.layers = layers.map((l, i) => {
      const s = l.shape, h = layerHeightMM(s) * MM;
      let geo;
      if (s.kind === "path") {
        geo = pathGeometry(gcode ? preview.layers[i] || [] : [], preview?.unit_mm || 0.1, cx, cy, h);
      } else if (s.kind === "square") {
        geo = new THREE.BoxGeometry(s.size_mm * MM, h, s.size_mm * MM);
        geo.translate(0, h / 2, 0);
      } else if (s.kind === "disc") {
        geo = new THREE.CylinderGeometry(s.outer_mm * MM, s.outer_mm * MM, h, 64);
        geo.translate(0, h / 2, 0);
      } else {
        const shape = new THREE.Shape().absarc(0, 0, s.outer_mm * MM, 0, Math.PI * 2);
        shape.holes.push(new THREE.Path().absarc(0, 0, s.inner_mm * MM, 0, Math.PI * 2, true));
        geo = new THREE.ExtrudeGeometry(shape, { depth: h, bevelEnabled: false, curveSegments: 64 });
        geo.rotateX(-Math.PI / 2);
      }
      const ghost = s.kind === "path" ? this.materials.ghostPath : this.materials.ghost;
      const mesh = new THREE.Mesh(geo, ghost);
      mesh.position.y = y;
      y += h;
      this.scene.add(mesh);
      return { mesh, height: h, ghost };
    });
    const bed = Math.max(8, Math.ceil((span * MM + 2) / 2) * 2);
    for (const b of this.bed) b.scale.set(bed / 8, 1, bed / 8);
    const top = y;
    const d = gcode ? Math.max(top * 1.1, 3.2, span * MM * 0.6) : Math.max(top, 4.5);
    this.camera.position.set(1.5 * d, 1.25 * d, 1.9 * d);
    this.camera.far = Math.max(100, 10 * d);
    this.camera.updateProjectionMatrix();
    this.controls.target.set(0, top / 2.2, 0);
  }

  /** Shows a simulated defect on top of layer n (1-based); 0 removes it. */
  setDefect(n) {
    if (this.defect) {
      this.scene.remove(this.defect);
      for (const m of this.defect.children) m.geometry.dispose();
      this.defect = null;
    }
    const l = this.layers[n - 1];
    if (!n || !l) return;
    l.mesh.geometry.computeBoundingBox();
    const bb = l.mesh.geometry.boundingBox;
    const hw = Math.max(0.5, (bb.max.x - bb.min.x) / 2 / MM), hd = Math.max(0.5, (bb.max.z - bb.min.z) / 2 / MM);
    const cx = (bb.max.x + bb.min.x) / 2, cz = (bb.max.z + bb.min.z) / 2;
    const top = l.mesh.position.y + l.height;
    this.defect = new THREE.Group();
    for (const pts of spaghetti(hw, hd, n)) {
      const curve = new THREE.CatmullRomCurve3(pts.map(([x, y, z]) => new THREE.Vector3(cx + x * MM, top + y * MM, cz + z * MM)));
      this.defect.add(new THREE.Mesh(new THREE.TubeGeometry(curve, 48, 0.03, 6, false), this.materials.spaghetti));
    }
    this.scene.add(this.defect);
  }

  /**
   * Updates materials. printed: count of finished layers; printingIndex:
   * 1-based layer in progress or 0; defect: printing stopped by the client.
   */
  update({ printed, printingIndex, layerTimeMs, defect }) {
    this.layers.forEach((l, i) => {
      const n = i + 1;
      l.mesh.scale.y = 1;
      if (n <= printed) l.mesh.material = this.materials.printed;
      else if (n === printingIndex) l.mesh.material = this.materials.printing;
      else l.mesh.material = l.ghost;
    });
    if (defect && printed > 0) this.layers[printed - 1].mesh.material = this.materials.defect;
    if (printingIndex && (!this.printing || this.printing.index !== printingIndex)) {
      this.printing = { index: printingIndex, started: performance.now(), duration: layerTimeMs || 4000 };
    } else if (!printingIndex) {
      this.printing = null;
    }
  }

  frame() {
    if (this.printing) {
      const l = this.layers[this.printing.index - 1];
      if (l) {
        const t = Math.min(1, (performance.now() - this.printing.started) / this.printing.duration);
        l.mesh.scale.y = Math.max(0.05, t);
        this.materials.printing.emissiveIntensity = 0.4 + 0.3 * Math.sin(performance.now() / 120);
      }
    }
    this.controls.update();
    this.renderer.render(this.scene, this.camera);
  }
}
