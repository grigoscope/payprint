// Helpers shared by the 3D and the 2D view (no three.js here, so the 2D
// fallback loads without it).

/** Layer height in mm (G-code layers are given in micrometres). */
export const layerHeightMM = (s) => (s.height_um ? s.height_um / 1000 : s.height_mm);

/**
 * A simulated print defect ("spaghetti"): loose strands of filament on top of
 * a layer. Returns strands as lists of [x, y, z] points in mm, x/z around the
 * part's centre, y above the layer's top. halfW / halfD: half the footprint.
 * Deterministic for a given layer, so both views and reloads draw the same.
 */
export function spaghetti(halfW, halfD, layer) {
  let seed = 9301 + layer * 49297;
  const rnd = () => ((seed = (seed * 233280 + 49297) % 2147483647) / 2147483647);
  const strands = [];
  for (let s = 0; s < 14; s++) {
    // Start on the outline of the part, then wander off in loops.
    const a = rnd() * Math.PI * 2;
    let x = Math.cos(a) * halfW * (0.7 + 0.3 * rnd()), z = Math.sin(a) * halfD * (0.7 + 0.3 * rnd());
    let y = 0, dir = a + (rnd() - 0.5) * 2;
    const pts = [[x, y, z]];
    const step = Math.max(halfW, halfD) * 0.22;
    for (let i = 0; i < 7; i++) {
      dir += (rnd() - 0.5) * 2.6;
      x += Math.cos(dir) * step * (0.5 + rnd());
      z += Math.sin(dir) * step * (0.5 + rnd());
      y = Math.max(0, y + (rnd() - 0.35) * step * 0.6);
      pts.push([x, y, z]);
    }
    strands.push(pts);
  }
  return strands;
}
