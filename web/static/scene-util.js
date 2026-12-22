// Helpers shared by the 3D and the 2D view (no three.js here, so the 2D
// fallback loads without it).

/** Layer height in mm (G-code layers are given in micrometres). */
export const layerHeightMM = (s) => (s.height_um ? s.height_um / 1000 : s.height_mm);
