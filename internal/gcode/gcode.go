// Package gcode slices a G-code file into layers: where each layer starts
// and ends in the file, how much filament it extrudes, a rough machine-time
// estimate and a light outline of its toolpaths for the 3D preview.
//
// A new layer starts when the nozzle extrudes at a height above the current
// layer. That works for any slicer without relying on its comments; Z hops
// (travel moves up and back down) do not start layers.
package gcode

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
)

// Limits on what is accepted.
const (
	MaxBytes  = 20 << 20 // file size
	MaxLayers = 2000     // physical layers before grouping
	MaxSteps  = 400      // payment steps: more layers than this are grouped
	// minLayerRise is the height above the current layer at which an
	// extrusion starts a new layer.
	minLayerRise = 0.04
	// pointsPerLayer caps the preview outline of one step.
	pointsPerLayer = 700
	defaultFeed    = 1500.0 // mm/min, until the file sets F
)

// Layer is one payment step: one physical layer, or several consecutive ones
// when the file has more than MaxSteps layers.
type Layer struct {
	Start, End int64   // byte range in the file; layer 1 starts at 0, the last ends at EOF
	Layers     int     // physical layers in this step
	TopZ       float64 // mm
	Height     float64 // mm, TopZ minus the previous step's TopZ
	FilamentMM float64 // filament pushed while moving
	Seconds    float64 // moves only, no acceleration or heating
	// Paths are extrusion polylines, x0,y0,x1,y1,... in mm, simplified.
	Paths [][]float32
}

// Result is a parsed file.
type Result struct {
	Steps          []Layer
	PhysicalLayers int
	MinX, MinY     float64
	MaxX, MaxY     float64
}

// Errors.
var (
	ErrTooLarge = errors.New("the G-code file is too large")
	// startEndMarker ends the start G-code in Bambu Studio and OrcaSlicer files.
	startEndMarker = "; MACHINE_START_GCODE_END"

	ErrNoLayers      = errors.New("no extrusion moves found: is this a sliced G-code file?")
	ErrInches        = errors.New("inch units (G20) are not supported")
	ErrBinary        = errors.New("binary G-code is not supported; export plain text G-code")
	ErrTooManyLayers = fmt.Errorf("more than %d layers", MaxLayers)
)

type state struct {
	x, y, z, e   float64
	relXYZ, relE bool
	feed         float64
	zLine        int64 // offset of the line that last changed Z
}

type rawLayer struct {
	start      int64
	z          float64
	filament   float64
	seconds    float64
	paths      [][]float32
	pointCount int
}

