package gcode_test

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/grigoscope/payprint/internal/gcode"
	"github.com/grigoscope/payprint/internal/gcode/gcodetest"
)

func parse(t *testing.T, src string) *gcode.Result {
	t.Helper()
	r, err := gcode.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The byte ranges of all layers cover the file exactly, in order, and every
// layer but the first starts at the line that moves to its height.
func TestLayersCoverTheFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    func(*gcodetest.Options)
	}{
		{"relative E, Z hop", func(*gcodetest.Options) {}},
		{"absolute E, G92 per layer, no hop", func(o *gcodetest.Options) { o.AbsoluteE, o.ZHop = true, 0 }},
		{"thicker first layer", func(o *gcodetest.Options) { o.FirstLayer = 0.35; o.LayerHeight = 0.2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := gcodetest.Default()
			tc.o(&o)
			src := gcodetest.Write(o)
			r := parse(t, src)
			if r.PhysicalLayers != o.Layers || len(r.Steps) != o.Layers {
				t.Fatalf("layers %d steps %d, want %d", r.PhysicalLayers, len(r.Steps), o.Layers)
			}
			var at int64
			for i, l := range r.Steps {
				if l.Start != at || l.End <= l.Start {
					t.Fatalf("layer %d: range %d-%d, previous ended at %d", i+1, l.Start, l.End, at)
				}
				at = l.End
				if i > 0 {
					first := src[l.Start : strings.IndexByte(src[l.Start:], '\n')+int(l.Start)]
					if !strings.HasPrefix(first, "G1 Z") {
						t.Fatalf("layer %d starts with %q, want the Z move", i+1, first)
					}
				}
			}
			if at != int64(len(src)) {
				t.Fatalf("last layer ends at %d, file is %d bytes", at, len(src))
			}
			want := o.FirstLayer
			if want == 0 {
				want = o.LayerHeight
			}
			if math.Abs(r.Steps[0].Height-want) > 1e-9 || math.Abs(r.Steps[1].Height-o.LayerHeight) > 1e-9 {
				t.Fatalf("heights %v %v", r.Steps[0].Height, r.Steps[1].Height)
			}
		})
	}
}

// Relative and absolute extrusion of the same part give the same filament,
// and retract/unretract pairs are not counted.
func TestFilamentIsTheSameInBothModes(t *testing.T) {
	rel := gcodetest.Default()
	abs := rel
	abs.AbsoluteE = true
	a, b := parse(t, gcodetest.Write(rel)), parse(t, gcodetest.Write(abs))
	for i := range a.Steps {
		if d := math.Abs(a.Steps[i].FilamentMM - b.Steps[i].FilamentMM); d > 1e-3 {
			t.Fatalf("layer %d: relative %.4f absolute %.4f", i+1, a.Steps[i].FilamentMM, b.Steps[i].FilamentMM)
		}
	}
	// Solid bottom layers use much more filament than wall layers.
	if a.Steps[0].FilamentMM < 3*a.Steps[10].FilamentMM {
		t.Fatalf("bottom %.1f mm, wall %.1f mm", a.Steps[0].FilamentMM, a.Steps[10].FilamentMM)
	}
	// A wall layer: two hexagon perimeters, about 2*6*18 mm of path.
	path := 2 * 6 * 17.8
	wantE := path * 0.45 * 0.3 / (math.Pi * 0.875 * 0.875)
	if math.Abs(a.Steps[10].FilamentMM-wantE) > 0.05*wantE {
		t.Fatalf("wall layer filament %.3f, want about %.3f", a.Steps[10].FilamentMM, wantE)
	}
	if a.Steps[10].Seconds <= 0 || a.Steps[0].Seconds <= a.Steps[10].Seconds {
		t.Fatalf("times %v %v", a.Steps[0].Seconds, a.Steps[10].Seconds)
	}
}

