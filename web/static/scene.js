// 3D view: the part grows layer by layer. Printed layers are solid, the
// layer being printed extrudes upward, unpaid layers are a faint ghost.
import * as THREE from "three";
import { OrbitControls } from "three/addons/controls/OrbitControls.js";

const MM = 0.1; // scene units per millimetre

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

    this.materials = {
      printed: new THREE.MeshStandardMaterial({ color: 0xf59e0b, roughness: 0.55, metalness: 0.05 }),
      printing: new THREE.MeshStandardMaterial({ color: 0xfbbf24, emissive: 0xf97316, emissiveIntensity: 0.6, roughness: 0.4 }),
      ghost: new THREE.MeshBasicMaterial({ color: 0x94a3b8, wireframe: true, transparent: true, opacity: 0.12 }),
      defect: new THREE.MeshStandardMaterial({ color: 0xb91c1c, roughness: 0.6 }),
    };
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

  /** Builds one mesh per layer from the API layer list. */
  setLayers(layers) {
    for (const l of this.layers) this.scene.remove(l.mesh);
    this.layers = layers.map((l, i) => {
      const s = l.shape, h = s.height_mm * MM;
      let geo;
      if (s.kind === "square") {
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
      const mesh = new THREE.Mesh(geo, this.materials.ghost);
      mesh.position.y = i * h;
      this.scene.add(mesh);
      return { mesh, height: h };
    });
    const top = this.layers.reduce((y, l) => y + l.height, 0);
    const d = Math.max(top, 4.5);
    this.camera.position.set(1.5 * d, 1.25 * d, 1.9 * d);
    this.controls.target.set(0, top / 2.2, 0);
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
      else l.mesh.material = this.materials.ghost;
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