// Parse slices data into layers.
func Parse(data []byte) (*Result, error) {
	if len(data) > MaxBytes {
		return nil, fmt.Errorf("%w (%d bytes, max %d)", ErrTooLarge, len(data), MaxBytes)
	}
	if bytes.HasPrefix(data, []byte("GCDE")) {
		return nil, ErrBinary
	}
	st := state{feed: defaultFeed}
	var (
		layers   []*rawLayer
		cur      *rawLayer
		pending  float64 // seconds before the first layer, given to layer 1
		lastExtr bool    // previous move extruded, so a polyline continues
		res      = &Result{MinX: math.Inf(1), MinY: math.Inf(1), MaxX: math.Inf(-1), MaxY: math.Inf(-1)}
	)
	// Bambu Studio and OrcaSlicer mark where their start sequence ends.
	// It extrudes (a purge line, often well above the bed), so before the
	// marker nothing starts a layer: it all belongs to layer 1.
	var prelude int64 = -1
	if i := bytes.Index(data, []byte(startEndMarker)); i >= 0 {
		prelude = int64(i)
	}
	var off int64
	for len(data) > 0 {
		lineStart := off
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
			off += int64(i + 1)
		} else {
			data = nil
			off += int64(len(line))
		}
		if i := bytes.IndexByte(line, ';'); i >= 0 {
			line = line[:i]
		}
		words := bytes.Fields(bytes.ToUpper(line))
		if len(words) == 0 {
			continue
		}
		// Line numbers (N123) and checksums (*45) are not part of the command.
		if words[0][0] == 'N' {
			words = words[1:]
			if len(words) == 0 {
				continue
			}
		}
		cmd := string(words[0])
		args := map[byte]float64{}
		for _, w := range words[1:] {
			if j := bytes.IndexByte(w, '*'); j >= 0 {
				w = w[:j]
			}
			if len(w) < 2 {
				continue
			}
			if v, err := strconv.ParseFloat(string(w[1:]), 64); err == nil {
				args[w[0]] = v
			}
		}
		switch cmd {
		case "G20":
			return nil, ErrInches
		case "G90":
			st.relXYZ, st.relE = false, false
		case "G91":
			st.relXYZ, st.relE = true, true
		case "M82":
			st.relE = false
		case "M83":
			st.relE = true
		case "G92":
			if len(args) == 0 {
				st.x, st.y, st.z, st.e = 0, 0, 0, 0
			}
			for k, v := range args {
				switch k {
				case 'X':
					st.x = v
				case 'Y':
					st.y = v
				case 'Z':
					st.z = v
				case 'E':
					st.e = v
				}
			}
		case "G28":
			home := func(axis byte) bool { _, ok := args[axis]; return ok || (len(args) == 0) }
			if home('X') {
				st.x = 0
			}
			if home('Y') {
				st.y = 0
			}
			if home('Z') {
				st.z, st.zLine = 0, lineStart
			}
		case "G0", "G1", "G2", "G3":
			if f, ok := args['F']; ok && f > 0 {
				st.feed = f
			}
			nx, ny, nz, ne := st.x, st.y, st.z, st.e
			axis := func(k byte, cur float64, rel bool) float64 {
				v, ok := args[k]
				switch {
				case !ok:
					return cur
				case rel:
					return cur + v
				}
				return v
			}
			nx, ny, nz = axis('X', nx, st.relXYZ), axis('Y', ny, st.relXYZ), axis('Z', nz, st.relXYZ)
			ne = axis('E', ne, st.relE)
			if nz != st.z {
				st.zLine = lineStart
			}
			dxy := math.Hypot(nx-st.x, ny-st.y)
			dist := math.Sqrt(dxy*dxy + (nz-st.z)*(nz-st.z))
			secs := 0.0
			if dist > 0 {
				secs = dist / (st.feed / 60)
			} else if de := math.Abs(ne - st.e); de > 0 {
				secs = de / (st.feed / 60) // retract / unretract
			}
			extrudes := ne-st.e > 1e-6 && dxy > 1e-6 && lineStart > prelude
			if extrudes && (cur == nil || nz > cur.z+minLayerRise) {
				start := st.zLine
				if cur == nil {
					start = 0
				}
				cur = &rawLayer{start: start, z: nz}
				layers = append(layers, cur)
				if len(layers) > MaxLayers {
					return nil, ErrTooManyLayers
				}
				lastExtr = false
			}
			if cur == nil {
				pending += secs
			} else {
				cur.seconds += secs
			}
			if extrudes {
				cur.filament += ne - st.e
				if lastExtr && len(cur.paths) > 0 {
					p := &cur.paths[len(cur.paths)-1]
					*p = append(*p, float32(nx), float32(ny))
				} else {
					cur.paths = append(cur.paths, []float32{float32(st.x), float32(st.y), float32(nx), float32(ny)})
					cur.pointCount++
				}
				cur.pointCount++
				res.MinX, res.MaxX = min(res.MinX, st.x, nx), max(res.MaxX, st.x, nx)
				res.MinY, res.MaxY = min(res.MinY, st.y, ny), max(res.MaxY, st.y, ny)
			}
			lastExtr = extrudes
			st.x, st.y, st.z, st.e = nx, ny, nz, ne
		}
	}
	if len(layers) == 0 {
		return nil, ErrNoLayers
	}
	layers[0].seconds += pending
	res.PhysicalLayers = len(layers)
	res.Steps = group(layers, off)
	return res, nil
}

// group merges consecutive layers so there are at most MaxSteps steps, and
// fills in byte ranges and heights.
func group(layers []*rawLayer, size int64) []Layer {
	per := (len(layers) + MaxSteps - 1) / MaxSteps
	var out []Layer
	prevZ := 0.0
	for i := 0; i < len(layers); i += per {
		j := min(i+per, len(layers))
		s := Layer{Start: layers[i].start, Layers: j - i, TopZ: layers[j-1].z}
		if j < len(layers) {
			s.End = layers[j].start
		} else {
			s.End = size
		}
		if len(out) == 0 {
			s.Start = 0
		}
		var paths [][]float32
		points := 0
		for _, l := range layers[i:j] {
			s.FilamentMM += l.filament
			s.Seconds += l.seconds
			paths = append(paths, l.paths...)
			points += l.pointCount
		}
		s.Height = s.TopZ - prevZ
		prevZ = s.TopZ
		s.Paths = simplify(paths, points)
		out = append(out, s)
	}
	return out
}

// simplify keeps roughly pointsPerLayer points: every k-th point of each
// polyline (always its ends), and drops whole polylines if still too many.
func simplify(paths [][]float32, points int) [][]float32 {
	if points <= pointsPerLayer {
		return paths
	}
	k := (points + pointsPerLayer - 1) / pointsPerLayer
	out := make([][]float32, 0, len(paths))
	total := 0
	for _, p := range paths {
		n := len(p) / 2
		q := make([]float32, 0, 2*(n/k+2))
		for i := 0; i < n; i += k {
			q = append(q, p[2*i], p[2*i+1])
		}
		if (n-1)%k != 0 {
			q = append(q, p[2*n-2], p[2*n-1])
		}
		out = append(out, q)
		total += len(q) / 2
	}
	if total > 2*pointsPerLayer { // many short polylines (infill): keep every m-th
		m := (total + 2*pointsPerLayer - 1) / (2 * pointsPerLayer)
		kept := out[:0]
		for i, p := range out {
			if i%m == 0 {
				kept = append(kept, p)
			}
		}
		out = kept
	}
	return out
}