// Z hops during travel do not start layers; a lift with extrusion does.
func TestZHopIsNotALayer(t *testing.T) {
	src := `G90
M83
G1 Z0.2
G1 X10 Y0 E1
G1 Z0.6 ; hop
G1 X20 Y0
G1 Z0.2
G1 X30 Y0 E1
G1 Z0.4
G1 X40 Y0 E1
`
	r := parse(t, src)
	if len(r.Steps) != 2 {
		t.Fatalf("steps %d, want 2", len(r.Steps))
	}
	if r.Steps[0].FilamentMM != 2 || r.Steps[1].FilamentMM != 1 {
		t.Fatalf("filament %v %v", r.Steps[0].FilamentMM, r.Steps[1].FilamentMM)
	}
	if got := src[r.Steps[1].Start:r.Steps[1].End]; got != "G1 Z0.4\nG1 X40 Y0 E1\n" {
		t.Fatalf("layer 2 = %q", got)
	}
}

// Files with many layers are grouped into at most MaxSteps payment steps.
func TestManyLayersAreGrouped(t *testing.T) {
	o := gcodetest.Default()
	o.Layers, o.LayerHeight, o.BottomLayers = 1000, 0.1, 0
	r := parse(t, gcodetest.Write(o))
	if r.PhysicalLayers != 1000 || len(r.Steps) != 334 { // groups of 3
		t.Fatalf("physical %d steps %d", r.PhysicalLayers, len(r.Steps))
	}
	if r.Steps[0].Layers != 3 || r.Steps[len(r.Steps)-1].Layers != 1 {
		t.Fatalf("group sizes %d %d", r.Steps[0].Layers, r.Steps[len(r.Steps)-1].Layers)
	}
	if math.Abs(r.Steps[1].Height-0.3) > 1e-6 {
		t.Fatalf("group height %v", r.Steps[1].Height)
	}
}

func TestPreviewIsSimplified(t *testing.T) {
	var b strings.Builder
	b.WriteString("M83\nG1 Z0.2\nG1 X0 Y0\n")
	for i := 1; i <= 5000; i++ { // one long polyline
		b.WriteString("G1 X" + strconv.Itoa(i%100) + " Y" + strconv.Itoa(i/100) + " E0.01\n")
	}
	r := parse(t, b.String())
	n := 0
	for _, p := range r.Steps[0].Paths {
		n += len(p) / 2
	}
	if n > 800 || n < 300 {
		t.Fatalf("preview has %d points", n)
	}
	if math.Abs(r.Steps[0].FilamentMM-50) > 1e-6 {
		t.Fatalf("filament %v", r.Steps[0].FilamentMM)
	}
}

func TestRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		src  string
		want error
	}{
		"no extrusion": {"G28\nG1 X10 Y10 Z1\n", gcode.ErrNoLayers},
		"inches":       {"G20\nG1 X1 E1\n", gcode.ErrInches},
		"binary":       {"GCDE\x01\x00", gcode.ErrBinary},
		"empty":        {"", gcode.ErrNoLayers},
		"too large":    {strings.Repeat(";", gcode.MaxBytes+1), gcode.ErrTooLarge},
	} {
		if _, err := gcode.Parse([]byte(tc.src)); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}

// Line numbers, checksums, lower case and comments are handled.
func TestDialect(t *testing.T) {
	r := parse(t, "N1 g90*12\nN2 m83 ; relative\nN3 G1 z0.2*33\nN4 g1 x10 y0 e1.5 ; first\n")
	if len(r.Steps) != 1 || r.Steps[0].FilamentMM != 1.5 {
		t.Fatalf("%+v", r.Steps)
	}
}

// Bambu Studio's start sequence purges above the bed; layers start after it.
func TestBambuStartSequenceIsNotALayer(t *testing.T) {
	g := "G28\nM83\nG1 Z5.8\nG1 X10 E5\nG1 X20 E5\n; MACHINE_START_GCODE_END\n" +
		"G1 Z0.2\nG1 X30 E1\nG1 X40 E1\nG1 Z0.4\nG1 X30 E1\nG1 Z0.6\nG1 X40 E1\n"
	r, err := gcode.Parse([]byte(g))
	if err != nil {
		t.Fatal(err)
	}
	if r.PhysicalLayers != 3 || r.Steps[0].Start != 0 {
		t.Fatalf("%d layers, want 3: %+v", r.PhysicalLayers, r.Steps)
	}
}
